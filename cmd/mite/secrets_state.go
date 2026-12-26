package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
)

// secretsMemoryLimit makes the garbage collector work before the memory limit of
// the container, because 16 large reads use most of it.
const secretsMemoryLimit = 96 << 20

// secretsMode says what the mite knows about the secrets engine.
type secretsMode int

const (
	// secretsUnknown is the mode of a new process.
	secretsUnknown secretsMode = iota
	secretsOn
	secretsOff
)

// secretsState is the last word of the operator about the secrets engine. It is
// in memory only, and it stays when the stream ends.
type secretsState struct {
	mode     secretsMode
	revision string
	engine   string
	spec     v1alpha1.SecretsEngineSpec
	// reader reads with spec. A changed spec gets a new reader, so a read keeps
	// the settings that it started with.
	reader secrets.Reader
	// cache is reader with a memory of secretsCacheLife, for the lookups of a scan.
	cache *secrets.Cache
	// byTenant holds the declarations by the tenant and the id.
	byTenant map[string]map[string]v1alpha1.EngineCredential
}

// secretsCacheLife is the life of an answer for a lookup of a scan. A scan asks for
// the same credential many times.
const secretsCacheLife = time.Minute

// declarations answers the list for the plugin, in the order of the names.
func (s *secretsState) declarations() secretsDeclarations {
	out := secretsDeclarations{Revision: s.revision, Tenants: []secretsTenantDeclarations{}}
	for _, tenant := range slices.Sorted(maps.Keys(s.byTenant)) {
		entry := secretsTenantDeclarations{Tenant: tenant, Credentials: []secretsDeclaration{}}
		for _, id := range slices.Sorted(maps.Keys(s.byTenant[tenant])) {
			c := s.byTenant[tenant][id]
			entry.Credentials = append(entry.Credentials, secretsDeclaration{
				ID: c.ID, Kind: c.Kind, Use: c.Use, Description: c.Description, Filename: c.Filename, Username: c.Username,
			})
		}
		out.Tenants = append(out.Tenants, entry)
	}
	return out
}

// readDeclarations reads the declarations of m. The error names a tenant and holds
// no part of a declaration.
func readDeclarations(m *mitev1.SecretsState) (map[string]map[string]v1alpha1.EngineCredential, error) {
	byTenant := make(map[string]map[string]v1alpha1.EngineCredential, len(m.Tenants))
	for _, t := range m.Tenants {
		if t == nil {
			continue
		}
		var list []v1alpha1.EngineCredential
		if err := json.Unmarshal([]byte(t.CredentialsJson), &list); err != nil {
			return nil, fmt.Errorf("the declarations of the tenant %q are not readable", t.Tenant)
		}
		byID := make(map[string]v1alpha1.EngineCredential, len(list))
		for _, c := range list {
			byID[c.ID] = c
		}
		byTenant[t.Tenant] = byID
	}
	return byTenant, nil
}

// secretsHolder guards the state. The receive loop writes it, and the loopback
// routes read it.
type secretsHolder struct {
	mu         sync.Mutex
	state      secretsState
	limitsOnce sync.Once
}

// currentSecrets returns a copy of the state.
func (a *Agent) currentSecrets() secretsState {
	a.secrets.mu.Lock()
	defer a.secrets.mu.Unlock()
	return a.secrets.state
}

func (a *Agent) setSecrets(next secretsState) {
	a.secrets.mu.Lock()
	defer a.secrets.mu.Unlock()
	a.secrets.replace(next)
}

// replace stores next and removes each kept value of the last state. A read that
// waits for the engine at this time keeps no answer. A read that asks the replaced
// cache later keeps its answer there for secretsCacheLife, and only a read with the
// replaced state can get it. The caller holds mu.
func (h *secretsHolder) replace(next secretsState) {
	if h.state.cache != nil {
		h.state.cache.Clear()
	}
	h.state = next
}

// storeSecretsState stores the engine and the declarations of a SecretsState. The
// receive loop calls it, so it takes no sendMu and waits for no call. A message that it
// cannot read changes nothing.
func (a *Agent) storeSecretsState(m *mitev1.SecretsState) {
	if m == nil {
		return
	}
	a.secrets.limitsOnce.Do(func() {
		if debug.SetMemoryLimit(-1) > secretsMemoryLimit {
			debug.SetMemoryLimit(secretsMemoryLimit)
		}
	})
	if now := a.currentSecrets(); now.mode == secretsOn && now.revision == m.Revision {
		return
	}
	byTenant, err := readDeclarations(m)
	if err != nil {
		a.Logger.Error("the last declarations of the secrets engine stay", "revision", m.Revision, "error", err)
		return
	}
	next := secretsState{mode: secretsOn, revision: m.Revision, engine: m.EngineName, byTenant: byTenant}
	store := func(engines map[string]secrets.Provider) {
		next.reader = secrets.NewReader(engines, streamTokens{a})
		next.cache = secrets.NewCache(next.reader, secretsCacheLife, a.secretsNow)
		a.setSecrets(next)
		// The receive loop does not wait for Jenkins.
		go a.refreshPluginSecrets(context.Background(), a.pluginWait)
	}
	if m.EngineName == "" {
		// Each read then gives InvalidReference.
		store(nil)
		a.Logger.Info("the cluster has no secrets engine", "revision", m.Revision)
		return
	}
	if err := json.Unmarshal([]byte(m.EngineJson), &next.spec); err != nil {
		a.Logger.Error("the settings of the secrets engine are not readable, the last ones stay", "revision", m.Revision)
		return
	}
	engines := map[string]secrets.Provider{}
	provider, err := a.openEngine(next.spec)
	if err != nil {
		// Each read then gives InvalidReference.
		a.Logger.Error("the settings of the secrets engine are not usable", "engine", m.EngineName, "error", err)
	} else {
		engines[m.EngineName] = provider
	}
	store(engines)
	a.Logger.Info("stored the settings of the secrets engine", "engine", m.EngineName, "revision", m.Revision)
}

// noteDesiredSecretsEngine reads the field secrets_engine of a desired state at
// its arrival. A desired state never turns the engine on, because it does not hold
// the engine.
func (a *Agent) noteDesiredSecretsEngine(on bool) {
	a.secrets.mu.Lock()
	defer a.secrets.mu.Unlock()
	switch {
	case !on:
		a.secrets.replace(secretsState{mode: secretsOff})
	case a.secrets.state.mode != secretsOn:
		a.secrets.replace(secretsState{mode: secretsUnknown})
	}
}
