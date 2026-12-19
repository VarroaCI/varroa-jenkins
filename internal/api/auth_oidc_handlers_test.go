package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// --- normalizeReturn tests ---

func TestNormalizeReturn(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"", "/"},
		{"/", "/"},
		{"/controllers", "/controllers"},
		{"/controllers/ns/name", "/controllers/ns/name"},
		{"controllers", "/controllers"},
		{"//controllers", "/"},
		{"https://evil.com", "/"},
		{"//evil.com/path", "/"},
		{"/../etc", "/"},
		{"/./path", "/"},
		{"/..", "/"},
		{"/foo/../bar", "/"},
		{"/foo/./bar", "/"},
		{"/api/v1/auth/login", "/api/v1/auth/login"},
		{"/\\evil.com", "/"},
		{"/\t/evil.com", "/"},
		{"/\n/evil.com", "/"},
		{"/ok\\path", "/"},
		{"/%09/evil.com", "/"},
		{"/%5Cevil.com", "/"},
		{"/%2e%2e//x", "/"},
		{"/%2E%2e/x", "/"},
		{"/a%2fb", "/"},
		{"/a%2Fb", "/"},
		{"/job/x?from=https://a/b", "/job/x?from=https://a/b"},
		{"/a?b=/./c", "/a?b=/./c"},
		{"/?a=b", "/?a=b"},
		{"/cli-auth?port=49152&state=AbC_-09xyz&name=varroactl%40box", "/cli-auth?port=49152&state=AbC_-09xyz&name=varroactl%40box"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := normalizeReturn(tt.input)
			if got != tt.expected {
				t.Errorf("normalizeReturn(%q) = %q, want %q", tt.input, got, tt.expected)
			}
			if again := normalizeReturn(got); again != got {
				t.Errorf("normalizeReturn is not idempotent: %q then %q", got, again)
			}
		})
	}
}

// --- signStatePayload / state validation tests ---

func TestSignStatePayload(t *testing.T) {
	secret := []byte("01234567890123456789012345678901")
	nonce := "abc123nonce"
	returnPath := "/controllers"
	expiry := time.Now().Unix() + 300

	// Test encodeStateCookie produces consistent results
	cookie1, err := encodeStateCookie(secret, nonce, returnPath, expiry)
	if err != nil {
		t.Fatal(err)
	}
	if cookie1 == "" {
		t.Fatal("expected non-empty cookie")
	}

	cookie2, err := encodeStateCookie(secret, nonce, returnPath, expiry)
	if err != nil {
		t.Fatal(err)
	}
	if cookie1 != cookie2 {
		t.Error("cookie not deterministic")
	}

	// Different secret
	cookie3, _ := encodeStateCookie([]byte("different_key_12345678901234567890"), nonce, returnPath, expiry)
	if cookie1 == cookie3 {
		t.Error("different secret should produce different cookie")
	}

	// Different nonce
	cookie4, _ := encodeStateCookie(secret, "different_nonce", returnPath, expiry)
	if cookie1 == cookie4 {
		t.Error("different nonce should produce different cookie")
	}

	// Decode and verify
	p, err := decodeStateCookie(secret, cookie1)
	if err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if p.Nonce != nonce || p.Return != returnPath || p.Expiry != expiry {
		t.Error("decoded payload does not match")
	}
}

func TestNewStateNonce(t *testing.T) {
	n1, err := newStateNonce()
	if err != nil {
		t.Fatal(err)
	}
	if len(n1) != 64 {
		t.Errorf("expected 64-char hex, got %d", len(n1))
	}

	n2, _ := newStateNonce()
	if n1 == n2 {
		t.Error("nonces should be unique")
	}
}

// Test encode/decode state cookie with dots in return paths
func TestEncodeDecodeStateCookie_DotsInPath(t *testing.T) {
	secret := []byte("test-secret-12345678901234567890123456")
	tests := []string{"/foo.bar", "/a/b.c?x=1", "/foo/bar.baz/qux", "/controllers/core/default/my-controller"}

	for _, returnPath := range tests {
		nonce, _ := newStateNonce()
		expiry := time.Now().Unix() + 300

		cookie, err := encodeStateCookie(secret, nonce, returnPath, expiry)
		if err != nil {
			t.Fatalf("encodeStateCookie(%q) failed: %v", returnPath, err)
		}

		p, err := decodeStateCookie(secret, cookie)
		if err != nil {
			t.Fatalf("decodeStateCookie(%q) failed: %v", returnPath, err)
		}

		if p.Return != returnPath {
			t.Errorf("return path mismatch: got %q, want %q", p.Return, returnPath)
		}
		if p.Nonce != nonce {
			t.Errorf("nonce mismatch")
		}
		if p.Expiry != expiry {
			t.Errorf("expiry mismatch")
		}
	}
}

// --- OIDC login handler tests ---

func TestHandleOIDCLogin_MethodNotAllowed(t *testing.T) {
	s := oidcTestServer(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
	s.HandleOIDCLogin(w, r)

	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected 405, got %d", w.Code)
	}
}

