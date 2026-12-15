package auth

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// oauthPathRow is one request below /api/v1/oauth/. With OAuth on, next
// says whether the handler runs, code and body give the refusal, and subject
// names the claims the handler sees ("" for none). With OAuth off each row
// passes with no claims.
type oauthPathRow struct {
	name    string
	method  string
	path    string
	header  string
	cookie  string
	next    bool
	code    int
	body    string
	subject string
}

// mcpRouteOAuthPaths checks the D3 paths below /api/v1/oauth/ (R9, R15).
func mcpRouteOAuthPaths(t *testing.T) {
	rows := []oauthPathRow{
		{name: "authorize GET with a session jwt", method: http.MethodGet, path: "/api/v1/oauth/authorize", header: "Bearer valid-jwt", next: true, subject: "jwt-user"},
		{name: "authorize GET with a session cookie", method: http.MethodGet, path: "/api/v1/oauth/authorize", cookie: "valid-jwt", next: true, subject: "jwt-user"},
		{name: "callback GET with a session jwt", method: http.MethodGet, path: "/api/v1/oauth/authorize/abc", header: "Bearer valid-jwt", next: true, subject: "jwt-user"},
		{name: "authorize GET with a vma bearer", method: http.MethodGet, path: "/api/v1/oauth/authorize", header: "Bearer vma_ok", next: true},
		{name: "callback GET with a vma bearer", method: http.MethodGet, path: "/api/v1/oauth/authorize/abc", header: "Bearer vma_ok", next: true},
		{name: "callback GET with a vk bearer", method: http.MethodGet, path: "/api/v1/oauth/authorize/abc", header: "Bearer vk_prefix.secret", next: true},
		{name: "authorize POST with no token", method: http.MethodPost, path: "/api/v1/oauth/authorize", next: true},
		{name: "callback POST with no token", method: http.MethodPost, path: "/api/v1/oauth/authorize/abc", next: true},
		{name: "callback with two segments", method: http.MethodGet, path: "/api/v1/oauth/authorize/a/b", code: http.StatusUnauthorized, body: `{"error":"not authenticated"}`},
		{name: "token POST with a vma bearer", method: http.MethodPost, path: "/api/v1/oauth/token", header: "Bearer vma_ok", next: true},
		{name: "register POST with a vma bearer", method: http.MethodPost, path: "/api/v1/oauth/register", header: "Bearer vma_ok", next: true},
		{name: "revoke POST with a vma bearer", method: http.MethodPost, path: "/api/v1/oauth/revoke", header: "Bearer vma_ok", next: true},
		{name: "requests with no token", method: http.MethodGet, path: "/api/v1/oauth/requests/x", code: http.StatusUnauthorized, body: `{"error":"not authenticated"}`},
		{name: "requests with a vma bearer", method: http.MethodGet, path: "/api/v1/oauth/requests/x", header: "Bearer vma_ok", code: http.StatusUnauthorized, body: `{"error":"invalid token"}`},
		{name: "clients with no token", method: http.MethodGet, path: "/api/v1/oauth/clients", code: http.StatusUnauthorized, body: `{"error":"not authenticated"}`},
		{name: "clients with a vma bearer", method: http.MethodGet, path: "/api/v1/oauth/clients", header: "Bearer vma_ok", code: http.StatusUnauthorized, body: `{"error":"invalid token"}`},
	}
	for _, row := range rows {
		t.Run(row.name+" on", func(t *testing.T) {
			cfg := MiddlewareConfig{Provider: &mockProvider{}, KeyVerifier: &mockKeyVerifier{}, OAuthVerifier: fakeOAuthVerifier{}, OAuthEnabled: true}
			checkOAuthPath(t, cfg, row, row.next, row.code, row.body, row.subject)
		})
		t.Run(row.name+" off", func(t *testing.T) {
			cfg := MiddlewareConfig{Provider: &mockProvider{}, KeyVerifier: &mockKeyVerifier{}, OAuthVerifier: fakeOAuthVerifier{}}
			checkOAuthPath(t, cfg, row, true, 0, "", "")
		})
	}
}

// checkOAuthPath sends row through the middleware and compares the answer.
// The failure text names the method and the path, never the token.
func checkOAuthPath(t *testing.T, cfg MiddlewareConfig, row oauthPathRow, wantNext bool, wantCode int, wantBody, wantSubject string) {
	t.Helper()
	var gotSubject string
	nextCalled := false
	next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		nextCalled = true
		if c := ClaimsFromContext(r.Context()); c != nil {
			gotSubject = c.Subject
		}
	})
	req := httptest.NewRequest(row.method, row.path, nil)
	if row.header != "" {
		req.Header.Set("Authorization", row.header)
	}
	if row.cookie != "" {
		req.AddCookie(&http.Cookie{Name: "varroa_token", Value: row.cookie})
	}
	rec := httptest.NewRecorder()
	AuthMiddlewareWith(cfg, next, slog.Default()).ServeHTTP(rec, req)
	if nextCalled != wantNext {
		t.Fatalf("%s %s: next called %v, want %v (code %d)", row.method, row.path, nextCalled, wantNext, rec.Code)
	}
	if !wantNext {
		if rec.Code != wantCode {
			t.Fatalf("%s %s: code %d, want %d", row.method, row.path, rec.Code, wantCode)
		}
		if body := strings.TrimSpace(rec.Body.String()); body != wantBody {
			t.Fatalf("%s %s: body %s, want %s", row.method, row.path, body, wantBody)
		}
		return
	}
	if gotSubject != wantSubject {
		t.Fatalf("%s %s: claims subject %q, want %q", row.method, row.path, gotSubject, wantSubject)
	}
}
