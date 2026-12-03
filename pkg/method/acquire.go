package method

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/AkihiroSuda/apt-transport-oci/pkg/apt"
	"github.com/AkihiroSuda/apt-transport-oci/pkg/registry"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/errdef"
)

// acquire downloads the file msg asks for to its Filename.
func (m *Method) acquire(ctx context.Context, msg *apt.Message) error {
	uri := msg.Fields.Get(FieldURI)
	ref, title, err := parseURIFields(msg)
	if err != nil {
		return err
	}
	repo, err := m.open(ctx, uri, ref)
	if err != nil {
		return err
	}
	filename := msg.Fields.Get(FieldFilename)
	blob, body, err := m.fetch(ctx, repo, msg, title)
	modified, hasModified := created(blob)
	lastModifiedField := apt.Field{Key: FieldLastModified, Value: modified.UTC().Format(http.TimeFormat)}
	if errors.Is(err, errNotModified) {
		// as apt's http method on a 304
		if err := os.Remove(filename); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		m.w.WriteMessage(apt.CodeURIDone,
			apt.Field{Key: FieldURI, Value: uri},
			apt.Field{Key: FieldFilename, Value: filename},
			lastModifiedField,
			apt.Field{Key: FieldIMSHit, Value: "true"},
		)
		return nil
	}
	if err != nil {
		return fmt.Errorf("%q in %q: %w", title, ref, err)
	}
	defer body.Close()
	if limit := maximumSize(msg); limit > 0 && blob.Size > limit {
		return fmt.Errorf("%q: %w (%d > %d)", title, errdef.ErrSizeExceedsLimit, blob.Size, limit)
	}

	file, err := os.OpenFile(filename, os.O_RDWR|os.O_CREATE, 0o666)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	// apt keeps a partial file to resume
	have := info.Size()
	if have >= blob.Size {
		have = 0
	}
	sizeField := apt.Field{Key: FieldSize, Value: strconv.FormatInt(blob.Size, 10)}
	startFields := []apt.Field{{Key: FieldURI, Value: uri}, sizeField}
	doneFields := []apt.Field{{Key: FieldURI, Value: uri}, {Key: FieldFilename, Value: filename}, sizeField}
	if hasModified {
		startFields = append(startFields, lastModifiedField)
		doneFields = append(doneFields, lastModifiedField)
	}
	if have > 0 {
		startFields = append(startFields, apt.Field{Key: FieldResumePoint, Value: strconv.FormatInt(have, 10)})
	}
	m.w.WriteMessage(apt.CodeURIStart, startFields...)
	sha256, sha512, err := download(file, have, body, blob)
	if have > 0 && (errors.Is(err, errNoRange) || errors.Is(err, content.ErrMismatchedDigest)) {
		// no ranges, or a partial file of other content
		sha256, sha512, err = download(file, 0, body, blob)
	}
	if err == nil {
		err = file.Close()
	}
	if err == nil && hasModified {
		// apt sends it back as Last-Modified
		err = os.Chtimes(filename, modified, modified)
	}
	if err != nil {
		return fmt.Errorf("blob of %q: %w", title, err)
	}
	m.w.WriteMessage(apt.CodeURIDone, append(doneFields,
		apt.Field{Key: FieldSHA256Hash, Value: sha256.Encoded()},
		apt.Field{Key: FieldSHA512Hash, Value: sha512.Encoded()},
	)...)
	return nil
}

// fetch opens the file by apt's hash, else, or if no blob has it, by title.
func (m *Method) fetch(ctx context.Context, repo *registry.Repo, msg *apt.Message, title string) (ocispec.Descriptor, io.ReadCloser, error) {
	if expected, ok := expectedDigest(msg, repo.Algorithm()); ok {
		// oras-go describes the blob from the response
		blob, body, err := repo.FetchReference(ctx, expected.String())
		if !errors.Is(err, errdef.ErrNotFound) {
			return blob, body, err
		}
	}
	blob, ok, err := repo.Lookup(ctx, title)
	if err != nil {
		return blob, nil, err
	}
	if !ok {
		return blob, nil, errdef.ErrNotFound
	}
	switch blob.MediaType {
	case MediaTypeApplicationOctetStream, MediaTypeApplicationXBinary:
	default:
		m.w.WriteMessage(apt.CodeWarning, apt.Field{Key: FieldMessage,
			Value: fmt.Sprintf("expected media type of %q to be %q, got %q", title, MediaTypeApplicationXBinary, blob.MediaType)})
	}
	if since, err := http.ParseTime(msg.Fields.Get(FieldLastModified)); err == nil {
		if modified, ok := created(blob); ok && modified.Equal(since) {
			return blob, nil, errNotModified
		}
	}
	body, err := repo.Fetch(ctx, blob)
	return blob, body, err
}

// errNotModified is a file apt has, as its Last-Modified is the layer's created.
var errNotModified = errors.New("not modified")

// created is the layer's org.opencontainers.image.created, to the second, as
// Last-Modified.
func created(layer ocispec.Descriptor) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339, layer.Annotations[ocispec.AnnotationCreated])
	return t.Truncate(time.Second), err == nil
}

// errNoRange is a registry that doesn't serve ranges.
var errNoRange = errors.New("registry does not serve ranges")

// download writes blob to file after have bytes and returns its hashes.
func download(file *os.File, have int64, body io.Reader, blob ocispec.Descriptor) (sha256, sha512 digest.Digest, err error) {
	// oras-go seeks with a Range
	if seeker, ok := body.(io.Seeker); ok {
		if _, err := seeker.Seek(have, io.SeekStart); err != nil {
			return "", "", fmt.Errorf("%w: %w", errNoRange, err)
		}
	} else if have > 0 {
		return "", "", errNoRange
	}
	if err := file.Truncate(have); err != nil {
		return "", "", err
	}
	if _, err := file.Seek(have, io.SeekStart); err != nil {
		return "", "", err
	}
	sha256Hash, sha512Hash := digest.SHA256.Digester(), digest.SHA512.Digester()
	// the bytes on disk, then the rest
	verified := content.NewVerifyReader(io.MultiReader(io.NewSectionReader(file, 0, have), io.TeeReader(body, file)), blob)
	if _, err := io.Copy(io.MultiWriter(sha256Hash.Hash(), sha512Hash.Hash()), verified); err != nil {
		return "", "", err
	}
	if err := verified.Verify(); err != nil {
		return "", "", err
	}
	return sha256Hash.Digest(), sha512Hash.Digest(), nil
}
