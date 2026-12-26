package main

import (
	"context"
	"net/http"
	"sync"
	"time"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// pluginRefreshWait bounds one call of the plugin, so an apply of the items never
// waits longer for a plugin that does not answer.
const pluginRefreshWait = 2 * time.Second

// readsEngineHeader marks a homes request of a plugin with the provider of declared
// credentials.
const readsEngineHeader = "X-Varroa-Reads-Engine"

// pluginNote holds what the plugin of the pod told this mite process.
type pluginNote struct {
	mu sync.Mutex
	// asked is true after the first request, and reads is the answer of the newest.
	asked, reads bool
	// confirmed is the revision of the declarations that the plugin has.
	confirmed string
}

// noteHomesAsk records a homes request of the plugin. The caller checked the
// loopback token.
func (a *Agent) noteHomesAsk(r *http.Request) {
	a.notePluginAsk(r.Header.Get(readsEngineHeader) == "1")
}

// noteDeclarationsAsk records a request for the list of the declarations. Only a
// plugin with the provider makes it, so each answer counts.
func (a *Agent) noteDeclarationsAsk() { a.notePluginAsk(true) }

func (a *Agent) notePluginAsk(reads bool) {
	a.plugin.mu.Lock()
	defer a.plugin.mu.Unlock()
	a.plugin.asked, a.plugin.reads = true, reads
}

// engineCredentials says whether the plugin of the pod reads declarations. With no
// loopback listener, no plugin can reach this mite.
func (a *Agent) engineCredentials() mitev1.EngineCredentials {
	a.plugin.mu.Lock()
	defer a.plugin.mu.Unlock()
	switch {
	case a.loopbackListener == nil, a.plugin.asked && !a.plugin.reads:
		return mitev1.EngineCredentialsUnspecified
	case !a.plugin.asked:
		return mitev1.EngineCredentialsPending
	default:
		return mitev1.EngineCredentialsRead
	}
}

// refreshPluginSecrets makes the plugin read the present declarations, and waits at
// most wait for its answer. It answers true when the plugin has them. It makes no
// call for a revision that the plugin confirmed, with the secrets engine off, or
// with no Jenkins token.
func (a *Agent) refreshPluginSecrets(ctx context.Context, wait time.Duration) bool {
	state := a.currentSecrets()
	if state.mode != secretsOn {
		return false
	}
	a.plugin.mu.Lock()
	confirmed := a.plugin.confirmed == state.revision
	a.plugin.mu.Unlock()
	if confirmed {
		return true
	}
	if a.currentJenkinsToken() == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	if err := a.getJenkinsClient().RefreshSecrets(ctx); err != nil {
		a.Logger.Info("the plugin did not read the new declarations; it asks again on its own", "revision", state.revision, "error", err)
		return false
	}
	a.plugin.mu.Lock()
	defer a.plugin.mu.Unlock()
	a.plugin.confirmed = state.revision
	return true
}
