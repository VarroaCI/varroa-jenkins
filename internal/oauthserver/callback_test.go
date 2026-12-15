package oauthserver

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luikyv/go-oidc/pkg/goidc"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// flowProvider is the session provider of the flow tests. It accepts the
// tokens of tokens and refuses the others.
type flowProvider struct {
	mode   auth.AuthMode
	tokens map[string]auth.Claims
}

func (p flowProvider) Mode() auth.AuthMode { return p.mode }

func (p flowProvider) Verify(_ context.Context, tok string) (*auth.Claims, error) {
	c, ok := p.tokens[tok]
	if !ok {
		return nil, errors.New("refused")
	}
	return &c, nil
}

func (flowProvider) CookieDomain() string              { return "" }
func (flowProvider) Discovery() ([]byte, []byte, bool) { return nil, nil, false }

// flowTokens holds the accounts of the flow tests. alice is the account of
// the User object alice with the UID uid-1.
func flowTokens() map[string]auth.Claims {
	return map[string]auth.Claims{
		"alice-token": {Subject: "alice", PreferredUsername: "alice"},
		"bob-token":   {Subject: "bob", PreferredUsername: "bob"},
		"owner-swap":  {Subject: "alice", PreferredUsername: "mallory"},
		"sub-swap":    {Subject: "mallory", PreferredUsername: "alice"},
	}
}

// flow is one server with its store, its users, and its handler. The
// handler runs the middleware, as the BFF does.
type flow struct {
	t     *testing.T
	st    *store.Store
	s     *Server
	users *fakeUsers
	h     http.Handler
}

// newFlow builds a flow over st with the static clients of the flow tests.
func newFlow(t *testing.T, st *store.Store, mode auth.AuthMode, tokens map[string]auth.Claims) *flow {
	t.Helper()
	return newFlowWith(t, st, mode, tokens)
}

// newFlowWith is newFlow with more static clients.
func newFlowWith(t *testing.T, st *store.Store, mode auth.AuthMode, tokens map[string]auth.Claims, extra ...StaticClient) *flow {
	t.Helper()
	cfg := testConfig()
	cfg.StaticClients = []StaticClient{
		{ClientID: "static1", ClientName: "Static", RedirectURIs: []string{"http://127.0.0.1/cb"}},
		{ClientID: "mixed", ClientName: "Mixed", RedirectURIs: []string{"https://c.example/cb", "http://127.0.0.1/cb"}, GrantTypes: []string{"authorization_code"}},
	}
	cfg.StaticClients = append(cfg.StaticClients, extra...)
	users := newFakeUsers()
	s, err := NewServer(cfg, "https://app.example.com", st, users, "ns", mode, slog.Default())
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	s.Register(mux)
	h := auth.AuthMiddlewareWith(auth.MiddlewareConfig{Provider: flowProvider{mode: mode, tokens: tokens}, OAuthEnabled: true}, mux, slog.Default())
	return &flow{t: t, st: st, s: s, users: users, h: h}
}

// consent starts a request with the authorize route. It gives the request
// ID and its binding cookie.
func (f *flow) consent() (string, *http.Cookie) {
	f.t.Helper()
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/oauth/authorize?"+validAuthorizeQuery().Encode(), nil))
	id := requestIDOf(f.t, rec)
	for _, c := range rec.Result().Cookies() {
		if c.Name == bindingCookiePrefix+id {
			return id, c
		}
	}
	f.t.Fatal("the authorize answer set no binding cookie")
	return "", nil
}

// callbackRequest builds a callback request. A nil cookie sends none, and
// an empty token sends no bearer.
func callbackRequest(id string, cookie *http.Cookie, token string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/oauth/authorize/"+id, nil)
	if cookie != nil {
		req.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value})
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

// callback sends a callback request through the handler and gives the
// answer.
func (f *flow) callback(id string, cookie *http.Cookie, token string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, callbackRequest(id, cookie, token))
	return rec
}

