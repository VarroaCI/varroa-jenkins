package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

const (
	oauthTestID      = "abcdefghijklmnopqrstuvwxyz"
	oauthTestBinding = "binding-value-of-the-browser"
	oauthTestDash    = "https://dash.example.com"
	oauthTestNS      = "varroa-system"
	oauthTestKey     = "vk_alicekey.secret"
)

// oauthTestTokens maps each session token of the stub provider to its
// claims. carol is a local account beside OIDC.
var oauthTestTokens = map[string]auth.Claims{
	"tok-alice":       {Subject: "alice-sub", PreferredUsername: "alice", Email: "alice@example.com", Name: "Alice"},
	"tok-bob":         {Subject: "bob-sub", PreferredUsername: "bob"},
	"tok-carol":       {Subject: "local:carol", PreferredUsername: "local:carol", UserUID: "uid-carol"},
	"tok-carol-nouid": {Subject: "local:carol", PreferredUsername: "local:carol"},
	"tok-carol-old":   {Subject: "local:carol", PreferredUsername: "local:carol", UserUID: "uid-old"},
	"tok-dave":        {Subject: "dave", PreferredUsername: "dave", UserUID: "uid-dave"},
	"tok-dave-nouid":  {Subject: "dave", PreferredUsername: "dave"},
}

// oauthTestStub verifies the tokens of oauthTestTokens in the given mode.
func oauthTestStub(mode auth.AuthMode) auth.Provider {
	return &stubProvider{mode: mode, verifyFn: func(token string) (*auth.Claims, error) {
		c, ok := oauthTestTokens[token]
		if !ok {
			return nil, errors.New("unknown token")
		}
		return &c, nil
	}}
}

// oauthTestKeys verifies one API key of alice.
type oauthTestKeys struct{}

func (oauthTestKeys) Verify(_ context.Context, token string) (*auth.Claims, error) {
	if token != oauthTestKey {
		return nil, errors.New("unknown key")
	}
	c := oauthTestTokens["tok-alice"]
	return &c, nil
}

func (oauthTestKeys) CheckKey(context.Context, string) (*auth.Claims, error) {
	return nil, errors.New("not used")
}

// oauthEnv is the router with a fake OAuthAdmin behind the authentication
// middleware with OAuth on, as the BFF runs it.
type oauthEnv struct {
	admin *fakeOAuthAdmin
	users *crdstore.Fake
	deps  *Dependencies
	h     http.Handler
}

func newOAuthEnv(t *testing.T, mode auth.AuthMode, p auth.Provider) *oauthEnv {
	t.Helper()
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	e := &oauthEnv{admin: newFakeOAuthAdmin(), users: crdstore.NewFake()}
	e.deps = &Dependencies{
		Store:             e.users,
		OperatorNamespace: oauthTestNS,
		DashboardURL:      oauthTestDash,
		IdentityConfig:    IdentityConfig{Mode: string(mode)},
		Logger:            discard,
		OAuthAdmin:        e.admin,
	}
	cfg := auth.MiddlewareConfig{Provider: p, KeyVerifier: oauthTestKeys{}, OAuthEnabled: true}
	e.h = auth.AuthMiddlewareWith(cfg, NewRouter(e.deps), discard)
	return e
}

// addUser stores the User object name with the UID uid.
func (e *oauthEnv) addUser(name, uid string) {
	crdstore.MustSeed(e.users, &v1alpha1.User{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: oauthTestNS, UID: types.UID(uid),
	}})
}

// pendingRequest is a pending request of a static client with loopback
// redirect URIs only. Nobody has read it.
func pendingRequest() store.RequestView {
	return store.RequestView{
		ID:        oauthTestID,
		ExpiresAt: time.Now().Add(5 * time.Minute),
		Varroa: store.VarroaRequest{
			State:       "pending",
			Nonce:       "nonce-1",
			BrowserHash: store.BrowserHash(oauthTestBinding),
			Ceiling:     "mcp:write",
			Scope:       "mcp:write offline_access",
			Client: store.Snapshot{
				ID: "cli", Name: "Example", Kind: "static", Verified: true,
				RedirectURI: "http://127.0.0.1:5555/callback", LoopbackOnly: true,
			},
		},
	}
}

// oauthCall is one request through the router. bearer is the Authorization
// bearer value, session the varroa_token cookie, and binding the value of
// the binding cookie of oauthTestID. An empty value sends nothing.
type oauthCall struct {
	method, path, body string
	bearer, session    string
	binding            string
	origins            []string
}

