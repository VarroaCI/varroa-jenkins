package auth

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestChallenge checks the WWW-Authenticate header of each answer of
// /api/v1/mcp with OAuth on and off (R4, D4).
func TestChallenge(t *testing.T) {
	const rmu = "https://dash.example/.well-known/oauth-protected-resource/api/v1/mcp"
	const (
		noError = `Bearer resource_metadata="` + rmu + `", scope="mcp:write"`
		invalid = `Bearer error="invalid_token", error_description="The access token is not valid.", resource_metadata="` + rmu + `", scope="mcp:write"`
		jwt     = `Bearer error="invalid_token", error_description="Use an OAuth access token or an API key.", resource_metadata="` + rmu + `", scope="mcp:write"`
	)
	config := func(on bool) MiddlewareConfig {
		cfg := MiddlewareConfig{
			Provider:            &mockProvider{},
			KeyVerifier:         &mockKeyVerifier{},
			ScheduleVerifier:    &countingSchedule{},
			TenantAgentVerifier: stubTenantAgent{err: errors.New("refused")},
			OAuthVerifier:       fakeOAuthVerifier{},
			OAuthEnabled:        on,
		}
		if on {
			cfg.ResourceMetadataURL = rmu
		}
		return cfg
	}
	rows := []struct {
		name          string
		authorization string
		cookie        string
		cfg           func(on bool) MiddlewareConfig
		wantCode      int
		wantBody      string
		wantChallenge string
	}{
		{name: "no header", wantCode: 401, wantBody: `{"error":"not authenticated"}`, wantChallenge: noError},
		{name: "cookie alone", cookie: "valid-jwt", wantCode: 401, wantBody: `{"error":"not authenticated"}`, wantChallenge: noError},
		{name: "basic scheme", authorization: "Basic dXNlcjpwYXNz", wantCode: 401, wantBody: `{"error":"not authenticated"}`, wantChallenge: noError},
		{name: "empty bearer", authorization: "Bearer ", wantCode: 401, wantBody: `{"error":"not authenticated"}`, wantChallenge: noError},
		{name: "wrong api key", authorization: "Bearer vk_bad.x", wantCode: 401, wantBody: `{"error":"invalid token"}`, wantChallenge: invalid},
		{name: "api key with a reserved subject", authorization: "Bearer vk_prefix.secret", cfg: func(on bool) MiddlewareConfig {
			cfg := config(on)
			cfg.KeyVerifier = reservedKeyVerifier{}
			return cfg
		}, wantCode: 401, wantBody: `{"error":"invalid token"}`, wantChallenge: invalid},
		{name: "api key with no verifier", authorization: "Bearer vk_prefix.secret", cfg: func(on bool) MiddlewareConfig {
			cfg := config(on)
			cfg.KeyVerifier = nil
			return cfg
		}, wantCode: 401, wantBody: `{"error":"invalid token"}`, wantChallenge: invalid},
		{name: "wrong access token", authorization: "Bearer vma_bad", wantCode: 401, wantBody: `{"error":"invalid token"}`, wantChallenge: invalid},
		{name: "refused tenant agent token", authorization: "Bearer agent-token", wantCode: 401, wantBody: `{"error":"invalid token"}`, wantChallenge: invalid},
		{name: "unmatched token with no JWT shape", authorization: "Bearer nope", wantCode: 401, wantBody: `{"error":"invalid token"}`, wantChallenge: invalid},
		{name: "unmatched token with the JWT shape", authorization: "Bearer a.b.c", wantCode: 401, wantBody: `{"error":"credential not accepted on the MCP endpoint"}`, wantChallenge: jwt},
		{name: "store down", authorization: "Bearer vma_down", wantCode: 503, wantBody: `{"error":"authorization store unavailable"}`},
		{name: "valid api key", authorization: "Bearer vk_prefix.secret", wantCode: 200},
		{name: "valid access token", authorization: "Bearer vma_ok", wantCode: 200},
	}
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	for _, on := range []bool{true, false} {
		state := "off"
		if on {
			state = "on"
		}
		for _, tc := range rows {
			t.Run(state+"/"+tc.name, func(t *testing.T) {
				cfg := config(on)
				if tc.cfg != nil {
					cfg = tc.cfg(on)
				}
				req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", strings.NewReader("{}"))
				if tc.authorization != "" {
					req.Header.Set("Authorization", tc.authorization)
				}
				if tc.cookie != "" {
					req.AddCookie(&http.Cookie{Name: "varroa_token", Value: tc.cookie})
				}
				rec := httptest.NewRecorder()
				AuthMiddlewareWith(cfg, next, slog.Default()).ServeHTTP(rec, req)

				wantCode, wantBody := tc.wantCode, tc.wantBody
				if !on && tc.name == "valid access token" {
					wantCode, wantBody = 401, `{"error":"invalid token"}`
				}
				if !on && tc.name == "store down" {
					wantCode, wantBody = 401, `{"error":"invalid token"}`
				}
				if rec.Code != wantCode {
					t.Fatalf("code %d, want %d; body %s", rec.Code, wantCode, rec.Body.String())
				}
				if wantBody != "" && rec.Body.String() != wantBody {
					t.Fatalf("body %s, want %s", rec.Body.String(), wantBody)
				}
				want := ""
				if on {
					want = tc.wantChallenge
				}
				if got := rec.Header().Values("WWW-Authenticate"); (want == "" && len(got) != 0) || (want != "" && (len(got) != 1 || got[0] != want)) {
					t.Fatalf("WWW-Authenticate %q, want %q", got, want)
				}
				if on && tc.name == "store down" && rec.Header().Get("Retry-After") != "2" {
					t.Fatalf("Retry-After %q, want 2", rec.Header().Get("Retry-After"))
				}
			})
		}
	}

	t.Run("other paths carry no challenge", func(t *testing.T) {
		for _, path := range []string{"/api/v1/controllers", "/api/v1/mcp/x", "/api/v1/oauth/requests/x"} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			rec := httptest.NewRecorder()
			AuthMiddlewareWith(config(true), next, slog.Default()).ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != "" {
				t.Fatalf("%s: code %d, WWW-Authenticate %q; want 401 with no challenge", path, rec.Code, rec.Header().Get("WWW-Authenticate"))
			}
		}
	})
}
