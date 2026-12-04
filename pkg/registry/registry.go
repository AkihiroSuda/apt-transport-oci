// Package registry opens apt repositories published to OCI registries.
package registry

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"oras.land/oras-go/v2/registry"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/credentials"
)

// Client opens repositories with the credentials of their registry.
type Client struct {
	cache   auth.Cache
	clients sync.Map
	store   credentials.Store
	err     error
}

// NewClient reads the docker config, as apt reads auth.conf.
func NewClient() *Client {
	c := &Client{cache: auth.NewCache()}
	configPath, err := dockerConfigPath()
	if err == nil {
		c.store, err = credentials.NewStore(configPath, credentials.StoreOptions{})
	}
	c.err = err
	return c
}

func (c *Client) httpClient(timeout time.Duration) *http.Client {
	client, ok := c.clients.Load(timeout)
	if !ok {
		client, _ = c.clients.LoadOrStore(timeout, newClient(timeout))
	}
	return client.(*http.Client)
}

// Open fetches ref's root in one GET. A request fails after timeout without progress.
func (c *Client) Open(ctx context.Context, ref registry.Reference, timeout time.Duration) (*Repo, error) {
	// ref's registry, not the dialed host, as docker looks credentials up
	credential, err := c.credential(ctx, ref.Registry, timeout)
	if err != nil {
		return nil, fmt.Errorf("failed to get credentials of %s: %w", ref.Registry, err)
	}
	authClient := &auth.Client{
		Client:     c.httpClient(timeout),
		Cache:      c.cache,
		Credential: auth.StaticCredential(ref.Registry, credential),
	}
	repository := &remote.Repository{
		Reference: ref,
		Client:    authClient,
		// TODO: support insecure non-TLS registry
		PlainHTTP: isLoopback(ref.Registry),
	}
	repo, err := openRepo(ctx, repository, ref.ReferenceOrDefault())
	if err != nil {
		return nil, fmt.Errorf("failed to resolve ref=%q: %w", ref, err)
	}
	repo.blobs = repository.Blobs()
	return repo, nil
}

// isLoopback reports whether hostport is local, like containerd's docker.MatchLocalhost.
func isLoopback(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = strings.TrimSuffix(strings.TrimPrefix(hostport, "["), "]")
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
