package oauthserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/luikyv/go-oidc/pkg/goidc"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// testVerifier is the PKCE verifier of the challenge in validAuthorizeQuery.
const testVerifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"

// refreshClient declares the refresh_token grant type, so offline_access
// gives it a refresh token.
var refreshClient = StaticClient{
	ClientID:     "refresh1",
	ClientName:   "Refresh",
	RedirectURIs: []string{"http://127.0.0.1/cb"},
	GrantTypes:   []string{"authorization_code", "refresh_token"},
}

// codeFor runs the authorize route with q, has alice approve the request,
// runs the callback with the token of alice, and gives the code.
func (f *flow) codeFor(q url.Values) string {
	f.t.Helper()
	return f.codeForScope(q, "mcp:write")
}

// codeForScope is codeFor with the scope that alice approves.
func (f *flow) codeForScope(q url.Values, approved string) string {
	f.t.Helper()
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/oauth/authorize?"+q.Encode(), nil))
	id := requestIDOf(f.t, rec)
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == bindingCookiePrefix+id {
			cookie = c
		}
	}
	if cookie == nil {
		f.t.Fatal("the authorize answer set no binding cookie")
	}
	f.decideScope(id, approved)
	return codeFrom(f.t, f.callback(id, cookie, "alice-token"))
}

// codeFrom checks an approval answer and gives its code.
func codeFrom(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	codeAnswer(t, rec)
	u, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	return u.Query().Get("code")
}

// codeForm is the form of a code redemption with static1.
func codeForm(code, verifier string) url.Values {
	return url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {"http://127.0.0.1:5/cb"},
		"code_verifier": {verifier},
		"client_id":     {"static1"},
	}
}

// token sends a form to the token route and gives the answer.
func (f *flow) token(form url.Values) *httptest.ResponseRecorder {
	return f.post("/api/v1/oauth/token", form)
}

// post sends a form to path through the flow handler and gives the answer.
func (f *flow) post(path string, form url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, r)
	return rec
}

// errorOf reads the error field of a JSON error answer, or "".
func errorOf(rec *httptest.ResponseRecorder) string {
	body := rec.Body.String()
	const key = `"error":"`
	i := strings.Index(body, key)
	if i < 0 {
		return ""
	}
	rest := body[i+len(key):]
	j := strings.Index(rest, `"`)
	if j < 0 {
		return ""
	}
	return rest[:j]
}

// authorizeError sends q to the authorize route and gives the error of the
// client redirect. It fails when the answer is not a client redirect.
func authorizeError(t *testing.T, f *flow, q url.Values) string {
	t.Helper()
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/oauth/authorize?"+q.Encode(), nil))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("code %d; want 303 to the client", rec.Code)
	}
	u, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || !strings.HasPrefix(rec.Header().Get("Location"), "http://127.0.0.1:5/cb?") {
		t.Fatalf("Location %q is not the client redirect", rec.Header().Get("Location"))
	}
	return u.Query().Get("error")
}

// TestPKCE checks the PKCE rules of the authorize and token routes (R10).
func TestPKCE(t *testing.T) {
	t.Run("missing challenge is refused at authorize", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		q := validAuthorizeQuery()
		q.Del("code_challenge")
		q.Del("code_challenge_method")
		if got := authorizeError(t, f, q); got != "invalid_request" {
			t.Fatalf("error %q, want invalid_request", got)
		}
	})

	t.Run("plain method is refused at authorize", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		q := validAuthorizeQuery()
		q.Set("code_challenge_method", "plain")
		if got := authorizeError(t, f, q); got != "invalid_request" {
			t.Fatalf("error %q, want invalid_request", got)
		}
	})

	t.Run("wrong verifier is refused and revokes with code-reuse", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		var reasons []string
		st.Revoked = func(rec *store.GrantRecord, _ string) { reasons = append(reasons, rec.RevokedReason) }
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		code := f.codeFor(validAuthorizeQuery())
		rec := f.token(codeForm(code, testVerifier+"x"))
		if rec.Code != http.StatusBadRequest || errorOf(rec) != "invalid_grant" {
			t.Fatalf("code %d, error %q; want 400 invalid_grant", rec.Code, errorOf(rec))
		}
		if len(reasons) != 1 || reasons[0] != "code-reuse" {
			t.Fatalf("revocations %v; want one code-reuse", reasons)
		}
	})

	t.Run("verifier of a bad length is refused", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		code := f.codeFor(validAuthorizeQuery())
		rec := f.token(codeForm(code, "short"))
		if rec.Code != http.StatusBadRequest || errorOf(rec) == "" {
			t.Fatalf("code %d, body %s; want a 400 error", rec.Code, rec.Body.String())
		}
	})
}

