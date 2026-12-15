package oauthserver

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// metadataServer builds a server with no store. The metadata documents read
// no store.
func metadataServer(t *testing.T) *Server {
	t.Helper()
	s, err := NewServer(Config{AccessTTL: time.Hour, RefreshIdleTTL: 720 * time.Hour, RefreshMaxTTL: 2160 * time.Hour},
		"https://app.example.com", nil, nil, "ns", auth.AuthModeOIDC, slog.Default())
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return s
}

func TestMetadata(t *testing.T) {
	s := metadataServer(t)
	mux := http.NewServeMux()
	s.RegisterMetadata(mux)

	const resourceDoc = `{"resource":"https://app.example.com/api/v1/mcp","authorization_servers":["https://app.example.com"],"scopes_supported":["mcp:read","mcp:write"],"bearer_methods_supported":["header"],"resource_name":"Varroa"}`
	const serverDoc = `{"issuer":"https://app.example.com","authorization_endpoint":"https://app.example.com/api/v1/oauth/authorize","token_endpoint":"https://app.example.com/api/v1/oauth/token","revocation_endpoint":"https://app.example.com/api/v1/oauth/revoke","response_types_supported":["code"],"response_modes_supported":["query"],"grant_types_supported":["authorization_code","refresh_token"],"token_endpoint_auth_methods_supported":["none"],"revocation_endpoint_auth_methods_supported":["none"],"code_challenge_methods_supported":["S256"],"scopes_supported":["mcp:read","mcp:write","offline_access"],"authorization_response_iss_parameter_supported":true}`
	docs := map[string]string{
		"/.well-known/oauth-protected-resource/api/v1/mcp": resourceDoc,
		"/.well-known/oauth-protected-resource":            resourceDoc,
		"/.well-known/oauth-authorization-server":          serverDoc,
	}
	for path, want := range docs {
		t.Run("GET "+path, func(t *testing.T) {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			if w.Code != http.StatusOK || w.Body.String() != want {
				t.Fatalf("GET %s = %d %s, want 200 %s", path, w.Code, w.Body.String(), want)
			}
			for k, v := range map[string]string{
				"Access-Control-Allow-Origin": "*",
				"Content-Type":                "application/json",
				"Cache-Control":               "no-store",
			} {
				if got := w.Header().Get(k); got != v {
					t.Errorf("%s = %q, want %q", k, got, v)
				}
			}
		})
		t.Run("HEAD "+path, func(t *testing.T) {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(http.MethodHead, path, nil))
			if w.Code != http.StatusOK || w.Body.Len() != 0 {
				t.Fatalf("HEAD %s = %d with %d bytes", path, w.Code, w.Body.Len())
			}
		})
		t.Run("OPTIONS "+path, func(t *testing.T) {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(http.MethodOptions, path, nil))
			if w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != "*" {
				t.Fatalf("OPTIONS %s = %d %v", path, w.Code, w.Header())
			}
		})
		t.Run("POST "+path, func(t *testing.T) {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
			if w.Code != http.StatusMethodNotAllowed {
				t.Fatalf("POST %s = %d, want 405", path, w.Code)
			}
		})
	}
}

// TestOAuthOff proves that with OAuth off no route of Register or
// RegisterMetadata answers: the BFF calls neither, so each path and each
// method answers 404.
func TestOAuthOff(t *testing.T) {
	s := metadataServer(t)
	mux := http.NewServeMux()
	if on, _, _ := Effective(false, "https://app.example.com"); on {
		s.Register(mux)
		s.RegisterMetadata(mux)
	}
	paths := []string{
		"/api/v1/oauth/authorize",
		"/api/v1/oauth/authorize/abc",
		"/api/v1/oauth/token",
		"/api/v1/oauth/revoke",
		"/api/v1/oauth/register",
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/api/v1/mcp",
		"/.well-known/oauth-authorization-server",
	}
	methods := []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodOptions}
	for _, p := range paths {
		for _, m := range methods {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(m, p, nil))
			if w.Code != http.StatusNotFound {
				t.Errorf("%s %s = %d, want 404", m, p, w.Code)
			}
		}
	}
}
