package assistantconfig

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/provider"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
	"github.com/varroaci/varroa-jenkins/internal/secrets/providers"
)

// engineKeyLife is the longest time that a key of the secrets engine stays in
// memory.
const engineKeyLife = 300 * time.Second

// EngineSource is what one process needs to read the keys of the model providers
// from the secrets engine. A nil EngineSource means that the feature is off: a
// provider with a reference then gets no key.
type EngineSource struct {
	// Engines returns the SecretsEngine objects, and false while the process does
	// not know them yet.
	Engines func() ([]*v1alpha1.SecretsEngine, bool)
	// Tokens signs the identity of each read.
	Tokens secrets.TokenSource
	// Report gets each refused read, with a *secrets.Error. Nil reports nothing.
	Report func(providerName string, err error)
	// Open makes the provider of an engine. Nil is providers.Open.
	Open func(v1alpha1.SecretsEngineSpec) (secrets.Provider, error)
	// Now is the clock of the cache. Nil is time.Now.
	Now func() time.Time
}

// Build is the function Build with this source for the keys of the providers that
// have a reference. Each snapshot has its own cache of keys.
func (s *EngineSource) Build(obj *v1alpha1.AssistantConfig, factories map[agent.ProviderKind]provider.Factory, keyDir string) *Snapshot {
	snap := build(obj, factories, keyDir)
	keys := EngineKeys{Refs: map[string]v1alpha1.AssistantEngineRef{}}
	if obj != nil {
		for _, p := range obj.Spec.Providers {
			if p.EngineRef != nil {
				keys.Refs[p.Name] = *p.EngineRef
			}
		}
	}
	if s != nil {
		keys.Reader, keys.Report = &engineReader{source: s}, s.Report
	}
	snap.Registry = snap.Registry.WithKeySource(keys)
	return snap
}

// EngineKeys is the provider.KeySource of one snapshot. It reads the key of a
// provider from the secrets engine.
type EngineKeys struct {
	// Reader reads the engine. Nil means that the feature is off.
	Reader secrets.Reader
	// Refs maps the name of a provider to its reference.
	Refs map[string]v1alpha1.AssistantEngineRef
	// Report gets each refused read, with a *secrets.Error. Nil reports nothing.
	Report func(providerName string, err error)
}

// Key implements provider.KeySource. A refusal is a *provider.KeyRefusal.
func (k EngineKeys) Key(ctx context.Context, name string) (provider.Key, error) {
	key, err := k.read(ctx, name)
	if err == nil {
		return key, nil
	}
	refused := secrets.NewError(secrets.ReasonEngineUnreachable)
	_ = errors.As(err, &refused)
	// A run that ends during the read refuses nothing.
	if k.Report != nil && ctx.Err() == nil {
		k.Report(name, refused)
	}
	return provider.Key{}, &provider.KeyRefusal{Provider: name, Text: refused.Text()}
}

func (k EngineKeys) read(ctx context.Context, name string) (provider.Key, error) {
	ref, ok := k.Refs[name]
	if !ok || k.Reader == nil {
		return provider.Key{}, secrets.NewError(secrets.ReasonInvalidReference)
	}
	found, err := k.Reader.Read(ctx, secrets.Subject{Purpose: identity.PurposeAssistant, ModelProvider: name},
		[]secrets.Ref{{Engine: ref.Engine, Role: ref.Role, Path: ref.Path, Fields: []string{ref.Field}}})
	if err != nil {
		return provider.Key{}, err
	}
	// A model provider takes a key with no space around it, as in a key file.
	raw := bytes.TrimSpace(found[0].Fields[ref.Field].Reveal())
	if len(raw) == 0 {
		missing := secrets.NewError(secrets.ReasonFieldMissing)
		missing.Field = ref.Field
		return provider.Key{}, missing
	}
	return provider.NewKey(raw), nil
}

// engineReader is the secrets.Reader of one snapshot. A changed SecretsEngine object
// gives a new reader with an empty cache, so a key never outlives the settings that
// it came with.
type engineReader struct {
	source *EngineSource

	mu sync.Mutex
	// uid and generation name the object that reader is for.
	uid        types.UID
	generation int64
	reader     secrets.Reader
}

// Read implements secrets.Reader.
func (r *engineReader) Read(ctx context.Context, by secrets.Subject, refs []secrets.Ref) ([]secrets.Secret, error) {
	reader, err := r.current()
	if err != nil {
		return nil, err
	}
	return reader.Read(ctx, by, refs)
}

func (r *engineReader) current() (secrets.Reader, error) {
	engines, known := r.source.Engines()
	if !known {
		return nil, secrets.NewError(secrets.ReasonIdentityUnavailable)
	}
	engine := v1alpha1.OldestSecretsEngine(engines)
	if engine == nil {
		return nil, secrets.NewError(secrets.ReasonInvalidReference)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reader != nil && r.uid == engine.UID && r.generation == engine.Generation {
		return r.reader, nil
	}
	open, now := r.source.Open, r.source.Now
	if open == nil {
		open = providers.Open
	}
	if now == nil {
		now = time.Now
	}
	p, err := open(engine.Spec)
	if err != nil {
		// The Ready condition of the object has the text of the error.
		return nil, secrets.NewError(secrets.ReasonInvalidReference)
	}
	r.uid, r.generation = engine.UID, engine.Generation
	r.reader = secrets.NewCache(secrets.NewReader(map[string]secrets.Provider{engine.Name: p}, r.source.Tokens), engineKeyLife, now)
	return r.reader, nil
}
