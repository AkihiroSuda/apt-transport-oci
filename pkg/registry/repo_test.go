package registry

import (
	"bytes"
	"context"
	_ "crypto/sha512"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/memory"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote"
)

const mediaTypeOctetStream = "application/octet-stream"

func push(t *testing.T, store *memory.Store, mediaType string, b []byte) ocispec.Descriptor {
	t.Helper()
	desc, err := oras.TagBytes(context.Background(), store, mediaType, b, digest.FromBytes(b).String())
	if err != nil {
		t.Fatal(err)
	}
	return desc
}

func pushJSON(t *testing.T, store *memory.Store, mediaType string, v any) ocispec.Descriptor {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return push(t, store, mediaType, b)
}

// mustOpen opens root from target, as Open does a ref.
func mustOpen(t *testing.T, target oras.ReadOnlyTarget, root ocispec.Descriptor) *Repo {
	t.Helper()
	repo, err := openRepo(context.Background(), target, root.Digest.String())
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

func layer(t *testing.T, store *memory.Store, title, data string) ocispec.Descriptor {
	t.Helper()
	desc := push(t, store, mediaTypeOctetStream, []byte(data))
	if title != "" {
		desc.Annotations = map[string]string{ocispec.AnnotationTitle: title}
	}
	return desc
}

func TestBuildFileMap(t *testing.T) {
	for _, tc := range []struct {
		name, indexType, manifestType string
	}{
		{"oci", ocispec.MediaTypeImageIndex, ocispec.MediaTypeImageManifest},
		{"docker", mediaTypeDockerManifestList, "application/vnd.docker.distribution.manifest.v2+json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := memory.New()
			config := push(t, store, ocispec.MediaTypeEmptyJSON, []byte("{}"))
			inRelease := layer(t, store, "dists/sid/InRelease", "in-release")
			packages := layer(t, store, "./dists/sid/main/binary-amd64/Packages", "packages")
			deb := layer(t, store, "pool/main/h/hello/hello_1_amd64.deb", "deb")
			untitled := layer(t, store, "", "untitled")

			manifest := func(layers ...ocispec.Descriptor) ocispec.Descriptor {
				return pushJSON(t, store, tc.manifestType, ocispec.Manifest{
					MediaType: tc.manifestType,
					Config:    config,
					Layers:    layers,
				})
			}
			root := pushJSON(t, store, tc.indexType, ocispec.Index{
				MediaType: tc.indexType,
				Manifests: []ocispec.Descriptor{
					manifest(inRelease, packages),
					manifest(deb, untitled),
				},
			})

			files, err := buildFileMap(context.Background(), store, root)
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]digest.Digest{
				"dists/sid/InRelease":                  inRelease.Digest,
				"dists/sid/main/binary-amd64/Packages": packages.Digest,
				"pool/main/h/hello/hello_1_amd64.deb":  deb.Digest,
			}
			if len(files) != len(want) {
				t.Fatalf("expected %d files, got %d: %v", len(want), len(files), files)
			}
			for title, dgst := range want {
				if files[title].Digest != dgst {
					t.Errorf("expected %q to be %s, got %s", title, dgst, files[title].Digest)
				}
			}
		})
	}
}

type tamperedTarget struct{ *memory.Store }

func (tamperedTarget) Fetch(context.Context, ocispec.Descriptor) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("{}")), nil
}

func TestBuildFileMapMismatchedManifest(t *testing.T) {
	store := memory.New()
	root := pushJSON(t, store, ocispec.MediaTypeImageManifest, ocispec.Manifest{})
	if _, err := buildFileMap(context.Background(), tamperedTarget{store}, root); err == nil {
		t.Fatal("expected an error")
	}
}