func (e *oauthEnv) do(t *testing.T, c oauthCall) *httptest.ResponseRecorder {
	t.Helper()
	var body io.Reader = http.NoBody
	if c.body != "" {
		body = strings.NewReader(c.body)
	}
	r := httptest.NewRequest(c.method, c.path, body)
	if c.bearer != "" {
		r.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	if c.session != "" {
		r.AddCookie(&http.Cookie{Name: "varroa_token", Value: c.session})
	}
	if c.binding != "" {
		r.AddCookie(&http.Cookie{Name: store.BindingCookiePrefix + oauthTestID, Value: c.binding})
	}
	for _, o := range c.origins {
		r.Header.Add("Origin", o)
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	return w
}

// readCall reads oauthTestID with the bearer token and the binding cookie.
func readCall(bearer, binding string) oauthCall {
	return oauthCall{method: http.MethodGet, path: "/api/v1/oauth/requests/" + oauthTestID, bearer: bearer, binding: binding}
}

// errCode answers the code field of an error answer.
func errCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	return body.Code
}

func wantStatus(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status = %d, want %d; body=%s", w.Code, status, w.Body.String())
	}
	if status >= 400 && status != http.StatusUnauthorized {
		if got := errCode(t, w); got != code {
			t.Fatalf("code = %q, want %q; body=%s", got, code, w.Body.String())
		}
	}
}

func readAnswer(t *testing.T, w *httptest.ResponseRecorder) oauthRequestAnswer {
	t.Helper()
	var a oauthRequestAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	return a
}

func TestOAuthRequest(t *testing.T) {
	t.Run("read", oauthRequestRead)
	t.Run("decide", oauthRequestDecide)
}