// decide writes the decision of a request, as the approve route does, at
// the read revision.
func (f *flow) decide(id, state, decision string, d store.Decider) {
	f.t.Helper()
	ctx := context.Background()
	_, raw, rev, err := f.st.ReadRequest(ctx, id)
	if err != nil {
		f.t.Fatalf("read request: %v", err)
	}
	var as goidc.AuthnSession
	if err := json.Unmarshal(raw, &as); err != nil {
		f.t.Fatalf("decode session: %v", err)
	}
	v, err := store.DecodeVarroa(as.Store["varroa"])
	if err != nil {
		f.t.Fatalf("decode request: %v", err)
	}
	v.State, v.Decision, v.Scope, v.Decider = state, decision, "mcp:write", d
	as.Store["varroa"] = v
	next, err := json.Marshal(&as)
	if err != nil {
		f.t.Fatalf("encode session: %v", err)
	}
	if _, err := f.st.UpdateRequest(ctx, id, next, rev); err != nil {
		f.t.Fatalf("update request: %v", err)
	}
}

// aliceDecider is the decider of an approval by alice with the UID uid-1.
func aliceDecider() store.Decider {
	return store.Decider{Sub: "alice", PreferredUsername: "alice", Owner: "alice", OwnerKind: "user", UserRef: "alice", UserUID: "uid-1"}
}

// approved starts a request and has alice approve it.
func (f *flow) approved() (string, *http.Cookie) {
	f.t.Helper()
	id, cookie := f.consent()
	f.decide(id, "approved", "approved", aliceDecider())
	return id, cookie
}

// errorCode gives the code of an error-page answer, or "".
func errorCode(rec *httptest.ResponseRecorder) string {
	code, ok := strings.CutPrefix(rec.Header().Get("Location"), "/oauth/error?code=")
	if !ok {
		return ""
	}
	return code
}