// TestResource checks the resource rules at authorize and at the token
// route (R10, R28).
func TestResource(t *testing.T) {
	t.Run("an upper-case host and a final slash pass at authorize", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		q := validAuthorizeQuery()
		q.Set("resource", "https://APP.example.com/api/v1/mcp/")
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/oauth/authorize?"+q.Encode(), nil))
		if rec.Code != http.StatusFound || !strings.HasPrefix(rec.Header().Get("Location"), "/oauth/consent?request=") {
			t.Fatalf("code %d, Location %q; want the consent page", rec.Code, rec.Header().Get("Location"))
		}
	})

	t.Run("another resource is refused at authorize with invalid_target", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		q := validAuthorizeQuery()
		q.Set("resource", "https://other.example/api/v1/mcp")
		if got := authorizeError(t, f, q); got != "invalid_target" {
			t.Fatalf("error %q, want invalid_target", got)
		}
	})

	t.Run("an upper-case host and a final slash pass at the token route", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		code := f.codeFor(validAuthorizeQuery())
		form := codeForm(code, testVerifier)
		form.Set("resource", "https://APP.example.com/api/v1/mcp/")
		if rec := f.token(form); rec.Code != http.StatusOK {
			t.Fatalf("code %d, body %s; want 200", rec.Code, rec.Body.String())
		}
	})

	t.Run("another resource is refused at the token route with invalid_target", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		code := f.codeFor(validAuthorizeQuery())
		form := codeForm(code, testVerifier)
		form.Set("resource", "https://other.example/api/v1/mcp")
		rec := f.token(form)
		if rec.Code != http.StatusBadRequest || errorOf(rec) != "invalid_target" {
			t.Fatalf("code %d, error %q; want 400 invalid_target", rec.Code, errorOf(rec))
		}
	})
}

// TestIss checks that the success and the error redirects carry iss (R16).
func TestIss(t *testing.T) {
	const iss = "https://app.example.com"

	t.Run("success redirect carries iss", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		id, cookie := f.approved()
		codeAnswer(t, f.callback(id, cookie, "alice-token"))
	})

	t.Run("error redirect at authorize carries iss", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		q := validAuthorizeQuery()
		q.Set("scope", "openid")
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/oauth/authorize?"+q.Encode(), nil))
		u, err := url.Parse(rec.Header().Get("Location"))
		if err != nil {
			t.Fatalf("parse Location: %v", err)
		}
		if got := u.Query().Get("iss"); got != iss {
			t.Fatalf("iss %q, want %q", got, iss)
		}
		if got := u.Query().Get("error"); got != "invalid_scope" {
			t.Fatalf("error %q, want invalid_scope", got)
		}
	})
}

// TestScope checks the scope rules (R10, R28, R40): openid is refused,
// offline_access gives a refresh token only to a client that declares
// refresh_token, and a narrowed scope stays in the access entry.
func TestScope(t *testing.T) {
	t.Run("openid is refused", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		q := validAuthorizeQuery()
		q.Set("scope", "openid mcp:write")
		if got := authorizeError(t, f, q); got != "invalid_scope" {
			t.Fatalf("error %q, want invalid_scope", got)
		}
	})

	t.Run("offline_access gives no refresh token to a client without refresh_token", func(t *testing.T) {
		f := newFlow(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens())
		q := validAuthorizeQuery()
		q.Set("client_id", "mixed")
		q.Set("scope", "mcp:write offline_access")
		code := f.codeFor(q)
		form := codeForm(code, testVerifier)
		form.Set("client_id", "mixed")
		rec := f.token(form)
		if rec.Code != http.StatusOK {
			t.Fatalf("code %d, body %s; want 200", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), `"refresh_token"`) {
			t.Fatal("a client without refresh_token got a refresh token")
		}
	})

	t.Run("offline_access gives a refresh token to a client that declares it", func(t *testing.T) {
		f := newFlowWith(t, newTestStore(t, store.Config{}), auth.AuthModeLocal, flowTokens(), refreshClient)
		q := validAuthorizeQuery()
		q.Set("client_id", "refresh1")
		q.Set("scope", "mcp:write offline_access")
		code := f.codeFor(q)
		form := codeForm(code, testVerifier)
		form.Set("client_id", "refresh1")
		rec := f.token(form)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"refresh_token"`) {
			t.Fatalf("code %d, body %s; want 200 with a refresh token", rec.Code, rec.Body.String())
		}
	})

	t.Run("a narrowed scope is kept in the access entry", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		q := validAuthorizeQuery()
		q.Set("scope", "mcp:read mcp:write")
		code := f.codeForScope(q, "mcp:read mcp:write")
		form := codeForm(code, testVerifier)
		form.Set("scope", "mcp:read")
		rec := f.token(form)
		if rec.Code != http.StatusOK {
			t.Fatalf("code %d, body %s; want 200", rec.Code, rec.Body.String())
		}
		var body struct {
			AccessToken string `json:"access_token"`
			Scope       string `json:"scope"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode token answer: %v", err)
		}
		if body.Scope != "mcp:read" {
			t.Fatalf("answer scope %q, want mcp:read", body.Scope)
		}
		id, ok := store.TokenGrantID("vma_", body.AccessToken)
		if !ok {
			t.Fatal("the access token has no grant ID")
		}
		key, _ := store.GrantKey(id)
		rec2, _, err := st.ReadGrant(context.Background(), key)
		if err != nil {
			t.Fatalf("read grant: %v", err)
		}
		if len(rec2.AccessTokens) == 0 || rec2.AccessTokens[len(rec2.AccessTokens)-1].Scope != "mcp:read" {
			t.Fatal("the access entry does not hold the narrowed scope")
		}
	})
}

// decideScope is decide with the approved scope of the request.
func (f *flow) decideScope(id, scope string) {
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
	v.State, v.Decision, v.Scope, v.Decider = "approved", "approved", scope, aliceDecider()
	as.Store["varroa"] = v
	next, err := json.Marshal(&as)
	if err != nil {
		f.t.Fatalf("encode session: %v", err)
	}
	if _, err := f.st.UpdateRequest(ctx, id, next, rev); err != nil {
		f.t.Fatalf("update request: %v", err)
	}
}
