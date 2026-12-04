package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry"
)

const mediaTypeDockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"

// blobs is the fetching part of oras-go's registry.BlobStore.
type blobs interface {
	content.Fetcher
	registry.ReferenceFetcher
}

// Repo is an opened ref: its files by title and its blobs, which the caller verifies.
type Repo struct {
	blobs
	alg   digest.Algorithm
	files *fileMap
}

// openRepo fetches reference's root in one request, capped at 4 MiB, and keeps what it
// lists: an index's manifests, mapped on lookup, or a manifest's layers.
func openRepo(ctx context.Context, target oras.ReadOnlyTarget, reference string) (*Repo, error) {
	root, b, err := oras.FetchBytes(ctx, target, reference, oras.DefaultFetchBytesOptions)
	if err != nil {
		return nil, err
	}
	if isIndex(root) {
		manifests, err := indexManifests(root, b)
		if err != nil {
			return nil, err
		}
		return &Repo{alg: algorithm(root, manifests), files: newFileMap(target, manifests)}, nil
	}
	fetched := content.FetcherFunc(func(context.Context, ocispec.Descriptor) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(b)), nil
	})
	layers, err := content.Successors(ctx, fetched, root)
	if err != nil {
		return nil, err
	}
	return &Repo{alg: algorithm(root, layers), files: mappedFiles(layers)}, nil
}

// algorithm is that of the digests root lists. root's own is SHA-256 when the
// registry sends no Docker-Content-Digest.
func algorithm(root ocispec.Descriptor, listed []ocispec.Descriptor) digest.Algorithm {
	for _, desc := range listed {
		if desc.Digest.Validate() == nil {
			return desc.Digest.Algorithm()
		}
	}
	return root.Digest.Algorithm()
}

// Algorithm is the digest algorithm the ref's blobs are stored under.
func (r *Repo) Algorithm() digest.Algorithm {
	return r.alg
}

// Lookup returns the layer titled title. It maps the ref's first manifest, which
// holds the dists/ files, and the others only if title is not there.
func (r *Repo) Lookup(ctx context.Context, title string) (ocispec.Descriptor, bool, error) {
	return r.files.lookup(ctx, title)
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