func oauthRequestRead(t *testing.T) {
	t.Run("first reader binds", func(t *testing.T) {
		e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
		e.admin.put(pendingRequest())
		w := e.do(t, readCall("tok-alice", oauthTestBinding))
		wantStatus(t, w, http.StatusOK, "")
		a := readAnswer(t, w)
		if a.ID != oauthTestID || a.State != "pending" || a.Nonce != "nonce-1" || a.SignedInAs != "alice" || a.Ceiling != "mcp:write" {
			t.Fatalf("answer = %+v", a)
		}
		if a.Client.Kind != "static" || !a.Client.Verified || a.Client.Name != "Example" || !a.Client.LoopbackOnly {
			t.Fatalf("client = %+v", a.Client)
		}
		if a.RedirectURI != "http://127.0.0.1:5555/callback" || a.RedirectHost != "127.0.0.1:5555" {
			t.Fatalf("redirect = %q %q", a.RedirectURI, a.RedirectHost)
		}
		if _, err := time.Parse(time.RFC3339, a.ExpiresAt); err != nil {
			t.Fatalf("expiresAt %q: %v", a.ExpiresAt, err)
		}
		if got := e.admin.request(oauthTestID).Varroa.BoundTo; got != "alice" {
			t.Fatalf("stored boundTo = %q, want alice", got)
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("Cache-Control = %q", w.Header().Get("Cache-Control"))
		}
		// A second read of the same account binds nothing new.
		wantStatus(t, e.do(t, readCall("tok-alice", oauthTestBinding)), http.StatusOK, "")
		if e.admin.binds != 1 {
			t.Fatalf("binds = %d, want 1", e.admin.binds)
		}
	})

	t.Run("binding cookie", func(t *testing.T) {
		for name, binding := range map[string]string{
			"none":               "",
			"another browser":    "binding-of-another-browser",
			"the hash as cookie": store.BrowserHash(oauthTestBinding),
		} {
			t.Run(name, func(t *testing.T) {
				e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
				e.admin.put(pendingRequest())
				wantStatus(t, e.do(t, readCall("tok-alice", binding)), http.StatusForbidden, "wrong_browser")
				if e.admin.binds != 0 {
					t.Fatal("a refused read bound the request")
				}
			})
		}
	})

	t.Run("a bind writes only the request that the reader read", func(t *testing.T) {
		e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
		const otherID = "zyxwvutsrqponmlkjihgfedcba"
		e.admin.put(pendingRequest())
		other := pendingRequest()
		other.ID = otherID
		e.admin.put(other)
		wantStatus(t, e.do(t, readCall("tok-alice", oauthTestBinding)), http.StatusOK, "")
		if got := e.admin.request(otherID).Varroa.BoundTo; got != "" {
			t.Fatalf("other request boundTo = %q, want unbound", got)
		}
	})

	t.Run("another account", func(t *testing.T) {
		e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
		e.admin.put(pendingRequest())
		wantStatus(t, e.do(t, readCall("tok-alice", oauthTestBinding)), http.StatusOK, "")
		wantStatus(t, e.do(t, readCall("tok-bob", oauthTestBinding)), http.StatusForbidden, "wrong_account")
	})

	t.Run("a lost bind reads the binding again", func(t *testing.T) {
		e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
		e.admin.put(pendingRequest())
		e.admin.beforeWrite = func() {
			v := e.admin.request(oauthTestID)
			v.Varroa.BoundTo = "bob"
			e.admin.put(v)
		}
		wantStatus(t, e.do(t, readCall("tok-alice", oauthTestBinding)), http.StatusForbidden, "wrong_account")
		if got := e.admin.request(oauthTestID).Varroa.BoundTo; got != "bob" {
			t.Fatalf("boundTo = %q, want bob", got)
		}
	})

	t.Run("a key credential", func(t *testing.T) {
		e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
		e.admin.put(pendingRequest())
		wantStatus(t, e.do(t, readCall(oauthTestKey, oauthTestBinding)), http.StatusForbidden, "")
		if e.admin.binds != 0 {
			t.Fatal("a key bound the request")
		}
	})

	t.Run("no credential", func(t *testing.T) {
		e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
		e.admin.put(pendingRequest())
		wantStatus(t, e.do(t, readCall("", oauthTestBinding)), http.StatusUnauthorized, "")
	})

	t.Run("a missing record answers 404 before the cookie check", func(t *testing.T) {
		e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
		wantStatus(t, e.do(t, readCall("tok-alice", "")), http.StatusNotFound, "")
	})

	t.Run("a store fault answers 503", func(t *testing.T) {
		e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
		e.admin.put(pendingRequest())
		e.admin.readErr = errors.New("leader read failed")
		w := e.do(t, readCall("tok-alice", oauthTestBinding))
		wantStatus(t, w, http.StatusServiceUnavailable, "")
		if !strings.Contains(w.Body.String(), `"error":"temporarily_unavailable"`) {
			t.Fatalf("body = %s", w.Body.String())
		}
	})

	t.Run("the bearer token decides over the cookie", func(t *testing.T) {
		e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
		e.admin.put(pendingRequest())
		c := readCall("tok-alice", oauthTestBinding)
		c.session = "tok-bob"
		wantStatus(t, e.do(t, c), http.StatusOK, "")
		if got := e.admin.request(oauthTestID).Varroa.BoundTo; got != "alice" {
			t.Fatalf("boundTo = %q, want alice", got)
		}
		// The cookie alone is a session too.
		c = readCall("", oauthTestBinding)
		c.session = "tok-bob"
		wantStatus(t, e.do(t, c), http.StatusForbidden, "wrong_account")
	})

	t.Run("loopbackOnly comes from the snapshot", func(t *testing.T) {
		for _, loopbackOnly := range []bool{false, true} {
			e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
			v := pendingRequest()
			v.Varroa.Client.LoopbackOnly = loopbackOnly
			e.admin.put(v)
			w := e.do(t, readCall("tok-alice", oauthTestBinding))
			wantStatus(t, w, http.StatusOK, "")
			if got := readAnswer(t, w).Client.LoopbackOnly; got != loopbackOnly {
				t.Fatalf("loopbackOnly = %v, want %v", got, loopbackOnly)
			}
		}
	})

	t.Run("expired", func(t *testing.T) {
		e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
		v := pendingRequest()
		v.ExpiresAt = time.Now().Add(-time.Second)
		e.admin.put(v)
		w := e.do(t, readCall("tok-alice", oauthTestBinding))
		wantStatus(t, w, http.StatusOK, "")
		if got := readAnswer(t, w).State; got != "expired" {
			t.Fatalf("state = %q, want expired", got)
		}
		if e.admin.binds != 0 {
			t.Fatal("an expired request was bound")
		}
		// Another account passes the check: nobody bound the request.
		wantStatus(t, e.do(t, readCall("tok-bob", oauthTestBinding)), http.StatusOK, "")
		// The bucket TTL removes the key.
		e.admin.remove(oauthTestID)
		wantStatus(t, e.do(t, readCall("tok-alice", oauthTestBinding)), http.StatusNotFound, "")
	})

	t.Run("states", func(t *testing.T) {
		for _, state := range []string{"approved", "denied", "consuming", "used"} {
			e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
			v := pendingRequest()
			v.Varroa.State = state
			v.Varroa.BoundTo = "alice"
			e.admin.put(v)
			w := e.do(t, readCall("tok-alice", oauthTestBinding))
			wantStatus(t, w, http.StatusOK, "")
			if got := readAnswer(t, w).State; got != state {
				t.Fatalf("state = %q, want %q", got, state)
			}
		}
	})

	t.Run("a local token in ldap mode gets 401", func(t *testing.T) {
		s, _, signer := ldapTestServer(t)
		e := newOAuthEnv(t, auth.AuthModeLDAP, s.deps.LDAP)
		e.deps.LDAP = s.deps.LDAP
		// A User object with the subject of the token changes nothing.
		e.addUser("alex", "uid-alex")
		e.admin.put(pendingRequest())
		wantStatus(t, e.do(t, readCall(localProviderToken(t, signer), oauthTestBinding)), http.StatusUnauthorized, "")
		if got := e.admin.request(oauthTestID).Varroa.BoundTo; got != "" {
			t.Fatalf("boundTo = %q, want unbound", got)
		}
		w := e.do(t, readCall(ldapSessionToken(t, signer, ldapTestClientID, "alex"), oauthTestBinding))
		wantStatus(t, w, http.StatusOK, "")
		if got := readAnswer(t, w).SignedInAs; got != "alex" {
			t.Fatalf("signedInAs = %q, want alex", got)
		}
	})

	t.Run("routes and methods", func(t *testing.T) {
		e := newOAuthEnv(t, auth.AuthModeOIDC, oauthTestStub(auth.AuthModeOIDC))
		e.admin.put(pendingRequest())
		for _, c := range []struct {
			method, path string
			status       int
			allow        string
		}{
			{http.MethodPost, "/api/v1/oauth/requests/" + oauthTestID, http.StatusMethodNotAllowed, "GET"},
			{http.MethodGet, "/api/v1/oauth/requests/" + oauthTestID + "/approve", http.StatusMethodNotAllowed, "POST"},
			{http.MethodDelete, "/api/v1/oauth/requests/" + oauthTestID + "/deny", http.StatusMethodNotAllowed, "POST"},
			{http.MethodGet, "/api/v1/oauth/requests/", http.StatusNotFound, ""},
			{http.MethodPost, "/api/v1/oauth/requests/" + oauthTestID + "/other", http.StatusNotFound, ""},
		} {
			w := e.do(t, oauthCall{method: c.method, path: c.path, bearer: "tok-alice", binding: oauthTestBinding})
			if w.Code != c.status || w.Header().Get("Allow") != c.allow {
				t.Fatalf("%s %s = %d Allow %q, want %d Allow %q", c.method, c.path, w.Code, w.Header().Get("Allow"), c.status, c.allow)
			}
		}
	})

	t.Run("oauth off", func(t *testing.T) {
		discard := slog.New(slog.NewTextHandler(io.Discard, nil))
		deps := &Dependencies{Logger: discard, DashboardURL: oauthTestDash}
		cfg := auth.MiddlewareConfig{Provider: oauthTestStub(auth.AuthModeOIDC)}
		h := auth.AuthMiddlewareWith(cfg, NewRouter(deps), discard)
		for _, c := range []struct{ method, path string }{
			{http.MethodGet, "/api/v1/oauth/requests/" + oauthTestID},
			{http.MethodPost, "/api/v1/oauth/requests/" + oauthTestID + "/approve"},
			{http.MethodPost, "/api/v1/oauth/requests/" + oauthTestID + "/deny"},
		} {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(c.method, c.path, http.NoBody))
			if w.Code != http.StatusNotFound {
				t.Fatalf("%s %s = %d, want 404", c.method, c.path, w.Code)
			}
		}
	})
}

func TestOAuthRedirectHost(t *testing.T) {
	for uri, want := range map[string]string{
		"https://App.Example.com/cb":         "app.example.com",
		"https://app.example.com:8443/cb":    "app.example.com:8443",
		"http://127.0.0.1:5555/callback":     "127.0.0.1:5555",
		"http://[::1]/callback":              "[::1]",
		"cursor://anysphere.cursor/callback": "cursor://anysphere.cursor",
		"com.example.app:/oauth2redirect":    "com.example.app:",
		"%zz":                                "",
	} {
		if got := oauthRedirectHost(uri); got != want {
			t.Errorf("oauthRedirectHost(%q) = %q, want %q", uri, got, want)
		}
	}
}
