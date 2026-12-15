package auth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// countingProvider counts its calls. The MCP route must call it never.
type countingProvider struct {
	mockProvider
	calls int
}

func (c *countingProvider) Verify(ctx context.Context, token string) (*Claims, error) {
	c.calls++
	return c.mockProvider.Verify(ctx, token)
}

// fakeOAuthVerifier answers for the token "vma_ok" with an oauth credential,
// for "vma_down" with ErrUnavailable, and refuses every other token.
type fakeOAuthVerifier struct{}

func (fakeOAuthVerifier) Verify(_ context.Context, token string) (*Claims, Credential, error) {
	switch token {
	case "vma_ok":
		return &Claims{Subject: "oauth-user"}, Credential{Kind: CredentialOAuth, ClientID: "c", GrantID: "g", Scopes: []string{"mcp:read"}}, nil
	case "vma_down":
		return nil, Credential{}, ErrUnavailable
	}
	return nil, Credential{}, errors.New("refused")
}

// reservedKeyVerifier verifies every key to a Tenant agent subject.
type reservedKeyVerifier struct{}

func (reservedKeyVerifier) Verify(context.Context, string) (*Claims, error) {
	return &Claims{Subject: "agent:ns/team/a"}, nil
}

func (reservedKeyVerifier) CheckKey(context.Context, string) (*Claims, error) {
	return &Claims{Subject: "agent:ns/team/a"}, nil
}

// mcpTicket mints a real stream ticket for the MCP credential rows.
func mcpTicket(t *testing.T) string {
	t.Helper()
	iss := NewTicketIssuer(newTestSigner(t), "iss", 30*time.Second)
	ticket, _, err := iss.Mint(&Claims{Subject: "alice"}, "brood")
	if err != nil {
		t.Fatalf("mint ticket: %v", err)
	}
	return ticket
}

// mcpRouteCredentialSet holds the credential rows of /api/v1/mcp.
func mcpRouteCredentialSet(t *testing.T) {
	type row struct {
		name     string
		header   string
		cookie   string
		cfg      func(c *countingProvider, s *countingSchedule) MiddlewareConfig
		wantCode int
		wantBody string
		wantKind CredentialKind
		wantNext bool
	}
	withAll := func(c *countingProvider, s *countingSchedule) MiddlewareConfig {
		return MiddlewareConfig{Provider: c, KeyVerifier: &mockKeyVerifier{}, ScheduleVerifier: s, TenantAgentVerifier: stubTenantAgent{}, OAuthVerifier: fakeOAuthVerifier{}, OAuthEnabled: true}
	}
	rows := []row{
		{name: "no token", cfg: withAll, wantCode: 401, wantBody: `{"error":"not authenticated"}`},
		{name: "cookie alone", cookie: "valid-jwt", cfg: withAll, wantCode: 401, wantBody: `{"error":"not authenticated"}`},
		{name: "session jwt", header: "Bearer a.b.c", cfg: withAll, wantCode: 401, wantBody: `{"error":"credential not accepted on the MCP endpoint"}`},
		{name: "schedule token", header: "Bearer s.c.d", cfg: withAll, wantCode: 401, wantBody: `{"error":"credential not accepted on the MCP endpoint"}`},
		{name: "ticket", header: "Bearer " + mcpTicket(t), cfg: withAll, wantCode: 401, wantBody: `{"error":"credential not accepted on the MCP endpoint"}`},
		{name: "opaque token", header: "Bearer nope", cfg: withAll, wantCode: 401, wantBody: `{"error":"invalid token"}`},
		{name: "api key ok", header: "Bearer vk_prefix.secret", cfg: withAll, wantCode: 200, wantKind: CredentialAPIKey, wantNext: true},
		{name: "api key refused", header: "Bearer vk_bad.x", cfg: withAll, wantCode: 401, wantBody: `{"error":"invalid token"}`},
		{name: "api key without verifier", header: "Bearer vk_prefix.secret", cfg: func(c *countingProvider, s *countingSchedule) MiddlewareConfig {
			return MiddlewareConfig{Provider: c, ScheduleVerifier: s}
		}, wantCode: 401, wantBody: `{"error":"invalid token"}`},
		{name: "api key reserved subject", header: "Bearer vk_prefix.secret", cfg: func(c *countingProvider, s *countingSchedule) MiddlewareConfig {
			return MiddlewareConfig{Provider: c, KeyVerifier: reservedKeyVerifier{}}
		}, wantCode: 401, wantBody: `{"error":"invalid token"}`},
		{name: "oauth ok", header: "Bearer vma_ok", cfg: withAll, wantCode: 200, wantKind: CredentialOAuth, wantNext: true},
		{name: "oauth store down", header: "Bearer vma_down", cfg: withAll, wantCode: 503, wantBody: `{"error":"authorization store unavailable"}`},
		{name: "oauth refused", header: "Bearer vma_bad", cfg: withAll, wantCode: 401, wantBody: `{"error":"invalid token"}`},
		{name: "oauth without verifier", header: "Bearer vma_ok", cfg: func(c *countingProvider, s *countingSchedule) MiddlewareConfig {
			return MiddlewareConfig{Provider: c, KeyVerifier: &mockKeyVerifier{}}
		}, wantCode: 401, wantBody: `{"error":"invalid token"}`},
		{name: "oauth verifier with OAuth off", header: "Bearer vma_ok", cfg: func(c *countingProvider, s *countingSchedule) MiddlewareConfig {
			return MiddlewareConfig{Provider: c, KeyVerifier: &mockKeyVerifier{}, OAuthVerifier: fakeOAuthVerifier{}}
		}, wantCode: 401, wantBody: `{"error":"invalid token"}`},
		{name: "tenant agent", header: "Bearer agent-token", cfg: withAll, wantCode: 200, wantKind: CredentialTenantAgent, wantNext: true},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			c := &countingProvider{mockProvider: mockProvider{}}
			s := &countingSchedule{}
			var got Credential
			var ok, nextCalled bool
			next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				nextCalled = true
				got, ok = CredentialFrom(r.Context())
			})
			req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", strings.NewReader("{}"))
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			if tc.cookie != "" {
				req.AddCookie(&http.Cookie{Name: "varroa_token", Value: tc.cookie})
			}
			rec := httptest.NewRecorder()
			cfg := tc.cfg(c, s)
			AuthMiddlewareWith(cfg, next, slog.Default()).ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("code %d, want %d; body %s", rec.Code, tc.wantCode, rec.Body.String())
			}
			if tc.wantBody != "" && strings.TrimSpace(rec.Body.String()) != tc.wantBody {
				t.Fatalf("body %s, want %s", rec.Body.String(), tc.wantBody)
			}
			// TestChallenge checks the header with OAuth on.
			if !cfg.OAuthEnabled && rec.Header().Get("WWW-Authenticate") != "" {
				t.Fatal("the 401 carries WWW-Authenticate with OAuth off")
			}
			if c.calls != 0 || s.calls != 0 {
				t.Fatalf("provider calls %d, schedule calls %d; want 0 and 0", c.calls, s.calls)
			}
			if tc.wantNext != nextCalled {
				t.Fatalf("next called %v, want %v", nextCalled, tc.wantNext)
			}
			if tc.wantNext && (!ok || got.Kind != tc.wantKind) {
				t.Fatalf("credential %+v ok %v, want kind %s", got, ok, tc.wantKind)
			}
			if tc.name == "oauth store down" && rec.Header().Get("Retry-After") != "2" {
				t.Fatalf("Retry-After %q, want 2", rec.Header().Get("Retry-After"))
			}
		})
	}
}