func TestHandleOIDCLogin_SetsStateCookie(t *testing.T) {
	s := oidcTestServer(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/auth/login?return=/controllers", nil)
	s.HandleOIDCLogin(w, r)

	if w.Code != http.StatusFound {
		t.Errorf("expected 302 redirect, got %d", w.Code)
	}

	cookies := w.Result().Cookies()
	var stateCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == stateCookieName {
			stateCookie = c
			break
		}
	}
	if stateCookie == nil {
		t.Fatal("expected oidc_state cookie")
	}
	if !stateCookie.HttpOnly {
		t.Error("state cookie should be HttpOnly")
	}
	if !stateCookie.Secure {
		t.Error("state cookie should be Secure by default")
	}
	if stateCookie.SameSite != http.SameSiteLaxMode {
		t.Error("state cookie should be SameSite=Lax")
	}
	if stateCookie.Path != "/api/v1" {
		t.Errorf("state cookie path should be /api/v1, got %q", stateCookie.Path)
	}
	if stateCookie.MaxAge != stateCookieMaxAge {
		t.Errorf("state cookie maxAge should be %d, got %d", stateCookieMaxAge, stateCookie.MaxAge)
	}

	// Validate cookie payload format: base64url(json).hex(sig)
	parts := strings.SplitN(stateCookie.Value, ".", 2)
	if len(parts) != 2 {
		t.Fatalf("expected 2-part state cookie (base64url.sig), got %d parts", len(parts))
	}
	if len(parts[0]) == 0 {
		t.Error("expected non-empty base64url payload")
	}
	if len(parts[1]) == 0 {
		t.Error("expected non-empty signature")
	}

	// Decode and verify the payload contains the return path.
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("base64 decode failed: %v", err)
	}
	var p statePayloadJSON
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("json decode failed: %v", err)
	}
	if p.Return != "/controllers" {
		t.Errorf("expected return=/controllers, got %q", p.Return)
	}
	if len(p.Nonce) == 0 {
		t.Error("expected non-empty nonce")
	}
	if p.Expiry == 0 {
		t.Error("expected non-zero expiry")
	}
}

