package registry

import (
	"context"
	"encoding/json"
	"maps"
	"path"
	"strconv"
	"sync"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/singleflight"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/memory"
)

// fileMap maps layer titles to descriptors: the first manifest, then the rest on a miss.
// Batches map once at a time outside mu, so mapped titles are found meanwhile.
type fileMap struct {
	storage content.ReadOnlyStorage
	batches [][]ocispec.Descriptor

	mu     sync.Mutex
	files  map[string]ocispec.Descriptor
	mapped int // batches mapped

	mapping singleflight.Group // by batch
}

// newFileMap maps the layers of manifests as they're looked up.
func newFileMap(storage content.ReadOnlyStorage, manifests []ocispec.Descriptor) *fileMap {
	f := &fileMap{storage: storage}
	if len(manifests) > 0 {
		f.batches = append(f.batches, manifests[:1])
	}
	if len(manifests) > 1 {
		f.batches = append(f.batches, manifests[1:])
	}
	return f
}

// mappedFiles maps layers, all at once.
func mappedFiles(layers []ocispec.Descriptor) *fileMap {
	files := make(map[string]ocispec.Descriptor)
	addTitled(files, layers)
	return &fileMap{files: files}
}

// lookup returns the layer titled title, mapping batches until it's found.
func (f *fileMap) lookup(ctx context.Context, title string) (ocispec.Descriptor, bool, error) {
	title = path.Clean(title)
	for {
		f.mu.Lock()
		layer, ok := f.files[title]
		mapped := f.mapped
		f.mu.Unlock()
		if ok || mapped == len(f.batches) {
			return layer, ok, nil
		}
		if err := f.mapBatch(ctx, mapped); err != nil {
			return ocispec.Descriptor{}, false, err
		}
	}
}

// mapBatch maps batch i, unless it's mapped, keeping titles mapped before.
func (f *fileMap) mapBatch(ctx context.Context, i int) error {
	_, err, _ := f.mapping.Do(strconv.Itoa(i), func() (any, error) {
		f.mu.Lock()
		mapped := f.mapped > i
		f.mu.Unlock()
		if mapped {
			return nil, nil
		}
		files, err := buildFileMap(ctx, f.storage, f.batches[i]...)
		if err != nil {
			return nil, err
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		maps.Copy(files, f.files)
		f.files, f.mapped = files, i+1
		return nil, nil
	})
	return err
}

// addTitled adds the layers that have a title to files, keeping a title already there.
func addTitled(files map[string]ocispec.Descriptor, layers []ocispec.Descriptor) {
	for _, layer := range layers {
		title := layer.Annotations[ocispec.AnnotationTitle]
		if title == "" {
			continue
		}
		if _, ok := files[path.Clean(title)]; !ok {
			files[path.Clean(title)] = layer
		}
	}
}

// buildFileMap maps the layer titles under roots, keeping the first in index order.
// One oras.CopyGraph fetches each index and manifest once, 32 at a time, copying nothing.
func buildFileMap(ctx context.Context, storage content.ReadOnlyStorage, roots ...ocispec.Descriptor) (map[string]ocispec.Descriptor, error) {
	b, err := json.Marshal(ocispec.Index{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex, Manifests: roots})
	if err != nil {
		return nil, err
	}
	batch := content.NewDescriptorFromBytes(ocispec.MediaTypeImageIndex, b)
	listed := make(map[digest.Digest][]ocispec.Descriptor) // an index's manifests, a manifest's layers
	var mu sync.Mutex
	opts := oras.DefaultCopyGraphOptions
	// as containerd's images.Dispatch
	opts.Concurrency = 32
	opts.PreCopy = func(context.Context, ocispec.Descriptor) error {
		return oras.SkipNode
	}
	opts.FindSuccessors = func(ctx context.Context, fetcher content.Fetcher, node ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		// the batch index isn't fetched
		if node.Digest == batch.Digest {
			return roots, nil
		}
		var children []ocispec.Descriptor
		var err error
		if isIndex(node) {
			var b []byte
			if b, err = content.FetchAll(ctx, fetcher, node); err == nil {
				children, err = indexManifests(node, b)
			}
		} else {
			children, err = content.Successors(ctx, fetcher, node)
		}
		if err != nil {
			return nil, err
		}
		mu.Lock()
		listed[node.Digest] = children
		mu.Unlock()
		if isIndex(node) {
			return children, nil
		}
		return nil, nil
	}
	if err := oras.CopyGraph(ctx, storage, memory.New(), batch, opts); err != nil {
		return nil, err
	}
	// fetched in any order, mapped in index order
	files := make(map[string]ocispec.Descriptor)
	mapInOrder(files, listed, roots, make(map[digest.Digest]bool))
	return files, nil
}

// mapInOrder adds the titled layers under nodes to files, depth first in index order.
func mapInOrder(files map[string]ocispec.Descriptor, listed map[digest.Digest][]ocispec.Descriptor, nodes []ocispec.Descriptor, seen map[digest.Digest]bool) {
	for _, node := range nodes {
		if seen[node.Digest] {
			continue
		}
		seen[node.Digest] = true
		if isIndex(node) {
			mapInOrder(files, listed, listed[node.Digest], seen)
		} else {
			addTitled(files, listed[node.Digest])
		}
	}
}
