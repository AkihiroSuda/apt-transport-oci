package method

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path"
	"path/filepath"
	"slices"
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
	// answers a Range of the whole blob with 200, as servers may
	wholeRangeOK bool
	// serves no ranges
	noRanges bool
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

// manifestGETs counts the manifests mapped, which are fetched by digest; Open
// GETs the root by tag.
func (f *fakeRegistry) manifestGETs() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if strings.HasPrefix(r, "GET /v2/repo/manifests/sha256:") {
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
	f.mu.Lock()
	wholeRangeOK, noRanges := f.wholeRangeOK, f.noRanges
	f.mu.Unlock()
	if noRanges {
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		w.Write(b)
		return
	}
	if wholeRangeOK && r.Header.Get("Range") == "bytes=0-"+strconv.Itoa(len(b)-1) {
		r.Header.Del("Range")
	}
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
// starts over with a new GET if it was of other content.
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

	other := bytes.Repeat([]byte("x"), 4000)
	ranged := blob + " bytes=4000-9999"
	for name, tc := range map[string]struct {
		partial                []byte
		byTitle                bool // without a hash, as InRelease
		wholeRangeOK, noRanges bool
		gets                   []string // of the blob
		start, done            string   // Resume-Point in URI Start and URI Done
	}{
		"resumed":       {partial: deb[:4000], gets: []string{blob, ranged}, start: "4000", done: "4000"},
		"other content": {partial: other, gets: []string{blob, ranged, blob}, start: "4000"},
		// a Range from 0 would fail where a GET works
		"other content, whole range as 200": {partial: other, wholeRangeOK: true, gets: []string{blob, ranged, blob}, start: "4000"},
		// the response is read from 0, not fetched again
		"no ranges": {partial: deb[:4000], noRanges: true, gets: []string{blob}},
		// it may have changed under its name
		"by title": {partial: deb[:4000], byTitle: true, gets: []string{blob}},
	} {
		filename := filepath.Join(t.TempDir(), "x.deb")
		if err := os.WriteFile(filename, tc.partial, 0o644); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		f.mu.Lock()
		f.requests, f.wholeRangeOK, f.noRanges = nil, tc.wholeRangeOK, tc.noRanges
		f.mu.Unlock()
		fields := make(textproto.MIMEHeader)
		fields.Set(FieldURI, repoURI+"pool/x.deb")
		fields.Set(FieldTargetRepoURI, repoURI)
		fields.Set(FieldFilename, filename)
		if !tc.byTitle {
			fields.Set(FieldExpectedSHA256, digest.FromBytes(deb).Encoded())
			fields.Set(FieldExpectedFileSize, strconv.Itoa(len(deb)))
		}
		m.handleURIAcquire(context.Background(), &apt.Message{StatusCode: apt.CodeURIAcquire, Fields: fields})

		got, err := os.ReadFile(filename)
		if err != nil || !bytes.Equal(got, deb) || !strings.Contains(out.String(), "201 URI Done") {
			t.Errorf("%s: expected URI Done and the whole deb, got %d bytes, %v and:\n%s", name, len(got), err, out.String())
		}
		var gets []string
		f.mu.Lock()
		for _, r := range f.requests {
			if strings.HasPrefix(r, blob) {
				gets = append(gets, r)
			}
		}
		f.mu.Unlock()
		if !slices.Equal(gets, tc.gets) {
			t.Errorf("%s: expected the blob GETs %q, got %q", name, tc.gets, gets)
		}
		// URI Start tells apt where it resumes; URI Done, where it did
		start, done, _ := strings.Cut(out.String(), "201 URI Done")
		for msg, want := range map[string]string{start: tc.start, done: tc.done} {
			if got := resumePoint(msg); got != want {
				t.Errorf("%s: expected Resume-Point %q, got %q in:\n%s", name, want, got, msg)
			}
		}
	}
}

// resumePoint is the Resume-Point of msg, or "".
func resumePoint(msg string) string {
	for line := range strings.Lines(msg) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), FieldResumePoint+": "); ok {
			return v
		}
	}
	return ""
}

// TestIMS answers apt's Last-Modified from the layer's created annotation, as
// apt's http method answers If-Modified-Since.
func TestIMS(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	f := &fakeRegistry{Store: memory.New()}
	config := f.push(t, ocispec.MediaTypeEmptyJSON, []byte("{}"))
	var layers []ocispec.Descriptor
	for title, created := range map[string]string{
		"dists/sid/InRelease": "2026-12-01T10:00:00Z",
		// in the same second, but not equal to it
		"dists/sid/Release": "2026-12-01T10:00:00.5Z",
	} {
		layer := f.push(t, MediaTypeApplicationXBinary, []byte(title))
		layer.Annotations = map[string]string{ocispec.AnnotationTitle: title, ocispec.AnnotationCreated: created}
		layers = append(layers, layer)
	}
	b, _ := json.Marshal(ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest, Config: config, Layers: layers})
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
	dir := t.TempDir()
	acquire := func(title, lastModified string) string {
		t.Helper()
		out.Reset()
		fields := make(textproto.MIMEHeader)
		fields.Set(FieldURI, repoURI+title)
		fields.Set(FieldTargetRepoURI, repoURI)
		fields.Set(FieldFilename, filepath.Join(dir, path.Base(title)))
		if lastModified != "" {
			fields.Set(FieldLastModified, lastModified)
		}
		m.handleURIAcquire(context.Background(), &apt.Message{StatusCode: apt.CodeURIAcquire, Fields: fields})
		return out.String()
	}
	// acquireAgain sends the mtime of apt's copy back, as apt does, and reports
	// whether the blob was fetched
	acquireAgain := func(title string) (string, bool) {
		t.Helper()
		info, err := os.Stat(filepath.Join(dir, path.Base(title)))
		if err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		f.requests = nil
		f.mu.Unlock()
		got := acquire(title, info.ModTime().UTC().Format(http.TimeFormat))
		f.mu.Lock()
		defer f.mu.Unlock()
		return got, strings.Contains(strings.Join(f.requests, "\n"), "/blobs/")
	}

	if got := acquire("dists/sid/InRelease", ""); !strings.Contains(got, "Last-Modified: Tue, 01 Dec 2026 10:00:00 GMT") {
		t.Fatalf("first: expected the created time, got:\n%s", got)
	}
	if got, fetched := acquireAgain("dists/sid/InRelease"); !strings.Contains(got, "IMS-Hit: true") || fetched {
		t.Fatalf("not modified: expected IMS-Hit and no blob GET, got fetched=%v and:\n%s", fetched, got)
	}
	if got := acquire("dists/sid/InRelease", "Tue, 01 Dec 2026 09:00:00 GMT"); !strings.Contains(got, "201 URI Done") || strings.Contains(got, "IMS-Hit") {
		t.Fatalf("modified: expected URI Done without IMS-Hit, got:\n%s", got)
	}

	// Last-Modified is to the second, so it can't tell .5 from a later .9
	if got := acquire("dists/sid/Release", ""); !strings.Contains(got, "Last-Modified: Tue, 01 Dec 2026 10:00:00 GMT") {
		t.Fatalf("fractions, first: expected the created time, to the second, got:\n%s", got)
	}
	if got, fetched := acquireAgain("dists/sid/Release"); strings.Contains(got, "IMS-Hit") || !fetched {
		t.Fatalf("fractions: expected a blob GET without IMS-Hit, got fetched=%v and:\n%s", fetched, got)
	}
}