func TestHandleOIDCLogin_DefaultReturn(t *testing.T) {
	s := oidcTestServer(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/auth/login", nil)
	s.HandleOIDCLogin(w, r)

	for _, c := range w.Result().Cookies() {
		if c.Name == stateCookieName {
			// Decode and verify the return path
			parts := strings.SplitN(c.Value, ".", 2)
			if len(parts) != 2 {
				t.Fatal("expected 2-part state cookie")
			}
			raw, err := base64.RawURLEncoding.DecodeString(parts[0])
			if err != nil {
				t.Fatalf("base64 decode failed: %v", err)
			}
			var p statePayloadJSON
			if err := json.Unmarshal(raw, &p); err != nil {
				t.Fatalf("json decode failed: %v", err)
			}
			if p.Return != "/" {
				t.Errorf("expected return /, got %q", p.Return)
			}
			return
		}
	}
	t.Fatal("expected oidc_state cookie")
}

func TestHandleOIDCLogin_NormalizesEvilReturn(t *testing.T) {
	s := oidcTestServer(t)
	for _, evil := range []string{"https://evil.com", "//evil.com", "/../etc", "/./path", "/\\evil.com", "/\t/evil.com"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/api/v1/auth/login?return="+url.QueryEscape(evil), nil)
		s.HandleOIDCLogin(w, r)

		for _, c := range w.Result().Cookies() {
			if c.Name == stateCookieName {
				parts := strings.SplitN(c.Value, ".", 2)
				if len(parts) != 2 {
					t.Fatal("expected 2-part state cookie")
				}
				raw, err := base64.RawURLEncoding.DecodeString(parts[0])
				if err != nil {
					t.Fatalf("base64 decode failed: %v", err)
				}
				var p statePayloadJSON
				if err := json.Unmarshal(raw, &p); err != nil {
					t.Fatalf("json decode failed: %v", err)
				}
				if p.Return != "/" {
					t.Errorf("for %q: expected return /, got %q", evil, p.Return)
				}
			}
		}
	}
}

func TestHandleOIDCLogin_ConsumesInteractiveMarker(t *testing.T) {
	s := oidcTestServer(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/auth/login", nil)
	r.AddCookie(&http.Cookie{Name: interactiveCookieName, Value: "1"})
	s.HandleOIDCLogin(w, r)

	for _, c := range w.Result().Cookies() {
		if c.Name == interactiveCookieName && c.MaxAge != -1 {
			t.Error("interactive marker should be deleted")
		}
	}
}

func TestHandleOIDCLogin_OIDCNotConfigured(t *testing.T) {
	s := localTestServer(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/auth/login", nil)
	s.HandleOIDCLogin(w, r)

	if w.Code != http.StatusNotImplemented {
		t.Errorf("expected 501, got %d", w.Code)
	}
}

// --- callback state validation tests ---

func TestHandleOIDCCallback_MissingStateCookie(t *testing.T) {
	s := oidcTestServer(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/callback?code=abc&state=xyz", nil)
	s.HandleOIDCCallback(w, r)

	if w.Code != http.StatusFound {
		t.Errorf("expected 302 redirect to /login, got %d", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "/login" {
		t.Errorf("expected Location /login, got %q", loc)
	}
}

func TestHandleOIDCCallback_ExpiredStateCookie(t *testing.T) {
	s := oidcTestServer(t)
	secret := s.deps.OIDCStateSecret
	nonce := "testnonce12345678901234567890123456"
	returnPath := "/"
	expired := time.Now().Unix() - 10
	payload, err := encodeStateCookie(secret, nonce, returnPath, expired)
	if err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/callback?code=abc&state="+nonce, nil)
	r.AddCookie(&http.Cookie{Name: stateCookieName, Value: payload})
	s.HandleOIDCCallback(w, r)

	if w.Code != http.StatusFound {
		t.Errorf("expected 302 for expired, got %d", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "/login" {
		t.Errorf("expected Location /login, got %q", loc)
	}
}

func TestHandleOIDCCallback_TamperedSignature(t *testing.T) {
	s := oidcTestServer(t)
	nonce := "abcnonce12345678901234567890123456"
	// Use a valid encoded payload but with a bad signature
	raw, _ := json.Marshal(statePayloadJSON{Nonce: nonce, Return: "/", Expiry: time.Now().Unix() + 300})
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	payload := encoded + ".bad_sig"

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/callback?code=abc&state="+nonce, nil)
	r.AddCookie(&http.Cookie{Name: stateCookieName, Value: payload})
	s.HandleOIDCCallback(w, r)

	if w.Code != http.StatusFound {
		t.Errorf("expected 302 for tampered sig, got %d", w.Code)
	}
}

func TestHandleOIDCCallback_NonceMismatch(t *testing.T) {
	s := oidcTestServer(t)
	secret := s.deps.OIDCStateSecret
	nonce, _ := newStateNonce()
	expiry := time.Now().Unix() + 300
	payload, err := encodeStateCookie(secret, nonce, "/", expiry)
	if err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/callback?code=abc&state=different_nonce", nil)
	r.AddCookie(&http.Cookie{Name: stateCookieName, Value: payload})
	s.HandleOIDCCallback(w, r)

	if w.Code != http.StatusFound {
		t.Errorf("expected 302 for nonce mismatch, got %d", w.Code)
	}
}

func TestHandleOIDCCallback_ProviderError(t *testing.T) {
	s := oidcTestServer(t)
	secret := s.deps.OIDCStateSecret
	nonce, _ := newStateNonce()
	expiry := time.Now().Unix() + 300
	payload, err := encodeStateCookie(secret, nonce, "/", expiry)
	if err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/callback?error=access_denied&error_description=User+cancelled&state="+nonce, nil)
	r.AddCookie(&http.Cookie{Name: stateCookieName, Value: payload})
	s.HandleOIDCCallback(w, r)

	if w.Code != http.StatusFound {
		t.Errorf("expected 302 on provider error, got %d", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "/login?error=access_denied" {
		t.Errorf("Location = %q, want /login?error=access_denied", loc)
	}
}

// TestHandleOIDCCallback_ProviderErrorKeepsReturn proves that a provider
// error with a valid state sends the browser to the login page with the
// error code, and with the return target when it is a dashboard path.
func TestHandleOIDCCallback_ProviderErrorKeepsReturn(t *testing.T) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	const cliReturn = "/cli-auth?port=49152&state=AbC_-09xyz&name=varroactl%40box"
	cases := []struct {
		name       string
		stored     string
		code       string
		wantReturn string
	}{
		{"consent request", "/oauth/consent?request=abc", "access_denied", "/oauth/consent?request=abc"},
		{"cli login", cliReturn, "access_denied", cliReturn},
		{"deep link", "/controllers/c1/ns/ctrl?tab=cell", "login_required", "/controllers/c1/ns/ctrl?tab=cell"},
		{"dashboard origin URL", "https://varroa.example.com/headless/c1/ns/ctrl/", "access_denied", "/headless/c1/ns/ctrl"},
		{"root", "/", "access_denied", ""},
		{"login page", "/login?x=1", "access_denied", ""},
		{"cookie domain URL", "https://ci.example.com/job/x/", "access_denied", ""},
		{"foreign URL", "https://evil.com/", "access_denied", ""},
		{"code with a separator", "/oauth/consent?request=abc", "a b&return=//evil.com", "/oauth/consent?request=abc"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServer(&Dependencies{
				OIDCStateSecret: secret,
				Logger:          testLoggerOIDC(t),
				Auth:            &mockOIDCProvider{},
				SecureCookies:   true,
				DashboardURL:    "https://varroa.example.com",
				IdentityConfig:  IdentityConfig{CookieDomain: ".example.com"},
			})
			nonce, _ := newStateNonce()
			payload, err := encodeStateCookie(secret, nonce, tc.stored, time.Now().Unix()+300)
			if err != nil {
				t.Fatal(err)
			}
			q := url.Values{"error": {tc.code}, "error_description": {"Call 555-0100"}, "state": {nonce}}
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/api/v1/callback?"+q.Encode(), nil)
			r.AddCookie(&http.Cookie{Name: stateCookieName, Value: payload})
			s.HandleOIDCCallback(w, r)

			if w.Code != http.StatusFound {
				t.Fatalf("status = %d, want 302", w.Code)
			}
			raw := w.Header().Get("Location")
			loc, err := url.Parse(raw)
			if err != nil {
				t.Fatalf("parse Location %q: %v", raw, err)
			}
			if loc.Path != "/login" || loc.Host != "" || loc.Scheme != "" {
				t.Errorf("Location = %q, want the login page", raw)
			}
			got := loc.Query()
			if got.Get("error") != tc.code || len(got["error"]) != 1 {
				t.Errorf("error = %q, want %q", got["error"], tc.code)
			}
			if len(got["return"]) > 1 || got.Get("return") != tc.wantReturn {
				t.Errorf("return = %q, want %q", got["return"], tc.wantReturn)
			}
			if strings.Contains(raw, "555") {
				t.Errorf("Location %q holds the provider description", raw)
			}
		})
	}
}

func TestHandleOIDCCallback_MissingCode(t *testing.T) {
	s := oidcTestServer(t)
	secret := s.deps.OIDCStateSecret
	nonce, _ := newStateNonce()
	expiry := time.Now().Unix() + 300
	payload, err := encodeStateCookie(secret, nonce, "/", expiry)
	if err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/callback?state="+nonce, nil)
	r.AddCookie(&http.Cookie{Name: stateCookieName, Value: payload})
	s.HandleOIDCCallback(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for missing code, got %d", w.Code)
	}
}

// Test callback progress HTML does not contain the ID token anywhere.
func TestHandleOIDCCallback_HTMLNoTokenDisclosure(t *testing.T) {
	s := oidcTestServer(t)
	secret := s.deps.OIDCStateSecret
	nonce, _ := newStateNonce()
	expiry := time.Now().Unix() + 300
	payload, err := encodeStateCookie(secret, nonce, "/", expiry)
	if err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/callback?code=valid_code&state="+nonce, nil)
	r.AddCookie(&http.Cookie{Name: stateCookieName, Value: payload})

	// The mock OIDC provider's Exchange returns a token with extra "id_token":"mock-id-token-abc123"
	s.HandleOIDCCallback(w, r)

	body := w.Body.String()
	// The ID token MUST NOT appear in the HTML body, JS, or any hidden field.
	if strings.Contains(body, "mock-id-token-abc123") {
		t.Error("ID token leaked into callback HTML body")
	}
	if strings.Contains(body, "varroa_id_token") {
		t.Error("'varroa_id_token' localStorage key leaked into callback HTML")
	}
	if strings.Contains(body, "localStorage.setItem") {
		t.Error("localStorage.setItem should not be in callback HTML")
	}
	if strings.Contains(body, "varroa_user") {
		t.Error("'varroa_user' localStorage key leaked into callback HTML")
	}
	// The cookie is set via Set-Cookie header, not in the HTML.
	// Verify the response contains only the progress page and redirect.
	if !strings.Contains(body, "Signing you in") {
		t.Error("callback HTML should contain progress copy")
	}
	// The redirect must be present.
	if !strings.Contains(body, "window.location.replace") && !strings.Contains(body, "meta http-equiv") {
		t.Error("callback HTML should contain a redirect mechanism")
	}
}

// recordingActivitySink captures published events for assertions.
type recordingActivitySink struct{ events []activity.Event }

func (r *recordingActivitySink) Publish(e activity.Event) { r.events = append(r.events, e) }

// TestHandleOIDCCallback_PublishesLogin proves a successful callback
// publishes a "login" event through notifyActivity/ActivityPublisher,
// closing the defect where the site called a ring's Notify directly and
// a login never reached the bus.
func TestHandleOIDCCallback_PublishesLogin(t *testing.T) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	sink := &recordingActivitySink{}
	deps := &Dependencies{
		OIDCStateSecret:   secret,
		Logger:            testLoggerOIDC(t),
		Auth:              &mockOIDCProvider{},
		ActivityPublisher: sink,
		SecureCookies:     true,
	}
	s := NewServer(deps)

	nonce, _ := newStateNonce()
	expiry := time.Now().Unix() + 300
	payload, err := encodeStateCookie(secret, nonce, "/", expiry)
	if err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/callback?code=valid_code&state="+nonce, nil)
	r.AddCookie(&http.Cookie{Name: stateCookieName, Value: payload})
	s.HandleOIDCCallback(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if len(sink.events) != 1 {
		t.Fatalf("expected 1 published event, got %d: %+v", len(sink.events), sink.events)
	}
	if sink.events[0].Type != "login" {
		t.Errorf("Type = %q, want login", sink.events[0].Type)
	}
	if sink.events[0].Source != "user" {
		t.Errorf("Source = %q, want user", sink.events[0].Source)
	}
}

// --- Secure cookie flag tests ---

func TestSecureCookies_DefaultTrue(t *testing.T) {
	s := oidcTestServer(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/auth/login?return=/", nil)
	s.HandleOIDCLogin(w, r)

	cookies := w.Result().Cookies()
	for _, c := range cookies {
		if c.Name == stateCookieName {
			if !c.Secure {
				t.Error("state cookie should be Secure=true when SecureCookies=true")
			}
			return
		}
	}
	t.Fatal("expected state cookie")
}

func TestSecureCookies_FalseForHTTP(t *testing.T) {
	deps := &Dependencies{
		OIDCStateSecret: []byte("test-secret-12345678901234567890123456"),
		Logger:          testLoggerOIDC(t),
		Auth:            &mockOIDCProvider{},
		SecureCookies:   false,
	}
	s := NewServer(deps)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/auth/login?return=/", nil)
	s.HandleOIDCLogin(w, r)

	cookies := w.Result().Cookies()
	for _, c := range cookies {
		if c.Name == stateCookieName {
			if c.Secure {
				t.Error("state cookie should NOT be Secure when SecureCookies=false (HTTP local dev)")
			}
			return
		}
	}
	t.Fatal("expected state cookie")
}

func TestSecureCookies_LogoutMarkerRespectsSetting(t *testing.T) {
	// When SecureCookies=false, the interactive_login marker should also not have Secure flag.
	deps := &Dependencies{
		Logger:        testLoggerOIDC(t),
		Auth:          &mockOIDCProvider{},
		SecureCookies: false,
	}
	s := NewServer(deps)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/logout", nil)
	s.HandleLogout(w, r)

	cookies := w.Result().Cookies()
	for _, c := range cookies {
		if c.Name == interactiveCookieName {
			if c.Secure {
				t.Error("interactive marker should NOT be Secure when SecureCookies=false")
			}
			return
		}
	}
	// It's possible the cookie wasn't returned if the provider check failed; check varroa_token instead.
	for _, c := range cookies {
		if c.Name == "varroa_token" && c.Secure {
			t.Error("varroa_token delete cookie should NOT be Secure when SecureCookies=false")
		}
	}
}

// --- HandleLogout tests ---

func TestHandleLogout_MethodNotAllowed(t *testing.T) {
	s := oidcTestServer(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/logout", nil)
	s.HandleLogout(w, r)

	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected 405, got %d", w.Code)
	}
}

func TestHandleLogout_ReturnsJSONNoLocation(t *testing.T) {
	s := oidcTestServer(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/logout", nil)
	s.HandleLogout(w, r)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", w.Code)
	}
	ct := w.Header().Get("Content-Type")
	if !strings.Contains(ct, "application/json") {
		t.Errorf("expected JSON, got %q", ct)
	}
	if loc := w.Header().Get("Location"); loc != "" {
		t.Errorf("expected no Location header, got %q", loc)
	}

	var resp map[string]string
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if resp["redirect"] == "" {
		t.Error("expected redirect field in JSON response")
	}
}

func TestHandleLogout_ClearsCookie(t *testing.T) {
	s := oidcTestServer(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/logout", nil)
	r.AddCookie(&http.Cookie{Name: "varroa_token", Value: "test-token"})
	s.HandleLogout(w, r)

	for _, c := range w.Result().Cookies() {
		if c.Name == "varroa_token" {
			if c.MaxAge != -1 {
				t.Error("varroa_token should be cleared (MaxAge=-1)")
			}
			if c.Value != "" {
				t.Error("varroa_token should be empty")
			}
			return
		}
	}
	t.Error("expected varroa_token delete cookie")
}

func TestHandleLogout_SetsInteractiveMarker(t *testing.T) {
	s := oidcTestServer(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/logout", nil)
	s.HandleLogout(w, r)

	found := false
	for _, c := range w.Result().Cookies() {
		if c.Name == interactiveCookieName {
			if c.Value != "1" {
				t.Errorf("interactive marker value should be 1, got %q", c.Value)
			}
			if c.Path != "/api/v1/auth" {
				t.Errorf("interactive marker path should be /api/v1/auth, got %q", c.Path)
			}
			if c.MaxAge != stateCookieMaxAge {
				t.Errorf("interactive marker maxAge should be %d, got %d", stateCookieMaxAge, c.MaxAge)
			}
			if !c.HttpOnly {
				t.Error("interactive marker should be HttpOnly")
			}
			found = true
		}
	}
	if !found {
		t.Error("expected interactive_login marker cookie")
	}
}

func TestHandleLogout_LocalModeNoMarker(t *testing.T) {
	s := localTestServer(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/logout", nil)
	s.HandleLogout(w, r)

	for _, c := range w.Result().Cookies() {
		if c.Name == interactiveCookieName {
			t.Error("local mode should not set interactive_login marker")
		}
	}

	var resp map[string]string
	json.NewDecoder(w.Body).Decode(&resp)
	if resp["redirect"] != "/" {
		t.Errorf("local mode should redirect to /, got %q", resp["redirect"])
	}
}

func TestHandleLogout_OIDCFallbackToLogin(t *testing.T) {
	s := oidcTestServer(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/logout", nil)
	s.HandleLogout(w, r)

	var resp map[string]string
	json.NewDecoder(w.Body).Decode(&resp)
	if resp["redirect"] != "/login" {
		t.Errorf("expected redirect to /login, got %q", resp["redirect"])
	}
}

func TestHandleLogout_ReadsIDTokenBeforeClear(t *testing.T) {
	s := oidcTestServer(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/logout", nil)
	r.AddCookie(&http.Cookie{Name: "varroa_token", Value: "my-id-token"})
	s.HandleLogout(w, r)

	// Token should be cleared.
	for _, c := range w.Result().Cookies() {
		if c.Name == "varroa_token" && c.Value != "" {
			t.Error("token should be cleared")
		}
	}

	// Interactive marker should still be set.
	found := false
	for _, c := range w.Result().Cookies() {
		if c.Name == interactiveCookieName {
			found = true
		}
	}
	if !found {
		t.Error("interactive marker should be set even without end_session_endpoint")
	}
}

// --- Test helpers ---

// oidcTestServer creates a Server with OIDC auth config for testing.
func oidcTestServer(t *testing.T) *Server {
	t.Helper()
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	deps := &Dependencies{
		OIDCStateSecret: secret,
		Logger:          testLoggerOIDC(t),
		Auth:            &mockOIDCProvider{},
		SecureCookies:   true,
	}
	return NewServer(deps)
}

// localTestServer creates a Server with Local auth config for testing.
func localTestServer(t *testing.T) *Server {
	t.Helper()
	deps := &Dependencies{
		Logger: testLoggerOIDC(t),
		Auth:   &mockLocalProvider{},
	}
	return NewServer(deps)
}

type mockOIDCProvider struct{}

func (m *mockOIDCProvider) Mode() auth.AuthMode { return auth.AuthModeOIDC }
func (m *mockOIDCProvider) Verify(_ context.Context, _ string) (*auth.Claims, error) {
	return &auth.Claims{Email: "test@example.com", Subject: "test-sub"}, nil
}
func (m *mockOIDCProvider) CookieDomain() string              { return "" }
func (m *mockOIDCProvider) Discovery() ([]byte, []byte, bool) { return nil, nil, false }
func (m *mockOIDCProvider) AuthCodeURL(state string) string {
	return "https://provider.test/auth?state=" + state
}
func (m *mockOIDCProvider) AuthCodeURLOpts(state string, _ ...oauth2.AuthCodeOption) string {
	return "https://provider.test/auth?state=" + state
}
func (m *mockOIDCProvider) Exchange(_ context.Context, code string) (*oauth2.Token, error) {
	return (&oauth2.Token{AccessToken: "mock-access", TokenType: "Bearer"}).WithExtra(map[string]any{
		"id_token": "mock-id-token-abc123",
	}), nil
}
func (m *mockOIDCProvider) VerifyToken(_ context.Context, rawToken string) (*auth.Claims, error) {
	return &auth.Claims{Email: "test@example.com", Subject: "test-sub"}, nil
}
func (m *mockOIDCProvider) EndSessionEndpoint() string { return "" }

type mockLocalProvider struct{}

func (m *mockLocalProvider) Mode() auth.AuthMode { return auth.AuthModeLocal }
func (m *mockLocalProvider) Verify(_ context.Context, _ string) (*auth.Claims, error) {
	return &auth.Claims{Email: "local@example.com", Subject: "local-sub"}, nil
}
func (m *mockLocalProvider) CookieDomain() string { return "" }
func (m *mockLocalProvider) Discovery() ([]byte, []byte, bool) {
	cfg, _ := json.Marshal(map[string]string{"issuer": "http://test.local"})
	return cfg, nil, true
}

func testLoggerOIDC(t *testing.T) *slog.Logger {
	t.Helper()
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// --- zero-groups check tests ---

func TestHasGroups(t *testing.T) {
	tests := []struct {
		name   string
		claims *auth.Claims
		want   bool
	}{
		{"resolved groups present", &auth.Claims{Groups: []string{"a"}}, true},
		{"no resolved groups", &auth.Claims{}, false},
		{"nil groups", &auth.Claims{Groups: nil}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasGroups(tt.claims); got != tt.want {
				t.Errorf("hasGroups() = %v, want %v", got, tt.want)
			}
		})
	}
}

// mockOIDCClaimsProvider returns an ID token whose configured custom user
// claims are set in Extra.
type mockOIDCClaimsProvider struct {
	mockOIDCProvider
}

func (m *mockOIDCClaimsProvider) VerifyToken(_ context.Context, _ string) (*auth.Claims, error) {
	return &auth.Claims{
		Email:   "test@example.com",
		Subject: "test-sub",
		Extra:   map[string]string{"employee_id": "E123"},
	}, nil
}

func TestHandleOIDCCallback_RecordsExtraUserClaims(t *testing.T) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	store := crdstore.NewFake()
	deps := &Dependencies{
		OIDCStateSecret:   secret,
		Logger:            testLoggerOIDC(t),
		Auth:              &mockOIDCClaimsProvider{},
		Store:             store,
		OperatorNamespace: "varroa-system",
		SecureCookies:     true,
	}
	s := NewServer(deps)

	nonce, _ := newStateNonce()
	payload, err := encodeStateCookie(secret, nonce, "/", time.Now().Unix()+300)
	if err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/callback?code=valid_code&state="+nonce, nil)
	r.AddCookie(&http.Cookie{Name: stateCookieName, Value: payload})
	s.HandleOIDCCallback(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	users, err := crdstore.List[v1alpha1.User](context.Background(), store, "varroa-system", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 1 {
		t.Fatalf("expected 1 user, got %d", len(users))
	}
	if got := users[0].Annotations[v1alpha1.AnnotationOIDCUserClaims]; got != `{"employee_id":"E123"}` {
		t.Errorf("user claims annotation = %q, want employee_id E123", got)
	}
}

// --- returnTarget tests ---

func TestReturnTarget(t *testing.T) {
	const dash = "https://varroa.example.com"
	const cd = ".example.com"
	tests := []struct {
		name   string
		raw    string
		dash   string
		cookie string
		want   string
	}{
		{"empty", "", dash, cd, "/"},
		{"relative", "/controllers", dash, cd, "/controllers"},
		{"relative backslash", `/\evil.com`, dash, cd, "/"},
		{"cli-auth path and query", "/cli-auth?port=49152&state=AbC_-09xyz&name=varroactl%40box", dash, cd, "/cli-auth?port=49152&state=AbC_-09xyz&name=varroactl%40box"},
		{"dashboard origin path", "https://varroa.example.com/jenkins/ns/ci/job/x/", dash, cd, "/jenkins/ns/ci/job/x"},
		{"dashboard origin query", "https://varroa.example.com/jenkins/ns/ci/job/x/?a=b", dash, cd, "/jenkins/ns/ci/job/x?a=b"},
		{"dashboard origin nested URL query", "https://varroa.example.com/x?next=https://evil.com", dash, cd, "/x?next=https://evil.com"},
		{"dashboard origin dot segment in query", "https://varroa.example.com/a?b=/./c", dash, cd, "/a?b=/./c"},
		{"cookie host query with URL", "https://ci.example.com/job/x?from=https://a/b", dash, cd, "https://ci.example.com/job/x?from=https://a/b"},
		{"trailing dot cookie host", "https://ci.example.com./job/x", dash, cd, "/"},
		{"explicit default port on cookie host", "https://ci.example.com:443/job/x/", dash, cd, "https://ci.example.com:443/job/x/"},
		{"explicit default port on dashboard", "https://varroa.example.com:443/x", dash, cd, "/x"},
		{"encoded dot in cookie host path", "https://ci.example.com/%2e%2e/x", dash, cd, "/"},
		{"encoded dot in dashboard path", "https://varroa.example.com/%2E%2E/x", dash, cd, "/"},
		{"encoded slash in cookie host path", "https://ci.example.com/a%2Fb", dash, cd, "/"},
		{"cookie domain host", "https://ci.example.com/job/x/", dash, cd, "https://ci.example.com/job/x/"},
		{"cookie domain subdomain", "https://app.worker.example.com/job/x/?a=b", dash, cd, "https://app.worker.example.com/job/x/?a=b"},
		{"cookie domain itself", "https://example.com/", dash, cd, "https://example.com/"},
		{"fragment dropped", "https://ci.example.com/job/x/#frag", dash, cd, "https://ci.example.com/job/x/"},
		{"http scheme refused", "http://ci.example.com/job/x/", dash, cd, "/"},
		{"foreign host", "https://evil.com/", dash, cd, "/"},
		{"suffix host", "https://example.com.evil.com/", dash, cd, "/"},
		{"prefix letters host", "https://xexample.com/", dash, cd, "/"},
		{"userinfo", "https://user@ci.example.com/", dash, cd, "/"},
		{"backslash after host", "https://ci.example.com/\\x", dash, cd, "/"},
		{"javascript scheme", "javascript://ci.example.com/%0aalert(1)", dash, cd, "/"},
		{"no cookie domain on cookie host", "https://ci.example.com/", dash, "", "/"},
		{"no cookie domain on dashboard", "https://varroa.example.com/x", dash, "", "/x"},
		{"no dashboard URL", "https://ci.example.com/", "", cd, "/"},
		{"dashboard port differs", "https://varroa.example.com:8443/x", dash, cd, "/"},
		{"cookie host port differs", "https://ci.example.com:8443/x", dash, cd, "/"},
		{"mixed case cookie host", "HTTPS://CI.Example.Dev/job/x", "https://dashboard.example.dev", ".example.dev", "https://CI.Example.Dev/job/x"},
		{"mixed case dashboard host", "https://VARROA.example.com/x", dash, cd, "/x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := returnTarget(tt.raw, tt.dash, tt.cookie)
			if got != tt.want {
				t.Fatalf("returnTarget(%q) = %q, want %q", tt.raw, got, tt.want)
			}
			if again := returnTarget(got, tt.dash, tt.cookie); again != got {
				t.Fatalf("returnTarget is not idempotent: %q then %q", got, again)
			}
		})
	}
}

// TestReturnTargetHostileValues proves that each hostile value answers "/".
// The dashboard is dashboard.example.dev and the cookie domain is example.dev.
func TestReturnTargetHostileValues(t *testing.T) {
	const dash = "https://dashboard.example.dev"
	const cd = ".example.dev"
	hostile := []string{
		`/\evil.example`,
		`https://dashboard.example.dev/\evil.example`,
		`https://ci.example.dev\@evil.example/`,
		"/\t/evil.example",
		"https://ci.example.dev/\tx",
		"/%09/evil.example",
		"/%5Cevil.example",
		"//evil.example",
		"//ci.example.dev/x",
		"https://evil.example",
		"https://dashboard.example.evil.example",
		"https://evilexample.dev",
		"https://evilexample.dev/job/x",
		"https://ci.example.dev@evil.example/",
		"https://user:pw@ci.example.dev/",
		"https://ci.example.dev:8443/x",
		"https://dashboard.example.dev:8443/x",
		"HTTPS://EVILEXAMPLE.DEV/",
		"https://DASHBOARD.Example.Evil.Example/",
		"/%2e%2e//x",
		"/%2F/evil.example",
		"/x?a=\\b",
		"https://ci.example.dev./x",
	}
	for _, raw := range hostile {
		t.Run(raw, func(t *testing.T) {
			got := returnTarget(raw, dash, cd)
			if got != "/" {
				t.Fatalf("returnTarget(%q) = %q, want /", raw, got)
			}
			if again := returnTarget(got, dash, cd); again != got {
				t.Fatalf("returnTarget is not idempotent: %q then %q", got, again)
			}
		})
	}
}

func TestHandleOIDCLogin_AbsoluteReturnUnderCookieDomain(t *testing.T) {
	s := oidcTestServer(t)
	s.deps.DashboardURL = "https://varroa.example.com"
	s.deps.IdentityConfig.CookieDomain = ".example.com"
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/auth/login?return="+url.QueryEscape("https://ci.example.com/job/x/"), nil)
	s.HandleOIDCLogin(w, r)

	for _, c := range w.Result().Cookies() {
		if c.Name != stateCookieName {
			continue
		}
		raw, err := base64.RawURLEncoding.DecodeString(strings.SplitN(c.Value, ".", 2)[0])
		if err != nil {
			t.Fatalf("base64 decode failed: %v", err)
		}
		var p statePayloadJSON
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatalf("json decode failed: %v", err)
		}
		if p.Return != "https://ci.example.com/job/x/" {
			t.Errorf("return = %q, want the cookie domain URL", p.Return)
		}
		return
	}
	t.Fatal("expected oidc_state cookie")
}

func TestHandleOIDCCallback_AbsoluteReturn(t *testing.T) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		ret      string
		wantBody string
		noBody   string
	}{
		{"cookie domain URL", "https://ci.example.com/job/x/", "ci.example.com", ""},
		{"foreign URL", "https://evil.com/", "", "evil.com"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServer(&Dependencies{
				OIDCStateSecret: secret,
				Logger:          testLoggerOIDC(t),
				Auth:            &mockOIDCProvider{},
				SecureCookies:   true,
				DashboardURL:    "https://varroa.example.com",
				IdentityConfig:  IdentityConfig{CookieDomain: ".example.com"},
			})
			nonce, _ := newStateNonce()
			payload, err := encodeStateCookie(secret, nonce, tc.ret, time.Now().Unix()+300)
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/api/v1/callback?code=valid_code&state="+nonce, nil)
			r.AddCookie(&http.Cookie{Name: stateCookieName, Value: payload})
			s.HandleOIDCCallback(w, r)

			if w.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d", w.Code)
			}
			body := w.Body.String()
			if tc.wantBody != "" && !strings.Contains(body, tc.wantBody) {
				t.Errorf("body does not name %q", tc.wantBody)
			}
			if tc.noBody != "" && strings.Contains(body, tc.noBody) {
				t.Errorf("body names %q, want the dashboard", tc.noBody)
			}
			if w.Header().Get("X-Frame-Options") != "DENY" || w.Header().Get("Content-Security-Policy") != "frame-ancestors 'none'" {
				t.Errorf("callback page lacks the framing headers: %v", w.Header())
			}
		})
	}
}

// TestHandleOIDCSignIn_CLIAuthReturnRoundTrip proves that an OIDC sign-in
// keeps the path and the query of the varroactl login page.
func TestHandleOIDCSignIn_CLIAuthReturnRoundTrip(t *testing.T) {
	const cliReturn = "/cli-auth?port=49152&state=AbC_-09xyz&name=varroactl%40box"
	s := oidcTestServer(t)

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/auth/login?return="+url.QueryEscape(cliReturn), nil)
	s.HandleOIDCLogin(w, r)
	if w.Code != http.StatusFound {
		t.Fatalf("login status = %d, want 302", w.Code)
	}
	loc, err := url.Parse(w.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	nonce := loc.Query().Get("state")
	var stateCookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == stateCookieName {
			stateCookie = c
		}
	}
	if stateCookie == nil {
		t.Fatal("expected oidc_state cookie")
	}
	p, err := decodeStateCookie(s.deps.OIDCStateSecret, stateCookie.Value)
	if err != nil {
		t.Fatalf("decode state cookie: %v", err)
	}
	if p.Return != cliReturn {
		t.Fatalf("state return = %q, want %q", p.Return, cliReturn)
	}

	w2 := httptest.NewRecorder()
	r2 := httptest.NewRequest(http.MethodGet, "/api/v1/callback?code=valid_code&state="+url.QueryEscape(nonce), nil)
	r2.AddCookie(&http.Cookie{Name: stateCookieName, Value: stateCookie.Value})
	s.HandleOIDCCallback(w2, r2)
	if w2.Code != http.StatusOK {
		t.Fatalf("callback status = %d, want 200", w2.Code)
	}
	body := w2.Body.String()
	// The JS string context escapes "&" as \u0026. The meta content is a URL attribute.
	for _, want := range []string{
		`window.location.replace('\/cli-auth?port=49152\u0026state=AbC_-09xyz\u0026name=varroactl%40box')`,
		`content="0;url=/cli-auth?port=49152&amp;state=AbC_-09xyz&amp;name=varroactl%40box"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("callback page does not hold %s", want)
		}
	}
}

// namedOIDC answers the callback with a named user in two groups and an email.
type namedOIDC struct{ mockOIDCProvider }

func (namedOIDC) VerifyToken(_ context.Context, _ string) (*auth.Claims, error) {
	return &auth.Claims{
		Email:             "alice@mail.example",
		Subject:           "alice-sub-value",
		PreferredUsername: "alice",
		Groups:            []string{"devs", "ops"},
	}, nil
}

// runOIDCCallbackLogged drives the callback and returns the status and the
// debug log it wrote.
func runOIDCCallbackLogged(t *testing.T, provider auth.Provider) (int, string) {
	t.Helper()
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	s := NewServer(&Dependencies{
		OIDCStateSecret:   secret,
		Logger:            slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Auth:              provider,
		ActivityPublisher: &recordingActivitySink{},
		SecureCookies:     true,
	})

	nonce, _ := newStateNonce()
	payload, err := encodeStateCookie(secret, nonce, "/", time.Now().Unix()+300)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/callback?code=valid_code&state="+nonce, nil)
	r.AddCookie(&http.Cookie{Name: stateCookieName, Value: payload})
	s.HandleOIDCCallback(w, r)
	return w.Code, buf.String()
}

func TestHandleOIDCCallback_LogNamesUserNotEmail(t *testing.T) {
	code, logged := runOIDCCallbackLogged(t, &namedOIDC{})
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	for _, want := range []string{"user authenticated", "user=alice", "groupCount=2"} {
		if !strings.Contains(logged, want) {
			t.Errorf("log %q lacks %q", logged, want)
		}
	}
	for _, banned := range []string{"alice@mail.example", "alice-sub-value", "devs", "mock-id-token-abc123"} {
		if strings.Contains(logged, banned) {
			t.Errorf("log %q holds %q", logged, banned)
		}
	}
}

// emailLoginOIDC answers the callback with an email-style preferred username.
type emailLoginOIDC struct{ mockOIDCProvider }

func (emailLoginOIDC) VerifyToken(_ context.Context, _ string) (*auth.Claims, error) {
	return &auth.Claims{Subject: "dana-sub", PreferredUsername: "dana@mail.example", Groups: []string{"devs"}}, nil
}

func TestHandleOIDCCallback_LogOmitsEmailLoginName(t *testing.T) {
	code, logged := runOIDCCallbackLogged(t, &emailLoginOIDC{})
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	if !strings.Contains(logged, "user=oidc-") {
		t.Errorf("log %q lacks the directory name", logged)
	}
	if strings.Contains(logged, "dana@mail.example") {
		t.Errorf("log %q holds the email-style login", logged)
	}
}

func TestHandleOIDCCallback_ZeroGroupsLogOmitsEmail(t *testing.T) {
	code, logged := runOIDCCallbackLogged(t, &mockOIDCProvider{})
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	for _, want := range []string{"user has zero groups in ID token", "user=oidc-"} {
		if !strings.Contains(logged, want) {
			t.Errorf("log %q lacks %q", logged, want)
		}
	}
	for _, banned := range []string{"test@example.com", "test-sub"} {
		if strings.Contains(logged, banned) {
			t.Errorf("log %q holds %q", logged, banned)
		}
	}
}
