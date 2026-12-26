package provider

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/varroaci/varroa-jenkins/internal/agent"
)

// Factory builds the adapter for one endpoint.
type Factory func(e Endpoint) (Provider, error)

// Entry is one configured provider with its adapter.
type Entry struct {
	Endpoint Endpoint
	Provider Provider
}

// Registry holds the configured providers in config order. It reads a key
// file on every LoadKey call, so a rotated key takes effect without a restart.
type Registry struct {
	cfg     Config
	entries []Entry
	byName  map[string]int
	keyDir  string
	source  KeySource
}

// NewRegistry builds one adapter for each endpoint with the factory of its
// kind. It fails when a kind has no factory.
func NewRegistry(c Config, factories map[agent.ProviderKind]Factory, keyDir string) (*Registry, error) {
	r := &Registry{cfg: c, byName: map[string]int{}, keyDir: keyDir}
	for _, e := range c.Providers {
		f, ok := factories[e.Kind]
		if !ok || f == nil {
			return nil, fmt.Errorf("provider %s: no factory for kind %q", e.Name, e.Kind)
		}
		p, err := f(e)
		if err != nil {
			return nil, fmt.Errorf("provider %s: %w", e.Name, err)
		}
		r.byName[e.Name] = len(r.entries)
		r.entries = append(r.entries, Entry{Endpoint: e, Provider: p})
	}
	return r, nil
}

// WithKeySource returns a copy of the registry that gets the key of each endpoint
// with KeyFromSource from s.
func (r *Registry) WithKeySource(s KeySource) *Registry {
	out := *r
	out.source = s
	return &out
}

// Config returns the decoded configuration the registry was built from.
func (r *Registry) Config() Config { return r.cfg }

// Get returns the entry with the name.
func (r *Registry) Get(name string) (Entry, bool) {
	i, ok := r.byName[name]
	if !ok {
		return Entry{}, false
	}
	return r.entries[i], true
}

// Default returns the entry marked default.
func (r *Registry) Default() (Entry, bool) {
	for _, e := range r.entries {
		if e.Endpoint.Default {
			return e, true
		}
	}
	return Entry{}, false
}

// List returns every entry in config order.
func (r *Registry) List() []Entry {
	out := make([]Entry, len(r.entries))
	copy(out, r.entries)
	return out
}

// HasModel reports whether the provider exists and lists the model.
func (r *Registry) HasModel(provider, model string) bool {
	e, ok := r.Get(provider)
	if !ok {
		return false
	}
	for _, m := range e.Endpoint.Models {
		if m == model {
			return true
		}
	}
	return false
}

// Available reports whether the provider exists and can be called. A provider
// that needs a key needs a non-empty key file. A provider with KeyFromSource is
// available with no call to the source, which answers at the model call.
func (r *Registry) Available(name string) bool {
	e, ok := r.Get(name)
	if !ok {
		return false
	}
	if !e.Endpoint.KeyRequired || e.Endpoint.KeyFromSource {
		return true
	}
	k, err := r.LoadKey(name)
	return err == nil && !k.Empty()
}

// KeyFor returns the key of one model call. It asks the key source for a provider
// with KeyFromSource, and it never reads the key file of such a provider.
func (r *Registry) KeyFor(ctx context.Context, name string) (Key, error) {
	e, ok := r.Get(name)
	if !ok || !e.Endpoint.KeyFromSource {
		return r.LoadKey(name)
	}
	if r.source == nil {
		return Key{}, fmt.Errorf("%w: no key source for %s", ErrKeyUnavailable, name)
	}
	return r.source.Key(ctx, name)
}

// LoadKey reads the key file of the provider on every call. The file is named
// after the provider. A provider that needs no key, or that has KeyFromSource,
// gives an empty Key and no error.
func (r *Registry) LoadKey(name string) (Key, error) {
	e, ok := r.Get(name)
	if !ok {
		return Key{}, fmt.Errorf("%w: unknown provider %q", ErrKeyUnavailable, name)
	}
	if !e.Endpoint.KeyRequired || e.Endpoint.KeyFromSource {
		return Key{}, nil
	}
	raw, err := os.ReadFile(filepath.Join(r.keyDir, name))
	if err != nil {
		return Key{}, fmt.Errorf("%w: read key for %s: %v", ErrKeyUnavailable, name, err) //nolint:errorlint // the sentinel is the caller-visible error
	}
	return NewKey(bytes.TrimSpace(raw)), nil
}