func TestBuildFileMapOversizedManifest(t *testing.T) {
	store := memory.New()
	big := pushJSON(t, store, ocispec.MediaTypeImageManifest, ocispec.Manifest{
		MediaType:   ocispec.MediaTypeImageManifest,
		Annotations: map[string]string{"pad": strings.Repeat("a", 4<<20)},
	})
	index := pushJSON(t, store, ocispec.MediaTypeImageIndex, ocispec.Index{
		MediaType: ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{big},
	})
	for name, root := range map[string]ocispec.Descriptor{"root": big, "child": index} {
		t.Run(name, func(t *testing.T) {
			_, err := buildFileMap(context.Background(), store, root)
			if !errors.Is(err, errdef.ErrSizeExceedsLimit) {
				t.Fatalf("expected %v, got %v", errdef.ErrSizeExceedsLimit, err)
			}
		})
	}
}

// fetchLog records the digests fetched from a memory.Store.
type fetchLog struct {
	*memory.Store
	mu      sync.Mutex
	fetched []string
}

func (f *fetchLog) Fetch(ctx context.Context, desc ocispec.Descriptor) (io.ReadCloser, error) {
	f.mu.Lock()
	f.fetched = append(f.fetched, desc.Digest.String())
	f.mu.Unlock()
	return f.Store.Fetch(ctx, desc)
}

// TestLookupFirstManifest looks a title up in the first manifest of the ref,
// and walks all of it only when the title is not there.
func TestLookupFirstManifest(t *testing.T) {
	store := memory.New()
	config := push(t, store, ocispec.MediaTypeEmptyJSON, []byte("{}"))
	manifest := func(layers ...ocispec.Descriptor) ocispec.Descriptor {
		return pushJSON(t, store, ocispec.MediaTypeImageManifest, ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: config, Layers: layers})
	}
	index := func(manifests ...ocispec.Descriptor) ocispec.Descriptor {
		return pushJSON(t, store, ocispec.MediaTypeImageIndex, ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: manifests})
	}
	dists := manifest(layer(t, store, "dists/sid/InRelease", "in-release"))
	pool := manifest(layer(t, store, "pool/main/h/hello_1_amd64.deb", "deb"))
	distsFirst, poolFirst, distsOnly := index(dists, pool), index(pool, dists), index(dists)
	withSubject := pushJSON(t, store, ocispec.MediaTypeImageIndex, ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{dists, pool}, Subject: &poolFirst})
	poolTwice := index(dists, pool, pool)

	for _, tc := range []struct {
		name    string
		root    ocispec.Descriptor
		titles  []string             // looked up in order; "missing" ones are not found
		fetched []ocispec.Descriptor // in all
	}{
		{"dists first", distsFirst, []string{"dists/sid/InRelease"}, []ocispec.Descriptor{distsFirst, dists}},
		{"then the pool", distsFirst, []string{"dists/sid/InRelease", "pool/main/h/hello_1_amd64.deb", "pool/missing.deb"}, []ocispec.Descriptor{distsFirst, dists, pool}},
		{"a missing suite", distsFirst, []string{"dists/missing/InRelease"}, []ocispec.Descriptor{distsFirst, dists, pool}},
		{"older layout", poolFirst, []string{"dists/sid/InRelease"}, []ocispec.Descriptor{poolFirst, pool, dists}},
		{"a manifest", dists, []string{"dists/sid/InRelease", "pool/missing.deb"}, []ocispec.Descriptor{dists}},
		{"an index of one", distsOnly, []string{"dists/sid/InRelease", "pool/missing.deb"}, []ocispec.Descriptor{distsOnly, dists}},
		{"a subject", withSubject, []string{"dists/sid/InRelease"}, []ocispec.Descriptor{withSubject, dists}},
		{"a manifest listed twice", poolTwice, []string{"pool/missing.deb"}, []ocispec.Descriptor{poolTwice, dists, pool}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := &fetchLog{Store: store}
			repo := mustOpen(t, target, tc.root)
			for _, title := range tc.titles {
				_, ok, err := repo.Lookup(context.Background(), title)
				if want := !strings.Contains(title, "missing"); err != nil || ok != want {
					t.Errorf("%s: expected found=%v, got %v, %v", title, want, ok, err)
				}
			}
			var want []string
			for _, desc := range tc.fetched {
				want = append(want, desc.Digest.String())
			}
			slices.Sort(want)
			slices.Sort(target.fetched)
			if !slices.Equal(target.fetched, want) {
				t.Errorf("expected to fetch %v, got %v", want, target.fetched)
			}
		})
	}

	t.Run("the first manifest wins", func(t *testing.T) {
		newer := layer(t, store, "dists/sid/InRelease", "newer")
		// dists holds an older InRelease, which the walk finds too
		repo := mustOpen(t, store, index(manifest(newer), pool, dists))
		for _, title := range []string{"dists/sid/InRelease", "pool/main/h/hello_1_amd64.deb", "dists/sid/InRelease"} {
			got, ok, err := repo.Lookup(context.Background(), title)
			if err != nil || !ok || strings.HasPrefix(title, "dists/") && got.Digest != newer.Digest {
				t.Errorf("%s: expected %s, got %v %v, %v", title, newer.Digest, got.Digest, ok, err)
			}
		}
	})
}

