package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// askHomes calls GET /v1/homes the way a plugin does. header is the value of
// X-Varroa-Reads-Engine.
func askHomes(t *testing.T, m *secretsMite, token, header string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/homes", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	if header != "" {
		req.Header.Set("X-Varroa-Reads-Engine", header)
	}
	m.handleHomes(httptest.NewRecorder(), req)
}

// wantPlugin checks both places that make a snapshot.
func wantPlugin(t *testing.T, m *secretsMite, when string, want mitev1.EngineCredentials) {
	t.Helper()
	if got := m.currentSnapshot().EngineCredentials; got != want {
		t.Errorf("%s: the snapshot of a heartbeat says %d, want %d", when, got, want)
	}
	m.sendStateSnapshot(t.Context())
	m.gateway.mu.Lock()
	defer m.gateway.mu.Unlock()
	last := m.gateway.sent[len(m.gateway.sent)-1].GetStateSnapshot()
	if last == nil || last.EngineCredentials != want {
		t.Errorf("%s: the snapshot of a connect is %+v, want %d", when, last, want)
	}
}

// TestPluginIsKnownAfterItsRequest pins what a new mite process says about the
// plugin of its pod: nothing before the first request with the loopback token, and
// then the newest request. The answer of the request does not matter.
func TestPluginIsKnownAfterItsRequest(t *testing.T) {
	m := newSecretsMite(t, nil)
	list := func(token string) {
		t.Helper()
		if _, _, err := m.call(t, http.MethodGet, "/v1/secrets/declarations", token, ""); err != nil {
			t.Fatal(err)
		}
	}
	wantPlugin(t, m, "a new process", mitev1.EngineCredentialsPending)
	list("wrong")
	askHomes(t, m, "wrong", "1")
	askHomes(t, m, "wrong", "")
	wantPlugin(t, m, "requests with no token", mitev1.EngineCredentialsPending)

	list(m.loopbackToken) // 503
	wantPlugin(t, m, "a list before the first state", mitev1.EngineCredentialsRead)
	askHomes(t, m, m.loopbackToken, "")
	wantPlugin(t, m, "an older plugin", mitev1.EngineCredentialsUnspecified)
	askHomes(t, m, m.loopbackToken, "1")
	wantPlugin(t, m, "the header", mitev1.EngineCredentialsRead)

	askHomes(t, m, m.loopbackToken, "")
	m.noteDesiredSecretsEngine(false)
	list(m.loopbackToken) // 404
	wantPlugin(t, m, "a list with the feature off", mitev1.EngineCredentialsRead)
}

// TestHomesWithoutHeader pins that an older plugin gives an answer with its homes
// request, so its cell does not wait.
func TestHomesWithoutHeader(t *testing.T) {
	m := newSecretsMite(t, nil)
	askHomes(t, m, m.loopbackToken, "")
	wantPlugin(t, m, "the homes with no header", mitev1.EngineCredentialsUnspecified)
}

// TestNoListenerIsNotPending pins that a mite with no loopback listener does not say
// "not known yet", because no plugin can ever reach it.
func TestNoListenerIsNotPending(t *testing.T) {
	if got := newTestAgent(t).currentSnapshot().EngineCredentials; got != mitev1.EngineCredentialsUnspecified {
		t.Errorf("engine_credentials = %d, want 0", got)
	}
}
