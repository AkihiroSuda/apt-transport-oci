package registry

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry"
)

func TestIsLoopback(t *testing.T) {
	for hostport, want := range map[string]bool{
		"localhost":      true,
		"localhost:5000": true,
		"127.0.0.1":      true,
		"127.0.0.1:5000": true,
		"[::1]":          true,
		"[::1]:5000":     true,
		"ghcr.io":        false,
		"10.0.0.1:5000":  false,
	} {
		if got := isLoopback(hostport); got != want {
			t.Errorf("isLoopback(%q): expected %v, got %v", hostport, want, got)
		}
	}
}

// TestOpenTimeout fails a registry that stops sending, before the headers or in
// the body of Open's GET, after the timeout given to Open.
func TestOpenTimeout(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	manifest := []byte(`{"schemaVersion":2,"mediaType":"` + ocispec.MediaTypeImageManifest + `"}`)
	for name, inBody := range map[string]bool{"headers": false, "body": true} {
		t.Run(name, func(t *testing.T) {
			done := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if inBody {
					w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
					w.Header().Set("Docker-Content-Digest", digest.FromBytes(manifest).String())
					w.Header().Set("Content-Length", strconv.Itoa(len(manifest)))
					if r.Method == http.MethodHead {
						return
					}
					w.Write(manifest[:1])
					w.(http.Flusher).Flush()
				}
				select {
				case <-r.Context().Done():
				case <-done:
				}
			}))
			defer srv.Close()
			defer close(done)
			ref, err := registry.ParseReference(strings.TrimPrefix(srv.URL, "http://") + "/repo:tag")
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			repo, err := NewClient().Open(context.Background(), ref, 100*time.Millisecond)
			if err == nil {
				_, _, err = repo.Lookup(context.Background(), "InRelease")
			}
			var netErr net.Error
			if !errors.As(err, &netErr) || !netErr.Timeout() || time.Since(start) > 5*time.Second {
				t.Errorf("expected a timeout soon after 100ms, got %v after %v", err, time.Since(start))
			}
		})
	}
}

// TestOpen fetches the ref's root with one GET, with or without
// Docker-Content-Digest, which oras-go computes from the body.
func TestOpen(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	layer := ocispec.Descriptor{MediaType: "application/octet-stream", Digest: digest.FromString("x"), Size: 1,
		Annotations: map[string]string{ocispec.AnnotationTitle: "dists/sid/InRelease"}}
	manifest, err := json.Marshal(ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Layers: []ocispec.Descriptor{layer}})
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		status       int
		digestHeader bool
	}{
		"digest header":    {http.StatusOK, true},
		"no digest header": {http.StatusOK, false},
		"not found":        {http.StatusNotFound, true},
		"server error":     {http.StatusInternalServerError, true},
	} {
		t.Run(name, func(t *testing.T) {
			var methods []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				methods = append(methods, r.Method)
				if tc.status != http.StatusOK {
					w.WriteHeader(tc.status)
					return
				}
				w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
				if tc.digestHeader {
					w.Header().Set("Docker-Content-Digest", digest.FromBytes(manifest).String())
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(manifest)))
				w.Write(manifest)
			}))
			defer srv.Close()
			ref, err := registry.ParseReference(strings.TrimPrefix(srv.URL, "http://") + "/repo:tag")
			if err != nil {
				t.Fatal(err)
			}
			repo, err := NewClient().Open(context.Background(), ref, time.Second)
			if ok := tc.status == http.StatusOK; ok != (err == nil) {
				t.Fatalf("expected success=%v, got %v", ok, err)
			}
			if err == nil {
				// the manifest's layers are taken from the GET
				if got, ok, err := repo.Lookup(context.Background(), "dists/sid/InRelease"); err != nil || !ok || got.Digest != layer.Digest {
					t.Errorf("expected %s, got %v %v, %v", layer.Digest, got.Digest, ok, err)
				}
			}
			if !slices.Equal(methods, []string{http.MethodGet}) {
				t.Errorf("expected one GET, got %v", methods)
			}
		})
	}
}