// heldFetch holds fetches of one digest until release is closed.
type heldFetch struct {
	*memory.Store
	held    digest.Digest
	fetched chan struct{} // closed when held is first fetched
	release chan struct{}
	once    sync.Once
}

func (f *heldFetch) Fetch(ctx context.Context, desc ocispec.Descriptor) (io.ReadCloser, error) {
	if desc.Digest == f.held {
		f.once.Do(func() { close(f.fetched) })
		<-f.release
	}
	return f.Store.Fetch(ctx, desc)
}

// TestLookupDuringWalk finds a title in the first manifest while the rest is
// mapped for a title that isn't there.
func TestLookupDuringWalk(t *testing.T) {
	store := memory.New()
	config := push(t, store, ocispec.MediaTypeEmptyJSON, []byte("{}"))
	manifest := func(layers ...ocispec.Descriptor) ocispec.Descriptor {
		return pushJSON(t, store, ocispec.MediaTypeImageManifest, ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: config, Layers: layers})
	}
	dists := manifest(layer(t, store, "dists/sid/InRelease", "in-release"))
	pool := manifest(layer(t, store, "pool/main/h/hello_1_amd64.deb", "deb"))
	root := pushJSON(t, store, ocispec.MediaTypeImageIndex, ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{dists, pool}})
	target := &heldFetch{Store: store, held: pool.Digest, fetched: make(chan struct{}), release: make(chan struct{})}
	repo := mustOpen(t, target, root)

	if _, ok, err := repo.Lookup(context.Background(), "dists/sid/InRelease"); err != nil || !ok {
		t.Fatalf("first manifest: expected found, got %v, %v", ok, err)
	}
	missing := make(chan error)
	go func() {
		_, _, err := repo.Lookup(context.Background(), "dists/sid/Release")
		missing <- err
	}()
	<-target.fetched
	found := make(chan bool)
	go func() {
		_, ok, _ := repo.Lookup(context.Background(), "dists/sid/InRelease")
		found <- ok
	}()
	select {
	case ok := <-found:
		if !ok {
			t.Error("expected dists/sid/InRelease found")
		}
	case <-time.After(5 * time.Second):
		t.Error("a title in the first manifest waited for the rest to be mapped")
	}
	close(target.release)
	if err := <-missing; err != nil {
		t.Fatal(err)
	}
}

// slowFetch counts the fetches in flight, each held for a while.
type slowFetch struct {
	*memory.Store
	mu             sync.Mutex
	inFlight, most int
}

func (f *slowFetch) Fetch(ctx context.Context, desc ocispec.Descriptor) (io.ReadCloser, error) {
	f.mu.Lock()
	f.inFlight++
	f.most = max(f.most, f.inFlight)
	f.mu.Unlock()
	time.Sleep(5 * time.Millisecond)
	f.mu.Lock()
	f.inFlight--
	f.mu.Unlock()
	return f.Store.Fetch(ctx, desc)
}

