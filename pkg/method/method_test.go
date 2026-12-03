package method

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AkihiroSuda/apt-transport-oci/pkg/apt"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/memory"
)

// TestTimeout looks up Acquire::oci::<host>::Timeout, then Acquire::oci::Timeout.
func TestTimeout(t *testing.T) {
	for name, tc := range map[string]struct {
		config   apt.Config
		registry string
		want     time.Duration
	}{
		"unset":             {apt.Config{}, "ghcr.io", defaultTimeout},
		"oci":               {apt.Config{"acquire::oci::timeout": "60"}, "ghcr.io", time.Minute},
		"host wins":         {apt.Config{"acquire::oci::timeout": "60", "acquire::oci::ghcr.io::timeout": "5"}, "ghcr.io", 5 * time.Second},
		"other host":        {apt.Config{"acquire::oci::quay.io::timeout": "5"}, "ghcr.io", defaultTimeout},
		"port ignored":      {apt.Config{"acquire::oci::localhost::timeout": "5"}, "localhost:5000", 5 * time.Second},
		"hex, as strtol":    {apt.Config{"acquire::oci::timeout": "0x1e"}, "ghcr.io", 30 * time.Second},
		"http ignored":      {apt.Config{"acquire::http::timeout": "5", "acquire::https::timeout": "5"}, "ghcr.io", defaultTimeout},
		"leading integer":   {apt.Config{"acquire::oci::timeout": "60s"}, "ghcr.io", time.Minute},
		"invalid host wins": {apt.Config{"acquire::oci::ghcr.io::timeout": "soon", "acquire::oci::timeout": "5"}, "ghcr.io", defaultTimeout},
	} {
		if got := timeout(tc.config, tc.registry); got != tc.want {
			t.Errorf("%s: expected %v, got %v", name, tc.want, got)
		}
	}
}

// fakeRegistry serves a memory.Store over the distribution API, and records
// the requests it gets.
type fakeRegistry struct {
	*memory.Store
	mu       sync.Mutex
	requests []string
}

// push stores b, tagged by its digest so that manifests and blobs resolve by
// digest as well as by tag.
func (f *fakeRegistry) push(t *testing.T, mediaType string, b []byte) ocispec.Descriptor {
	t.Helper()
	desc, err := oras.TagBytes(context.Background(), f.Store, mediaType, b, digest.FromBytes(b).String())
	if err != nil {
		t.Fatal(err)
	}
	return desc
}

func (f *fakeRegistry) manifestGETs() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if strings.HasPrefix(r, "GET /v2/repo/manifests/") {
			n++
		}
	}
	return n
}

func (f *fakeRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+r.Header.Get("Range")))
	f.mu.Unlock()
	ref, ok := strings.CutPrefix(r.URL.Path, "/v2/repo/manifests/")
	if !ok {
		ref, _ = strings.CutPrefix(r.URL.Path, "/v2/repo/blobs/")
	}
	desc, err := f.Resolve(r.Context(), ref)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b, err := content.FetchAll(r.Context(), f, desc)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", desc.MediaType)
	w.Header().Set("Docker-Content-Digest", desc.Digest.String())
	// serves Range requests, as registries do
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
}

