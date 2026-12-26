package provider

import (
	"context"
	"errors"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/agent"
)

// sourceFunc is a KeySource that counts its calls.
type sourceFunc struct {
	calls int
	key   Key
	err   error
}

func (s *sourceFunc) Key(context.Context, string) (Key, error) {
	s.calls++
	return s.key, s.err
}

func TestKeyForUsesTheSource(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	r, err := NewRegistry(Config{Providers: []Endpoint{
		{Name: "engine", Kind: agent.ProviderAnthropic, Models: []string{"m"}, KeyRequired: true, KeyFromSource: true},
		{Name: "file", Kind: agent.ProviderAnthropic, Models: []string{"m"}, KeyRequired: true},
	}}, map[agent.ProviderKind]Factory{
		agent.ProviderAnthropic: func(Endpoint) (Provider, error) { return fakeProvider{}, nil },
	}, dir)
	if err != nil {
		t.Fatal(err)
	}
	// An old key file of the provider must stay without effect.
	writeKey(t, dir, "engine", "stub-old-file-key")
	writeKey(t, dir, "file", "stub-file-key")

	if _, err := r.KeyFor(t.Context(), "engine"); !errors.Is(err, ErrKeyUnavailable) {
		t.Errorf("no source: %v, want ErrKeyUnavailable", err)
	}
	source := &sourceFunc{key: NewKey([]byte("stub-source-key"))}
	with := r.WithKeySource(source)
	if !with.Available("engine") || source.calls != 0 {
		t.Errorf("Available made %d calls, want a provider that is available with no call", source.calls)
	}
	if k, err := with.LoadKey("engine"); err != nil || !k.Empty() || source.calls != 0 {
		t.Errorf("LoadKey: empty %t, %v, and %d calls; want no key and no call", k.Empty(), err, source.calls)
	}
	for name, want := range map[string]string{"engine": "stub-source-key", "file": "stub-file-key"} {
		if k, err := with.KeyFor(t.Context(), name); err != nil || mustBytes(t, k) != want {
			t.Errorf("%s: another key, or the error %v", name, err)
		}
	}
	if _, err := with.KeyFor(t.Context(), "absent"); !errors.Is(err, ErrKeyUnavailable) || source.calls != 1 {
		t.Errorf("an absent provider: %v after %d calls", err, source.calls)
	}
	source.err = &KeyRefusal{Provider: "engine", Text: "The cause."}
	if _, err := with.KeyFor(t.Context(), "engine"); !errors.Is(err, ErrKeyUnavailable) ||
		err.Error() != "Varroa cannot read the key of the provider engine. The cause." {
		t.Errorf("a refusal: %v", err)
	}
}