// callbackChecks covers the checks before the consuming write (R16).
func callbackChecks(t *testing.T) {
	ctx := context.Background()

	t.Run("the cookie of the authorize answer passes and pending goes to consent", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		id, cookie := f.consent()
		rec := f.callback(id, cookie, "alice-token")
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/oauth/consent?request="+id {
			t.Fatalf("code %d, Location %q; want the consent page", rec.Code, rec.Header().Get("Location"))
		}
	})

	t.Run("no cookie is wrong_browser", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		id, _ := f.consent()
		if got := errorCode(f.callback(id, nil, "alice-token")); got != "wrong_browser" {
			t.Fatalf("code %q, want wrong_browser", got)
		}
	})

	t.Run("another cookie is wrong_browser", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		id, _ := f.consent()
		other := &http.Cookie{Name: bindingCookiePrefix + id, Value: "not-the-binding"}
		if got := errorCode(f.callback(id, other, "alice-token")); got != "wrong_browser" {
			t.Fatalf("code %q, want wrong_browser", got)
		}
	})

	t.Run("the stored hash as the cookie is wrong_browser", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		id, cookie := f.consent()
		v := requestView(t, f.st, id)
		hashed := &http.Cookie{Name: cookie.Name, Value: v.BrowserHash}
		if got := errorCode(f.callback(id, hashed, "alice-token")); got != "wrong_browser" {
			t.Fatalf("code %q, want wrong_browser", got)
		}
	})

	t.Run("a decided request with no session is wrong_account", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		id, cookie := f.approved()
		if got := errorCode(f.callback(id, cookie, "")); got != "wrong_account" {
			t.Fatalf("code %q, want wrong_account", got)
		}
	})

	for _, token := range []string{"bob-token", "owner-swap", "sub-swap"} {
		t.Run("another account "+token+" is wrong_account", func(t *testing.T) {
			f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
			id, cookie := f.approved()
			if got := errorCode(f.callback(id, cookie, token)); got != "wrong_account" {
				t.Fatalf("code %q, want wrong_account", got)
			}
		})
	}

	t.Run("a vk or vma bearer gives no session", func(t *testing.T) {
		for _, token := range []string{"vk_prefix.secret", "vma_token"} {
			f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
			id, cookie := f.approved()
			if got := errorCode(f.callback(id, cookie, token)); got != "wrong_account" {
				t.Fatalf("bearer kind %s: code %q, want wrong_account", token[:3], got)
			}
		}
	})

	t.Run("a local token in ldap mode is wrong_account", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLDAP, nil)
		id, cookie := f.approved()
		if got := errorCode(f.callback(id, cookie, "alice-token")); got != "wrong_account" {
			t.Fatalf("code %q, want wrong_account", got)
		}
	})

	t.Run("a consuming request is request_used", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		id, cookie := f.consent()
		f.decide(id, "consuming", "approved", aliceDecider())
		if got := errorCode(f.callback(id, cookie, "alice-token")); got != "request_used" {
			t.Fatalf("code %q, want request_used", got)
		}
	})

	t.Run("an expired request is request_expired", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		id, cookie := f.approved()
		_, raw, rev, err := f.st.ReadRequest(ctx, id)
		if err != nil {
			t.Fatalf("read request: %v", err)
		}
		var as goidc.AuthnSession
		if err := json.Unmarshal(raw, &as); err != nil {
			t.Fatalf("decode session: %v", err)
		}
		as.ExpiresAt = int(time.Now().Add(-time.Minute).Unix())
		next, _ := json.Marshal(&as)
		if _, err := f.st.UpdateRequest(ctx, id, next, rev); err != nil {
			t.Fatalf("expire: %v", err)
		}
		if got := errorCode(f.callback(id, cookie, "alice-token")); got != "request_expired" {
			t.Fatalf("code %q, want request_expired", got)
		}
	})

	t.Run("a wildcard in the callback ID reads no request", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		f.consent()
		rec := f.callback("*", nil, "alice-token")
		if got := errorCode(rec); got != "request_expired" {
			t.Fatalf("code %q, want request_expired", got)
		}
	})

	t.Run("two callbacks on two replicas: one wins the consuming write", func(t *testing.T) {
		stores := newTestStores(t, store.Config{}, 2)
		a := newFlow(t, stores[0], auth.AuthModeLocal, flowTokens())
		b := newFlow(t, stores[1], auth.AuthModeLocal, flowTokens())
		id, cookie := a.approved()
		var wg sync.WaitGroup
		answers := make([]*httptest.ResponseRecorder, 2)
		for i, f := range []*flow{a, b} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				answers[i] = f.callback(id, cookie, "alice-token")
			}()
		}
		wg.Wait()
		used := 0
		for _, rec := range answers {
			if errorCode(rec) == "request_used" {
				used++
			}
		}
		if used != 1 {
			t.Fatalf("request_used answers %d, want exactly 1 of 2", used)
		}
	})

	t.Run("a store read error is temporarily_unavailable and changes nothing", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		id, cookie := f.approved()
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, callbackRequest(id, cookie, "alice-token").WithContext(canceled))
		if got := errorCode(rec); got != "temporarily_unavailable" {
			t.Fatalf("code %q, want temporarily_unavailable", got)
		}
		if v := requestView(t, f.st, id); v.State != "approved" {
			t.Fatalf("state %q after the failed read, want approved", v.State)
		}
	})

	t.Run("the Tx holds the new revision and the snapshot redirect URI", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		id, cookie := f.approved()
		_, _, before, err := f.st.ReadRequest(ctx, id)
		if err != nil {
			t.Fatalf("read request: %v", err)
		}
		var captured *store.Tx
		mux := http.NewServeMux()
		mux.Handle(pathAuthorize+"/{callback}", f.s.wrap(route{name: "callback", method: http.MethodGet}, func(w http.ResponseWriter, r *http.Request, tx *store.Tx) {
			f.s.callback(w, r, tx)
			captured = tx
		}))
		h := auth.AuthMiddlewareWith(auth.MiddlewareConfig{Provider: flowProvider{mode: auth.AuthModeLocal, tokens: flowTokens()}, OAuthEnabled: true}, mux, slog.Default())
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, callbackRequest(id, cookie, "alice-token"))
		if captured == nil {
			t.Fatal("the callback handler did not run")
		}
		if captured.RedirectURI != "http://127.0.0.1:5/cb" {
			t.Fatalf("tx redirect URI %q, want the snapshot URI", captured.RedirectURI)
		}
		if got := captured.Revisions["req."+id]; got <= before {
			t.Fatalf("tx revision %d, want above the read revision %d", got, before)
		}
	})
}

// TestCallback checks the callback wrapper: its checks (R16) and the steps
// after the library.
func TestCallback(t *testing.T) {
	t.Run("checks", callbackChecks)
	t.Run("after", callbackAfter)
}