// TestFetchByHashFirst fetches by hash, else maps the files once, by title.
func TestFetchByHashFirst(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	f := &fakeRegistry{Store: memory.New()}
	files := map[string][]byte{"dists/sid/InRelease": []byte("in-release"), "pool/main/h/hello_1_amd64.deb": []byte("deb")}
	var manifests []ocispec.Descriptor
	config := f.push(t, ocispec.MediaTypeEmptyJSON, []byte("{}"))
	// InRelease first, as the dists/ files are
	for _, title := range []string{"dists/sid/InRelease", "pool/main/h/hello_1_amd64.deb"} {
		layer := f.push(t, MediaTypeApplicationXBinary, files[title])
		layer.Annotations = map[string]string{ocispec.AnnotationTitle: title}
		b, _ := json.Marshal(ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest, Config: config, Layers: []ocispec.Descriptor{layer}})
		manifests = append(manifests, f.push(t, ocispec.MediaTypeImageManifest, b))
	}
	b, _ := json.Marshal(ocispec.Index{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex, Manifests: manifests})
	if err := f.Tag(context.Background(), f.push(t, ocispec.MediaTypeImageIndex, b), "sid"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(f)
	defer srv.Close()

	var out bytes.Buffer
	m := New(&out, strings.NewReader(""))
	if err := m.configure(&apt.Message{StatusCode: apt.CodeConfiguration}); err != nil {
		t.Fatal(err)
	}
	repoURI := "oci://" + strings.TrimPrefix(srv.URL, "http://") + "/repo:sid/"
	acquire := func(title string, hash []byte) string {
		t.Helper()
		out.Reset()
		fields := make(textproto.MIMEHeader)
		fields.Set(FieldURI, repoURI+title)
		fields.Set(FieldTargetRepoURI, repoURI)
		fields.Set(FieldFilename, filepath.Join(t.TempDir(), "file"))
		if hash != nil {
			fields.Set(FieldExpectedSHA256, digest.FromBytes(hash).Encoded())
			fields.Set(FieldExpectedFileSize, strconv.Itoa(len(hash)))
		}
		m.handleURIAcquire(context.Background(), &apt.Message{StatusCode: apt.CodeURIAcquire, Fields: fields})
		return out.String()
	}

	deb := files["pool/main/h/hello_1_amd64.deb"]
	if got := acquire("pool/main/h/hello_1_amd64.deb", deb); !strings.Contains(got, "201 URI Done") || f.manifestGETs() != 0 {
		t.Fatalf("by hash: expected URI Done and no manifest GET, got %d GETs and:\n%s", f.manifestGETs(), got)
	} else {
		// SHA-256 from the verified digest, SHA-512 computed
		for _, want := range []string{"SHA256-Hash: " + digest.SHA256.FromBytes(deb).Encoded(), "SHA512-Hash: " + digest.SHA512.FromBytes(deb).Encoded()} {
			if !strings.Contains(got, want) {
				t.Errorf("by hash: expected %q in:\n%s", want, got)
			}
		}
	}

	if got := acquire("dists/sid/InRelease", nil); !strings.Contains(got, "201 URI Done") {
		t.Fatalf("by title: expected URI Done, got:\n%s", got)
	}
	first := f.manifestGETs()
	// not in the first manifest, so the rest is walked
	if got := acquire("pool/main/h/hello_1_amd64.deb", nil); !strings.Contains(got, "201 URI Done") || f.manifestGETs() == first {
		t.Fatalf("by title, walked: expected URI Done and more manifest GETs than %d, got %d and:\n%s", first, f.manifestGETs(), got)
	}
	built := f.manifestGETs()
	if got := acquire("pool/main/h/hello_1_amd64.deb", nil); !strings.Contains(got, "201 URI Done") || f.manifestGETs() != built {
		t.Fatalf("mapped once: expected no more manifest GETs than %d, got %d and:\n%s", built, f.manifestGETs(), got)
	}
	// no blob has the hash, so the title is used
	if got := acquire("pool/main/h/hello_1_amd64.deb", []byte("other")); !strings.Contains(got, "201 URI Done") || f.manifestGETs() != built {
		t.Fatalf("hash miss: expected URI Done by title and no more manifest GETs than %d, got %d and:\n%s", built, f.manifestGETs(), got)
	}
	if got := acquire("pool/main/m/missing_1_amd64.deb", []byte("missing")); !strings.Contains(got, "FailReason: HttpError404") {
		t.Fatalf("missing: expected HttpError404, got:\n%s", got)
	}
}

