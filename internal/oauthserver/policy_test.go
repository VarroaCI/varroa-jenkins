package oauthserver

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luikyv/go-oidc/pkg/goidc"

	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

const testCanonical = "https://app.example.com/api/v1/mcp"

// authorizeCtxRequest gives a request of the authorize route with a Tx that
// holds the snapshot of a static client.
func authorizeCtxRequest(t *testing.T, grantTypes ...string) (*http.Request, *store.Tx) {
	t.Helper()
	tx := &store.Tx{Route: "authorize", Snapshot: &store.Snapshot{
		ID: "static1", Name: "Static", Kind: "static", Verified: true,
		RedirectURI: "http://127.0.0.1:5/cb", GrantTypes: grantTypes,
	}}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/oauth/authorize", nil)
	return req.WithContext(store.ContextWithTx(req.Context(), tx)), tx
}

// decodeSession round-trips a session through JSON, as the store saves it.
func decodeSession(t *testing.T, as *goidc.AuthnSession) *goidc.AuthnSession {
	t.Helper()
	raw, err := json.Marshal(as)
	if err != nil {
		t.Fatalf("marshal session: %v", err)
	}
	var out goidc.AuthnSession
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal session: %v", err)
	}
	return &out
}

func TestPolicy(t *testing.T) {
	t.Run("first call starts a consent request", func(t *testing.T) {
		p := NewPolicy(false, testCanonical)
		req, tx := authorizeCtxRequest(t, "authorization_code", "refresh_token")
		as := &goidc.AuthnSession{ID: "abc123", AuthorizationParameters: goidc.AuthorizationParameters{Scopes: "mcp:write"}}
		w := httptest.NewRecorder()
		status, err := p.Authenticate(w, req, as, nil)
		if err != nil || status != goidc.StatusPending {
			t.Fatalf("status %v, err %v; want pending", status, err)
		}
		if w.Code != http.StatusFound || w.Header().Get("Location") != "/oauth/consent?request=abc123" {
			t.Fatalf("code %d, Location %q", w.Code, w.Header().Get("Location"))
		}
		res := w.Result()
		cookies := res.Cookies()
		if len(cookies) != 1 {
			t.Fatalf("%d cookies, want 1", len(cookies))
		}
		c := cookies[0]
		if c.Name != "varroa_oauth_abc123" || c.Path != "/api/v1/oauth" || !c.HttpOnly || !c.Secure ||
			c.SameSite != http.SameSiteLaxMode || c.MaxAge != 600 {
			t.Fatalf("cookie attributes %+v", c)
		}
		v, err := store.DecodeVarroa(as.Store["varroa"])
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if v.BrowserHash != store.BrowserHash(c.Value) {
			t.Fatal("the stored browser hash is not the hash of the cookie value")
		}
		if strings.Contains(string(mustJSON(t, as)), c.Value) {
			t.Fatal("the session holds the cookie value")
		}
		if v.State != "pending" || len(v.Nonce) != 43 || v.Scope != "mcp:write" || v.Client.ID != "static1" {
			t.Fatalf("request %+v", v)
		}
		if tx.Snapshot == nil {
			t.Fatal("the snapshot went")
		}
	})

	t.Run("loopback issuer drops Secure", func(t *testing.T) {
		p := NewPolicy(true, "http://localhost:3000/api/v1/mcp")
		req, _ := authorizeCtxRequest(t)
		w := httptest.NewRecorder()
		as := &goidc.AuthnSession{ID: "loop1", AuthorizationParameters: goidc.AuthorizationParameters{Scopes: "mcp:read"}}
		if _, err := p.Authenticate(w, req, as, nil); err != nil {
			t.Fatalf("authenticate: %v", err)
		}
		cookies := w.Result().Cookies()
		if len(cookies) != 1 || cookies[0].Secure {
			t.Fatalf("cookies %+v, want one without Secure", cookies)
		}
	})

	t.Run("a saved session decodes after the round trip", func(t *testing.T) {
		p := NewPolicy(false, testCanonical)
		req, _ := authorizeCtxRequest(t, "authorization_code")
		as := &goidc.AuthnSession{ID: "rt1", AuthorizationParameters: goidc.AuthorizationParameters{Scopes: "mcp:read"}}
		if _, err := p.Authenticate(httptest.NewRecorder(), req, as, nil); err != nil {
			t.Fatalf("authenticate: %v", err)
		}
		loaded := decodeSession(t, as)
		v, err := store.DecodeVarroa(loaded.Store["varroa"])
		if err != nil {
			t.Fatalf("decode after load: %v", err)
		}
		if v.State != "pending" || v.BrowserHash == "" || v.Nonce == "" || v.Client.ID != "static1" {
			t.Fatalf("request after load %+v", v)
		}
	})

	t.Run("a value that does not decode sets the fault and starts nothing", func(t *testing.T) {
		p := NewPolicy(false, testCanonical)
		req, tx := authorizeCtxRequest(t)
		as := &goidc.AuthnSession{ID: "bad1", Store: map[string]any{"varroa": "not an object"}}
		w := httptest.NewRecorder()
		status, err := p.Authenticate(w, req, as, nil)
		if err == nil || status != goidc.StatusFailure {
			t.Fatalf("status %v, err %v; want failure", status, err)
		}
		if !tx.Fault {
			t.Fatal("tx.Fault is not set")
		}
		if w.Code != http.StatusOK || w.Header().Get("Location") != "" || len(w.Result().Cookies()) != 0 {
			t.Fatalf("code %d, Location %q; want no answer", w.Code, w.Header().Get("Location"))
		}
	})

	t.Run("ceiling for each scope form", func(t *testing.T) {
		cases := map[string]string{
			"mcp:read":                "mcp:read",
			"mcp:write":               "mcp:write",
			"mcp:read mcp:write":      "mcp:write",
			"offline_access mcp:read": "mcp:read",
			"":                        "mcp:write",
		}
		for scope, want := range cases {
			p := NewPolicy(false, testCanonical)
			req, _ := authorizeCtxRequest(t)
			as := &goidc.AuthnSession{ID: "c1", AuthorizationParameters: goidc.AuthorizationParameters{Scopes: scope}}
			if _, err := p.Authenticate(httptest.NewRecorder(), req, as, nil); err != nil {
				t.Fatalf("scope %q: %v", scope, err)
			}
			v, _ := store.DecodeVarroa(as.Store["varroa"])
			if v.Ceiling != want {
				t.Fatalf("scope %q: ceiling %q, want %q", scope, v.Ceiling, want)
			}
		}
	})

	t.Run("approved consuming request sets the grant", func(t *testing.T) {
		p := NewPolicy(false, testCanonical)
		req, _ := authorizeCtxRequest(t)
		as := &goidc.AuthnSession{ID: "ok1", AuthorizationParameters: goidc.AuthorizationParameters{Scopes: "mcp:write offline_access"}, Store: map[string]any{
			"varroa": store.VarroaRequest{
				State: "consuming", Decision: "approved", Scope: "mcp:write",
				Client:  store.Snapshot{ID: "static1", GrantTypes: []string{"authorization_code", "refresh_token"}},
				Decider: store.Decider{Sub: "alice", Owner: "alice", OwnerKind: "user"},
			},
		}}
		status, err := p.Authenticate(httptest.NewRecorder(), req, as, nil)
		if err != nil || status != goidc.StatusSuccess {
			t.Fatalf("status %v, err %v; want success", status, err)
		}
		if as.Subject != "alice" || as.Username != "alice" {
			t.Fatalf("subject %q, username %q", as.Subject, as.Username)
		}
		if as.GrantedScopes != "mcp:write offline_access" {
			t.Fatalf("granted scopes %q", as.GrantedScopes)
		}
		if len(as.GrantedResources) != 1 || as.GrantedResources[0] != testCanonical {
			t.Fatalf("granted resources %v", as.GrantedResources)
		}
	})

	t.Run("offline_access only when the client may refresh", func(t *testing.T) {
		p := NewPolicy(false, testCanonical)
		req, _ := authorizeCtxRequest(t)
		as := &goidc.AuthnSession{ID: "ok2", AuthorizationParameters: goidc.AuthorizationParameters{Scopes: "mcp:read offline_access"}, Store: map[string]any{
			"varroa": store.VarroaRequest{
				State: "consuming", Decision: "approved", Scope: "mcp:read",
				Client:  store.Snapshot{ID: "static1", GrantTypes: []string{"authorization_code"}},
				Decider: store.Decider{Sub: "alice", Owner: "alice", OwnerKind: "user"},
			},
		}}
		if _, err := p.Authenticate(httptest.NewRecorder(), req, as, nil); err != nil {
			t.Fatalf("authenticate: %v", err)
		}
		if as.GrantedScopes != "mcp:read" {
			t.Fatalf("granted scopes %q, want mcp:read", as.GrantedScopes)
		}
	})

	refused := map[string]string{
		"denied":    "denied",
		"pending":   "pending",
		"consuming": "consuming",
	}
	for name, state := range refused {
		t.Run("state "+name+" is access denied", func(t *testing.T) {
			p := NewPolicy(false, testCanonical)
			req, _ := authorizeCtxRequest(t)
			as := &goidc.AuthnSession{ID: "no1", Store: map[string]any{
				"varroa": store.VarroaRequest{State: state, Decision: "denied", Decider: store.Decider{Sub: "alice"}},
			}}
			status, err := p.Authenticate(httptest.NewRecorder(), req, as, nil)
			if status != goidc.StatusFailure {
				t.Fatalf("status %v, want failure", status)
			}
			var gerr goidc.Error
			if !errors.As(err, &gerr) || gerr.Code != goidc.ErrorCodeAccessDenied {
				t.Fatalf("error %v, want access_denied", err)
			}
		})
	}

	t.Run("no Tx gives a failure", func(t *testing.T) {
		p := NewPolicy(false, testCanonical)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/oauth/authorize", nil)
		status, err := p.Authenticate(httptest.NewRecorder(), req, &goidc.AuthnSession{ID: "x"}, nil)
		if status != goidc.StatusFailure || !errors.Is(err, errNoTx) {
			t.Fatalf("status %v, err %v; want failure with no Tx", status, err)
		}
	})
}

// mustJSON marshals v for a text check.
func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}