// TestBuildFileMapConcurrency fetches up to 32 at once, the manifests of a
// nested index too.
func TestBuildFileMapConcurrency(t *testing.T) {
	store := memory.New()
	config := push(t, store, ocispec.MediaTypeEmptyJSON, []byte("{}"))
	nested := func(i, n int) ocispec.Descriptor {
		var manifests []ocispec.Descriptor
		for j := range n {
			title := fmt.Sprintf("pool/%d/%d.deb", i, j)
			manifests = append(manifests, pushJSON(t, store, ocispec.MediaTypeImageManifest, ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: config,
				Layers: []ocispec.Descriptor{layer(t, store, title, title)}}))
		}
		return pushJSON(t, store, ocispec.MediaTypeImageIndex, ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: manifests})
	}
	var many []ocispec.Descriptor
	for i := range 40 {
		many = append(many, nested(i, 4))
	}
	for _, tc := range []struct {
		name  string
		roots []ocispec.Descriptor
		files int
	}{
		{"40 nested indexes", many, 160},
		{"one nested index of 40", []ocispec.Descriptor{nested(40, 40)}, 40},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := &slowFetch{Store: store}
			files, err := buildFileMap(context.Background(), target, tc.roots...)
			if err != nil {
				t.Fatal(err)
			}
			if len(files) != tc.files || target.most > 32 || target.most < 2 {
				t.Errorf("expected %d files and 2 to 32 fetches at once, got %d and %d", tc.files, len(files), target.most)
			}
		})
	}
}

// delayedFetch holds the fetch of each digest for its delay.
type delayedFetch struct {
	*memory.Store
	delay map[digest.Digest]time.Duration
}

func (f *delayedFetch) Fetch(ctx context.Context, desc ocispec.Descriptor) (io.ReadCloser, error) {
	time.Sleep(f.delay[desc.Digest])
	return f.Store.Fetch(ctx, desc)
}

// TestBuildFileMapIndexOrder maps a title that several manifests hold to the
// first's, in index order, whichever is fetched first.
func TestBuildFileMapIndexOrder(t *testing.T) {
	store := memory.New()
	config := push(t, store, ocispec.MediaTypeEmptyJSON, []byte("{}"))
	var layers, manifests []ocispec.Descriptor
	for i := range 3 {
		l := layer(t, store, "pool/main/f/foo/foo.deb", fmt.Sprint("foo ", i))
		layers = append(layers, l)
		manifests = append(manifests, pushJSON(t, store, ocispec.MediaTypeImageManifest, ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: config, Layers: []ocispec.Descriptor{l}}))
	}
	index := func(manifests ...ocispec.Descriptor) ocispec.Descriptor {
		return pushJSON(t, store, ocispec.MediaTypeImageIndex, ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: manifests})
	}
	nested := []ocispec.Descriptor{index(manifests[0]), index(manifests[1], manifests[2])}
	for name, roots := range map[string][]ocispec.Descriptor{"flat": manifests, "nested": nested} {
		for order, delay := range map[string]func(i int) time.Duration{
			"first fetched first": func(i int) time.Duration { return time.Duration(i) * 20 * time.Millisecond },
			"first fetched last":  func(i int) time.Duration { return time.Duration(2-i) * 20 * time.Millisecond },
		} {
			t.Run(name+", "+order, func(t *testing.T) {
				target := &delayedFetch{Store: store, delay: make(map[digest.Digest]time.Duration)}
				for i, m := range manifests {
					target.delay[m.Digest] = delay(i)
				}
				files, err := buildFileMap(context.Background(), target, roots...)
				if err != nil {
					t.Fatal(err)
				}
				if got := files["pool/main/f/foo/foo.deb"].Digest; got != layers[0].Digest {
					t.Errorf("expected the first manifest's %s, got %s", layers[0].Digest, got)
				}
			})
		}
	}
}

// TestBuildFileMapOnce fetches a manifest listed under two indexes once.
func TestBuildFileMapOnce(t *testing.T) {
	store := memory.New()
	config := push(t, store, ocispec.MediaTypeEmptyJSON, []byte("{}"))
	shared := pushJSON(t, store, ocispec.MediaTypeImageManifest, ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: config,
		Layers: []ocispec.Descriptor{layer(t, store, "pool/x.deb", "x")}})
	index := func(name string) ocispec.Descriptor {
		return pushJSON(t, store, ocispec.MediaTypeImageIndex, ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{shared},
			Annotations: map[string]string{"name": name}})
	}
	target := &fetchLog{Store: store}
	if _, err := buildFileMap(context.Background(), target, index("a"), index("b"), shared); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(strings.Join(target.fetched, " "), shared.Digest.String()); n != 1 {
		t.Errorf("expected %s fetched once, got %d times", shared.Digest, n)
	}
}