// TestResume continues a partial file with a Range, as apt's http method, and
// starts over if it was of other content.
func TestResume(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	f := &fakeRegistry{Store: memory.New()}
	deb := bytes.Repeat([]byte("0123456789"), 1000)
	config := f.push(t, ocispec.MediaTypeEmptyJSON, []byte("{}"))
	layer := f.push(t, MediaTypeApplicationXBinary, deb)
	layer.Annotations = map[string]string{ocispec.AnnotationTitle: "pool/x.deb"}
	b, _ := json.Marshal(ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest, Config: config, Layers: []ocispec.Descriptor{layer}})
	if err := f.Tag(context.Background(), f.push(t, ocispec.MediaTypeImageManifest, b), "sid"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(f)
	defer srv.Close()

	var out bytes.Buffer
	m := New(&out, strings.NewReader(""))
	if err := m.configure(&apt.Message{StatusCode: apt.CodeConfiguration}); err != nil {
		t.Fatal(err)
	}
	repoURI := "oci://" + strings.TrimPrefix(srv.URL, "http://") + "/repo:sid/"
	blob := "GET /v2/repo/blobs/" + digest.FromBytes(deb).String()

	for name, tc := range map[string]struct {
		partial []byte
		ranged  string // the Range of the last GET
	}{
		"resumed":       {deb[:4000], "bytes=4000-9999"},
		"other content": {bytes.Repeat([]byte("x"), 4000), "bytes=0-9999"},
	} {
		filename := filepath.Join(t.TempDir(), "x.deb")
		if err := os.WriteFile(filename, tc.partial, 0o644); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		f.mu.Lock()
		f.requests = nil
		f.mu.Unlock()
		fields := make(textproto.MIMEHeader)
		fields.Set(FieldURI, repoURI+"pool/x.deb")
		fields.Set(FieldTargetRepoURI, repoURI)
		fields.Set(FieldFilename, filename)
		fields.Set(FieldExpectedSHA256, digest.FromBytes(deb).Encoded())
		fields.Set(FieldExpectedFileSize, strconv.Itoa(len(deb)))
		m.handleURIAcquire(context.Background(), &apt.Message{StatusCode: apt.CodeURIAcquire, Fields: fields})

		got, err := os.ReadFile(filename)
		if err != nil || !bytes.Equal(got, deb) || !strings.Contains(out.String(), "201 URI Done") {
			t.Errorf("%s: expected URI Done and the whole deb, got %d bytes, %v and:\n%s", name, len(got), err, out.String())
		}
		f.mu.Lock()
		last := f.requests[len(f.requests)-1]
		f.mu.Unlock()
		if last != blob+" "+tc.ranged || !strings.Contains(out.String(), "Resume-Point: 4000") {
			t.Errorf("%s: expected Resume-Point: 4000 and a last GET with Range %s, got %q and:\n%s", name, tc.ranged, last, out.String())
		}
	}
}

// TestIMS answers apt's Last-Modified from the layer's created annotation, as
// apt's http method answers If-Modified-Since.
func TestIMS(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	f := &fakeRegistry{Store: memory.New()}
	config := f.push(t, ocispec.MediaTypeEmptyJSON, []byte("{}"))
	layer := f.push(t, MediaTypeApplicationXBinary, []byte("in-release"))
	layer.Annotations = map[string]string{ocispec.AnnotationTitle: "dists/sid/InRelease", ocispec.AnnotationCreated: "2026-12-01T10:00:00.5Z"}
	b, _ := json.Marshal(ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest, Config: config, Layers: []ocispec.Descriptor{layer}})
	if err := f.Tag(context.Background(), f.push(t, ocispec.MediaTypeImageManifest, b), "sid"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(f)
	defer srv.Close()

	var out bytes.Buffer
	m := New(&out, strings.NewReader(""))
	if err := m.configure(&apt.Message{StatusCode: apt.CodeConfiguration}); err != nil {
		t.Fatal(err)
	}
	repoURI := "oci://" + strings.TrimPrefix(srv.URL, "http://") + "/repo:sid/"
	filename := filepath.Join(t.TempDir(), "InRelease")
	acquire := func(lastModified string) string {
		t.Helper()
		out.Reset()
		fields := make(textproto.MIMEHeader)
		fields.Set(FieldURI, repoURI+"dists/sid/InRelease")
		fields.Set(FieldTargetRepoURI, repoURI)
		fields.Set(FieldFilename, filename)
		if lastModified != "" {
			fields.Set(FieldLastModified, lastModified)
		}
		m.handleURIAcquire(context.Background(), &apt.Message{StatusCode: apt.CodeURIAcquire, Fields: fields})
		return out.String()
	}

	if got := acquire(""); !strings.Contains(got, "Last-Modified: Tue, 01 Dec 2026 10:00:00 GMT") {
		t.Fatalf("first: expected the created time, to the second, got:\n%s", got)
	}
	info, err := os.Stat(filename)
	if err != nil {
		t.Fatal(err)
	}
	// apt sends the mtime of its copy back
	since := info.ModTime().UTC().Format(http.TimeFormat)
	f.mu.Lock()
	f.requests = nil
	f.mu.Unlock()
	got := acquire(since)
	f.mu.Lock()
	fetched := strings.Contains(strings.Join(f.requests, "\n"), "/blobs/")
	f.mu.Unlock()
	if !strings.Contains(got, "IMS-Hit: true") || fetched {
		t.Fatalf("not modified: expected IMS-Hit and no blob GET, got fetched=%v and:\n%s", fetched, got)
	}
	if got := acquire("Tue, 01 Dec 2026 09:00:00 GMT"); !strings.Contains(got, "201 URI Done") || strings.Contains(got, "IMS-Hit") {
		t.Fatalf("modified: expected URI Done without IMS-Hit, got:\n%s", got)
	}
}
