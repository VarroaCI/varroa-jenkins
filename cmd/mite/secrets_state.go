package main

import (
	"encoding/json"
	"runtime/debug"
	"sync"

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
	a.secrets.state = next
}

// storeSecretsState stores the engine of a SecretsState. The receive loop calls
// it, so it takes no sendMu and makes no call. A message that it cannot read
// changes nothing. It ignores the declarations of the message.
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
	next := secretsState{mode: secretsOn, revision: m.Revision, engine: m.EngineName}
	if m.EngineName == "" {
		// Each read then gives InvalidReference.
		next.reader = secrets.NewReader(nil, streamTokens{a})
		a.setSecrets(next)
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
	next.reader = secrets.NewReader(engines, streamTokens{a})
	a.setSecrets(next)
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
		a.secrets.state = secretsState{mode: secretsOff}
	case a.secrets.state.mode != secretsOn:
		a.secrets.state = secretsState{mode: secretsUnknown}
	}
}
