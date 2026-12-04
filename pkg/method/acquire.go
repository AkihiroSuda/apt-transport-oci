package method

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"time"

	"github.com/AkihiroSuda/apt-transport-oci/pkg/apt"
	"github.com/AkihiroSuda/apt-transport-oci/pkg/registry"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/errdef"
)

// acquire downloads the file msg asks for to its Filename, resuming what apt kept.
func (m *Method) acquire(ctx context.Context, msg *apt.Message) error {
	uri, filename := msg.Fields.Get(FieldURI), msg.Fields.Get(FieldFilename)
	ref, title, err := parseURIFields(msg)
	if err != nil {
		return err
	}
	repo, err := m.open(ctx, uri, ref)
	if err != nil {
		return err
	}
	// hashed before any request, which would stall meanwhile
	kept, err := keep(filename, msg)
	if err != nil {
		return err
	}
	blob, body, err := m.fetch(ctx, repo, msg, title)
	if errors.Is(err, errNotModified) {
		return m.notModified(uri, filename, blob)
	}
	if err != nil {
		return fmt.Errorf("%q in %q: %w", title, ref, err)
	}
	if limit := maximumSize(msg); limit > 0 && blob.Size > limit {
		body.Close()
		return fmt.Errorf("%q: %w (%d > %d)", title, errdef.ErrSizeExceedsLimit, blob.Size, limit)
	}
	t, err := startTransfer(repo, blob, body, filename, kept)
	if err != nil {
		return err
	}
	defer t.close()
	m.w.WriteMessage(apt.CodeURIStart, append([]apt.Field{{Key: FieldURI, Value: uri}}, t.fields()...)...)
	sha256, sha512, err := t.run(ctx)
	if err != nil {
		return fmt.Errorf("blob of %q: %w", title, err)
	}
	fields := append([]apt.Field{{Key: FieldURI, Value: uri}, {Key: FieldFilename, Value: filename}}, t.fields()...)
	m.w.WriteMessage(apt.CodeURIDone, append(fields,
		apt.Field{Key: FieldSHA256Hash, Value: sha256.Encoded()},
		apt.Field{Key: FieldSHA512Hash, Value: sha512.Encoded()},
	)...)
	return nil
}

// notModified answers as apt's http method on a 304: apt keeps its copy.
func (m *Method) notModified(uri, filename string, blob ocispec.Descriptor) error {
	if err := os.Remove(filename); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	fields := append([]apt.Field{{Key: FieldURI, Value: uri}, {Key: FieldFilename, Value: filename}}, lastModified(blob)...)
	m.w.WriteMessage(apt.CodeURIDone, append(fields, apt.Field{Key: FieldIMSHit, Value: "true"})...)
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

// created is the layer's created annotation, uncut: Last-Modified is to the second,
// so only a whole-second time can match it.
func created(layer ocispec.Descriptor) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339, layer.Annotations[ocispec.AnnotationCreated])
	return t, err == nil
}

// lastModified is blob's Last-Modified, from its created, if it has one.
func lastModified(blob ocispec.Descriptor) []apt.Field {
	if modified, ok := created(blob); ok {
		return []apt.Field{{Key: FieldLastModified, Value: modified.UTC().Format(http.TimeFormat)}}
	}
	return nil
}
