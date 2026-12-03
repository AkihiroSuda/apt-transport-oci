package registry

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content/memory"
	"oras.land/oras-go/v2/errdef"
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := &fetchLog{Store: store}
			repo := &Repo{target: target, root: tc.root}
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
		repo := &Repo{target: store, root: index(manifest(newer), pool, dists)}
		for _, title := range []string{"dists/sid/InRelease", "pool/main/h/hello_1_amd64.deb", "dists/sid/InRelease"} {
			got, ok, err := repo.Lookup(context.Background(), title)
			if err != nil || !ok || strings.HasPrefix(title, "dists/") && got.Digest != newer.Digest {
				t.Errorf("%s: expected %s, got %v %v, %v", title, newer.Digest, got.Digest, ok, err)
			}
		}
	})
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
