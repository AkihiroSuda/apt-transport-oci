package method

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"

	"github.com/AkihiroSuda/apt-transport-oci/pkg/apt"
	"github.com/AkihiroSuda/apt-transport-oci/pkg/registry"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
)

// transfer writes a blob to apt's file, after what apt kept when the registry serves ranges.
type transfer struct {
	repo     *registry.Repo
	blob     ocispec.Descriptor
	filename string
	file     *os.File
	body     io.ReadCloser
	kept     kept // the start of the file, which body continues
}

// startTransfer opens filename and moves body past what apt kept, or starts over on the
// unread body. It closes body if it fails.
func startTransfer(repo *registry.Repo, blob ocispec.Descriptor, body io.ReadCloser, filename string, k kept) (*transfer, error) {
	file, err := os.OpenFile(filename, os.O_RDWR|os.O_CREATE, 0o666)
	if err != nil {
		body.Close()
		return nil, err
	}
	if k.size >= blob.Size || k.digester(blob.Digest.Algorithm()) == nil || seek(body, k.size) != nil {
		k = newKept()
	}
	return &transfer{repo: repo, blob: blob, filename: filename, file: file, body: body, kept: k}, nil
}

// fields describe the blob to apt in URI Start and URI Done, with the resume point used.
func (t *transfer) fields() []apt.Field {
	fields := append([]apt.Field{{Key: FieldSize, Value: strconv.FormatInt(t.blob.Size, 10)}}, lastModified(t.blob)...)
	if t.kept.size > 0 {
		// apt counts the bytes fetched as Size less this
		fields = append(fields, apt.Field{Key: FieldResumePoint, Value: strconv.FormatInt(t.kept.size, 10)})
	}
	return fields
}

// run downloads the rest, verified, and returns the file's hashes. A partial of other
// content is downloaded again from 0, and the mtime is set to created for Last-Modified.
func (t *transfer) run(ctx context.Context) (sha256, sha512 digest.Digest, err error) {
	sha256, sha512, err = download(t.file, t.kept, t.body, t.blob)
	if t.kept.size > 0 && errors.Is(err, content.ErrMismatchedDigest) {
		if err := t.restart(ctx); err != nil {
			return "", "", err
		}
		sha256, sha512, err = download(t.file, t.kept, t.body, t.blob)
	}
	if err != nil {
		return "", "", err
	}
	if err := t.file.Close(); err != nil {
		return "", "", err
	}
	if modified, ok := created(t.blob); ok {
		if err := os.Chtimes(t.filename, modified, modified); err != nil {
			return "", "", err
		}
	}
	return sha256, sha512, nil
}

// restart starts over with a new response, as seeking the read one back sends
// a Range again.
func (t *transfer) restart(ctx context.Context) error {
	body, err := t.repo.Fetch(ctx, t.blob)
	if err != nil {
		return err
	}
	t.body.Close()
	t.body, t.kept = body, newKept()
	return nil
}

// close closes the response, and the file if run didn't.
func (t *transfer) close() {
	t.body.Close()
	t.file.Close()
}

// kept is the start of a file, hashed: what apt kept of it to resume.
type kept struct {
	size           int64
	sha256, sha512 digest.Digester
}

func newKept() kept {
	return kept{sha256: digest.SHA256.Digester(), sha512: digest.SHA512.Digester()}
}

// digester is k's digester in alg, or nil.
func (k kept) digester(alg digest.Algorithm) digest.Digester {
	switch alg {
	case digest.SHA256:
		return k.sha256
	case digest.SHA512:
		return k.sha512
	}
	return nil
}

// keep hashes the partial file apt kept, if msg asks by hash: files without one, like
// InRelease, change under the same name.
func keep(filename string, msg *apt.Message) (kept, error) {
	k := newKept()
	_, sha256 := expectedDigest(msg, digest.SHA256)
	_, sha512 := expectedDigest(msg, digest.SHA512)
	if !sha256 && !sha512 {
		return k, nil
	}
	file, err := os.Open(filename)
	if errors.Is(err, fs.ErrNotExist) {
		return k, nil
	}
	if err != nil {
		return k, err
	}
	defer file.Close()
	k.size, err = io.Copy(io.MultiWriter(k.sha256.Hash(), k.sha512.Hash()), file)
	return k, err
}

// errNoRange is a registry that doesn't serve ranges.
var errNoRange = errors.New("registry does not serve ranges")

// seek moves body to offset. oras-go seeks with a Range, and keeps the body
// unread if the registry doesn't serve it.
func seek(body io.Reader, offset int64) error {
	if offset == 0 {
		return nil
	}
	seeker, ok := body.(io.Seeker)
	if !ok {
		return errNoRange
	}
	if _, err := seeker.Seek(offset, io.SeekStart); err != nil {
		return fmt.Errorf("%w: %w", errNoRange, err)
	}
	return nil
}

// download writes the rest of blob after k to file and returns the whole file's hashes.
// It checks size and digest itself, as content.VerifyReader can't start from k.
func download(file *os.File, k kept, body io.Reader, blob ocispec.Descriptor) (sha256, sha512 digest.Digest, err error) {
	if err := file.Truncate(k.size); err != nil {
		return "", "", err
	}
	if _, err := file.Seek(k.size, io.SeekStart); err != nil {
		return "", "", err
	}
	hashes := []io.Writer{file, k.sha256.Hash(), k.sha512.Hash()}
	verifier := k.digester(blob.Digest.Algorithm())
	if verifier == nil {
		// another algorithm, never resumed
		if !blob.Digest.Algorithm().Available() {
			return "", "", fmt.Errorf("%s: %w", blob.Digest, digest.ErrDigestUnsupported)
		}
		verifier = blob.Digest.Algorithm().Digester()
		hashes = append(hashes, verifier.Hash())
	}
	// a byte more, to tell trailing data
	n, err := io.Copy(io.MultiWriter(hashes...), io.LimitReader(body, blob.Size-k.size+1))
	switch {
	case err != nil:
		return "", "", err
	case k.size+n < blob.Size:
		return "", "", io.ErrUnexpectedEOF
	case k.size+n > blob.Size:
		return "", "", content.ErrTrailingData
	case verifier.Digest() != blob.Digest:
		return "", "", fmt.Errorf("%s: %w", blob.Digest, content.ErrMismatchedDigest)
	}
	return k.sha256.Digest(), k.sha512.Digest(), nil
}
