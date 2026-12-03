package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"sync"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/errgroup"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/memory"
	"oras.land/oras-go/v2/registry"
)

const mediaTypeDockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"

// blobs is the fetching part of oras-go's registry.BlobStore.
type blobs interface {
	content.Fetcher
	registry.ReferenceFetcher
}

// Repo is a resolved ref and its blobs, which the caller verifies.
type Repo struct {
	blobs
	target oras.ReadOnlyTarget
	root   ocispec.Descriptor

	mu       sync.Mutex
	files    map[string]ocispec.Descriptor // layers by title, of the manifests mapped
	unmapped []ocispec.Descriptor          // manifests of the ref not mapped yet
}

// Algorithm is the digest algorithm of the ref, which its blobs are stored under.
func (r *Repo) Algorithm() digest.Algorithm {
	return r.root.Digest.Algorithm()
}

// Lookup returns the layer titled title. It maps the ref's first manifest, which
// holds the dists/ files, and the others only if title is not there. A failed
// mapping is retried.
func (r *Repo) Lookup(ctx context.Context, title string) (ocispec.Descriptor, bool, error) {
	title = path.Clean(title)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.files == nil {
		manifests, err := r.manifests(ctx)
		if err != nil {
			return ocispec.Descriptor{}, false, err
		}
		r.unmapped = manifests
		if err := r.mapNext(ctx, 1); err != nil {
			return ocispec.Descriptor{}, false, err
		}
	}
	if layer, ok := r.files[title]; ok || len(r.unmapped) == 0 {
		return layer, ok, nil
	}
	if err := r.mapNext(ctx, len(r.unmapped)); err != nil {
		return ocispec.Descriptor{}, false, err
	}
	layer, ok := r.files[title]
	return layer, ok, nil
}

// mapNext maps the next n unmapped manifests. Titles mapped before win.
func (r *Repo) mapNext(ctx context.Context, n int) error {
	n = min(n, len(r.unmapped))
	files, err := buildFileMap(ctx, r.target, r.unmapped[:n]...)
	if err != nil {
		return err
	}
	maps.Copy(files, r.files)
	r.files, r.unmapped = files, r.unmapped[n:]
	return nil
}

// manifests returns the ref's manifests in order: its index's, or itself.
func (r *Repo) manifests(ctx context.Context) ([]ocispec.Descriptor, error) {
	if !isIndex(r.root) {
		return []ocispec.Descriptor{r.root}, nil
	}
	// verified and capped at 4 MiB
	_, b, err := oras.FetchBytes(ctx, r.target, r.root.Digest.String(), oras.DefaultFetchBytesOptions)
	if err != nil {
		return nil, err
	}
	return indexManifests(r.root, b)
}

func isIndex(desc ocispec.Descriptor) bool {
	return desc.MediaType == ocispec.MediaTypeImageIndex || desc.MediaType == mediaTypeDockerManifestList
}

// indexManifests returns the manifests of index, whose content is b, without
// the subject it may refer to.
func indexManifests(index ocispec.Descriptor, b []byte) ([]ocispec.Descriptor, error) {
	var i ocispec.Index
	if err := json.Unmarshal(b, &i); err != nil {
		return nil, fmt.Errorf("index %s: %w", index.Digest, err)
	}
	return i.Manifests, nil
}

// buildFileMap maps the title of each layer under roots to its descriptor.
// oras.CopyGraph reads only indexes and manifests, verified and capped at
// MaxMetadataBytes, and copies nothing.
func buildFileMap(ctx context.Context, storage content.ReadOnlyStorage, roots ...ocispec.Descriptor) (map[string]ocispec.Descriptor, error) {
	files := make(map[string]ocispec.Descriptor)
	var mu sync.Mutex
	opts := oras.DefaultCopyGraphOptions
	opts.PreCopy = func(context.Context, ocispec.Descriptor) error {
		return oras.SkipNode
	}
	opts.FindSuccessors = func(ctx context.Context, fetcher content.Fetcher, node ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		if isIndex(node) {
			b, err := content.FetchAll(ctx, fetcher, node)
			if err != nil {
				return nil, err
			}
			return indexManifests(node, b)
		}
		successors, err := content.Successors(ctx, fetcher, node)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		for _, layer := range successors {
			if title := layer.Annotations[ocispec.AnnotationTitle]; title != "" {
				files[path.Clean(title)] = layer
			}
		}
		return nil, nil
	}
	g, ctx := errgroup.WithContext(ctx)
	// up to 32 roots at once, as containerd's images.Dispatch
	g.SetLimit(32)
	for _, root := range roots {
		g.Go(func() error {
			return oras.CopyGraph(ctx, storage, memory.New(), root, opts)
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return files, nil
}