// TestLookupSHA512 opens a SHA-512 index by tag without Docker-Content-Digest, which
// oras-go then digests as SHA-256, so the algorithm comes from its manifests.
func TestLookupSHA512(t *testing.T) {
	store := memory.New()
	pushSHA512 := func(mediaType string, b []byte) ocispec.Descriptor {
		t.Helper()
		desc := ocispec.Descriptor{MediaType: mediaType, Digest: digest.SHA512.FromBytes(b), Size: int64(len(b))}
		if err := store.Push(context.Background(), desc, bytes.NewReader(b)); err != nil {
			t.Fatal(err)
		}
		if err := store.Tag(context.Background(), desc, desc.Digest.String()); err != nil {
			t.Fatal(err)
		}
		return desc
	}
	marshal := func(v any) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	config := pushSHA512(ocispec.MediaTypeEmptyJSON, []byte("{}"))
	inRelease := pushSHA512(mediaTypeOctetStream, []byte("in-release"))
	inRelease.Annotations = map[string]string{ocispec.AnnotationTitle: "dists/sid/InRelease"}
	manifest := pushSHA512(ocispec.MediaTypeImageManifest, marshal(ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: config, Layers: []ocispec.Descriptor{inRelease}}))
	index := pushSHA512(ocispec.MediaTypeImageIndex, marshal(ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{manifest}}))
	if err := store.Tag(context.Background(), index, "sid"); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ref := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		desc, err := store.Resolve(r.Context(), ref)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		b, err := content.FetchAll(r.Context(), store, desc)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		// no Docker-Content-Digest, which the distribution spec allows
		w.Header().Set("Content-Type", desc.MediaType)
		w.Write(b)
	}))
	defer srv.Close()
	target, err := remote.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/repo")
	if err != nil {
		t.Fatal(err)
	}
	target.PlainHTTP = true

	repo, err := openRepo(context.Background(), target, "sid")
	if err != nil {
		t.Fatal(err)
	}
	if repo.Algorithm() != digest.SHA512 {
		t.Errorf("expected %s, got %s", digest.SHA512, repo.Algorithm())
	}
	if got, ok, err := repo.Lookup(context.Background(), "dists/sid/InRelease"); err != nil || !ok || got.Digest != inRelease.Digest {
		t.Fatalf("expected %s, got %v %v, %v", inRelease.Digest, got.Digest, ok, err)
	}
}

// TestBuildFileMapReadsOnlyManifests skips blobs an index lists and the subject
// of a nested index.
func TestBuildFileMapReadsOnlyManifests(t *testing.T) {
	store := memory.New()
	config := push(t, store, ocispec.MediaTypeEmptyJSON, []byte("{}"))
	manifest := func(title string) ocispec.Descriptor {
		return pushJSON(t, store, ocispec.MediaTypeImageManifest, ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: config,
			Layers: []ocispec.Descriptor{layer(t, store, title, title)}})
	}
	subject := manifest("subject/file")
	nested := pushJSON(t, store, ocispec.MediaTypeImageIndex, ocispec.Index{MediaType: ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{manifest("pool/x.deb")}, Subject: &subject})
	blob := push(t, store, mediaTypeOctetStream, []byte(strings.Repeat("b", 1<<20)))

	target := &fetchLog{Store: store}
	files, err := buildFileMap(context.Background(), target, nested, blob)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := files["pool/x.deb"]; !ok || len(files) != 1 {
		t.Errorf("expected only pool/x.deb, got %v", files)
	}
	if slices.Contains(target.fetched, blob.Digest.String()) || slices.Contains(target.fetched, subject.Digest.String()) {
		t.Errorf("expected neither the blob nor the subject fetched, got %v", target.fetched)
	}
}