// TestMCPRoute checks the credential set of /api/v1/mcp (R5, R6).
func TestMCPRoute(t *testing.T) {
	t.Run("credential-set", mcpRouteCredentialSet)
	t.Run("oauth-paths", mcpRouteOAuthPaths)
}

// TestVMAOtherRoutes checks that an OAuth access token is valid on the MCP
// endpoint only (R6).
func TestVMAOtherRoutes(t *testing.T) {
	logger := slog.Default()
	cfg := MiddlewareConfig{Provider: &mockProvider{}, KeyVerifier: &mockKeyVerifier{}, OAuthVerifier: fakeOAuthVerifier{}, OAuthEnabled: true}

	t.Run("controllers refused", func(t *testing.T) {
		called := false
		next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true })
		req := httptest.NewRequest(http.MethodGet, "/api/v1/controllers", nil)
		req.Header.Set("Authorization", "Bearer vma_ok")
		rec := httptest.NewRecorder()
		AuthMiddlewareWith(cfg, next, logger).ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || rec.Body.String() != `{"error":"invalid token"}` {
			t.Fatalf("code %d body %s", rec.Code, rec.Body.String())
		}
		if called {
			t.Fatal("the route ran")
		}
	})

	t.Run("auth-config open", func(t *testing.T) {
		called := false
		next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true })
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth-config", nil)
		req.Header.Set("Authorization", "Bearer vma_ok")
		rec := httptest.NewRecorder()
		AuthMiddlewareWith(cfg, next, logger).ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !called {
			t.Fatalf("code %d, called %v", rec.Code, called)
		}
	})

	t.Run("login runs with no claims", func(t *testing.T) {
		var claims *Claims
		next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { claims = ClaimsFromContext(r.Context()) })
		req := httptest.NewRequest(http.MethodGet, "/api/v1/login", nil)
		req.Header.Set("Authorization", "Bearer vma_ok")
		rec := httptest.NewRecorder()
		AuthMiddlewareWith(cfg, next, logger).ServeHTTP(rec, req)
		if claims != nil {
			t.Fatalf("claims %+v, want none", claims)
		}
	})
}
