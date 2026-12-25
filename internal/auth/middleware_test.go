package auth

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/varroaci/varroa-jenkins/api/openapi"
)

type mockProvider struct {
	mode AuthMode
}

func (m *mockProvider) Mode() AuthMode { return m.mode }
func (m *mockProvider) Verify(_ context.Context, token string) (*Claims, error) {
	if token == "valid-jwt" {
		return &Claims{Subject: "jwt-user", Email: "jwt@test.com", Groups: []string{"users"}}, nil
	}
	return nil, http.ErrAbortHandler
}
func (m *mockProvider) CookieDomain() string              { return "" }
func (m *mockProvider) Discovery() ([]byte, []byte, bool) { return nil, nil, false }

type mockKeyVerifier struct{}

func (m *mockKeyVerifier) Verify(_ context.Context, token string) (*Claims, error) {
	if token == "vk_prefix.secret" {
		return &Claims{Subject: "apikey-user", Email: "apikey@test.com", Groups: []string{"developers"}}, nil
	}
	return nil, http.ErrAbortHandler
}

func (m *mockKeyVerifier) CheckKey(context.Context, string) (*Claims, error) {
	return nil, errors.New("mock key verifier checks no key")
}

func TestAuthMiddleware_SSETicketAndQueryTokenRejection(t *testing.T) {
	mp := &mockProvider{}
	mkv := &mockKeyVerifier{}
	logger := slog.Default()
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "iss", 30*time.Second)
	tv := NewTicketVerifier(signer.PublicKey(), "iss")

	t.Run("valid ticket on SSE route authenticates", func(t *testing.T) {
		ticket, _, _ := iss.Mint(&Claims{Subject: "alice"}, "brood")
		var claims *Claims
		next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { claims = ClaimsFromContext(r.Context()) })
		mw := AuthMiddleware(mp, mkv, tv, nil, nil, next, logger)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/stream/brood?ticket="+ticket, nil)
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rec.Code)
		}
		if claims == nil || claims.Subject != "alice" {
			t.Errorf("ticket claims not injected: %+v", claims)
		}
	})

	t.Run("session token in query string is NOT honored", func(t *testing.T) {
		// The old ?token= leak path must be gone: a valid session JWT in the query
		// must not authenticate, on any route (SSE or not).
		for _, path := range []string{"/api/v1/settings?token=valid-jwt", "/api/v1/stream/brood?token=valid-jwt"} {
			next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
			mw := AuthMiddleware(mp, mkv, tv, nil, nil, next, logger)
			req := httptest.NewRequest(http.MethodGet, path, nil)
			rec := httptest.NewRecorder()
			mw.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s: expected 401 (query token rejected), got %d", path, rec.Code)
			}
		}
	})
}

func TestAuthMiddlewareRoutesApiKeys(t *testing.T) {
	mp := &mockProvider{}
	mkv := &mockKeyVerifier{}
	logger := slog.Default()

	t.Run("routes vk_ token to key verifier", func(t *testing.T) {
		var claims *Claims
		next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			claims = ClaimsFromContext(r.Context())
		})
		mw := AuthMiddleware(mp, mkv, nil, nil, nil, next, logger)

		req := httptest.NewRequest("GET", "/api/v1/me", nil)
		req.Header.Set("Authorization", "Bearer vk_prefix.secret")
		mw.ServeHTTP(httptest.NewRecorder(), req)

		if claims == nil || claims.Subject != "apikey-user" {
			t.Errorf("expected apikey-user claims, got %v", claims)
		}
	})

	t.Run("routes JWT token to provider", func(t *testing.T) {
		var claims *Claims
		next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			claims = ClaimsFromContext(r.Context())
		})
		mw := AuthMiddleware(mp, mkv, nil, nil, nil, next, logger)

		req := httptest.NewRequest("GET", "/api/v1/me", nil)
		req.Header.Set("Authorization", "Bearer valid-jwt")
		mw.ServeHTTP(httptest.NewRecorder(), req)

		if claims == nil || claims.Subject != "jwt-user" {
			t.Errorf("expected jwt-user claims, got %v", claims)
		}
	})

	t.Run("rejects bad vk_ token with 401", func(t *testing.T) {
		next := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {})
		mw := AuthMiddleware(mp, mkv, nil, nil, nil, next, logger)

		req := httptest.NewRequest("GET", "/api/v1/me", nil)
		req.Header.Set("Authorization", "Bearer vk_bad.bad")
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req)

		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected 401, got %d", rec.Code)
		}
	})

	t.Run("non-API routes bypass auth", func(t *testing.T) {
		var called bool
		next := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
			called = true
		})
		mw := AuthMiddleware(mp, mkv, nil, nil, nil, next, logger)

		req := httptest.NewRequest("GET", "/health", nil)
		mw.ServeHTTP(httptest.NewRecorder(), req)

		if !called {
			t.Error("expected non-API route to be handled")
		}
	})
}

func TestAuthMiddleware_OpenAPIDocsExemptions(t *testing.T) {
	mp := &mockProvider{}
	mkv := &mockKeyVerifier{}
	logger := slog.Default()

	t.Run("GET /api/v1/openapi.json unauthenticated", func(t *testing.T) {
		var called bool
		next := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
			called = true
		})
		mw := AuthMiddleware(mp, mkv, nil, nil, nil, next, logger)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/openapi.json", nil)
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("expected 200, got %d", rec.Code)
		}
		if !called {
			t.Error("expected handler to be called")
		}
	})

	t.Run("GET /api/v1/docs unauthenticated", func(t *testing.T) {
		var called bool
		next := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
			called = true
		})
		mw := AuthMiddleware(mp, mkv, nil, nil, nil, next, logger)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/docs", nil)
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("expected 200, got %d", rec.Code)
		}
		if !called {
			t.Error("expected handler to be called")
		}
	})

	t.Run("GET /api/v1/docs/rapidoc-min.js unauthenticated", func(t *testing.T) {
		var called bool
		next := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
			called = true
		})
		mw := AuthMiddleware(mp, mkv, nil, nil, nil, next, logger)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/docs/rapidoc-min.js", nil)
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("expected 200, got %d", rec.Code)
		}
		if !called {
			t.Error("expected handler to be called")
		}
	})

	t.Run("POST /api/v1/docs still requires auth", func(t *testing.T) {
		next := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {})
		mw := AuthMiddleware(mp, mkv, nil, nil, nil, next, logger)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/docs", nil)
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected 401, got %d", rec.Code)
		}
	})
}

// TestAuthMiddleware_BrowserSpansNeedASession checks that the route that sends
// browser spans to the collector takes no batch from an unknown caller.
func TestAuthMiddleware_BrowserSpansNeedASession(t *testing.T) {
	for token, want := range map[string]int{"": http.StatusUnauthorized, "wrong": http.StatusUnauthorized, "valid-jwt": http.StatusOK} {
		var called bool
		next := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { called = true })
		mw := AuthMiddleware(&mockProvider{}, &mockKeyVerifier{}, nil, nil, nil, next, slog.Default())
		req := httptest.NewRequest(http.MethodPost, "/api/v1/otel/v1/traces", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req)
		if rec.Code != want || called != (want == http.StatusOK) {
			t.Errorf("token %q: status %d and handler called %v, want %d", token, rec.Code, called, want)
		}
	}
}

func TestAuthMiddleware_OIDCAuthEndpoints(t *testing.T) {
	mp := &mockProvider{}
	mkv := &mockKeyVerifier{}
	logger := slog.Default()

	for _, tc := range []struct {
		name   string
		method string
		path   string
		allow  bool
	}{
		{"GET /api/v1/auth/login allowed", http.MethodGet, "/api/v1/auth/login", true},
		{"POST /api/v1/auth/login blocked", http.MethodPost, "/api/v1/auth/login", false},
		{"GET /api/v1/login allowed", http.MethodGet, "/api/v1/login", true},
		{"PUT /api/v1/login blocked", http.MethodPut, "/api/v1/login", false},
		{"GET /api/v1/callback allowed", http.MethodGet, "/api/v1/callback", true},
		{"POST /api/v1/callback blocked", http.MethodPost, "/api/v1/callback", false},
		{"GET /api/v1/auth-config allowed", http.MethodGet, "/api/v1/auth-config", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var called bool
			next := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
				called = true
			})
			mw := AuthMiddleware(mp, mkv, nil, nil, nil, next, logger)
			req := httptest.NewRequest(tc.method, tc.path, nil)
			rec := httptest.NewRecorder()
			mw.ServeHTTP(rec, req)
			if tc.allow {
				if !called {
					t.Errorf("expected handler to be called for %s %s", tc.method, tc.path)
				}
			} else {
				if rec.Code != http.StatusUnauthorized {
					t.Errorf("expected 401 for %s %s, got %d", tc.method, tc.path, rec.Code)
				}
			}
		})
	}
}

// TestAuthMiddleware_PipelinesTicketBoundToOneTenant proves the middleware
// verifies a stream ticket against the path's own scope, so a ticket for
// one tenant cannot open another tenant's stream.
func TestAuthMiddleware_PipelinesTicketBoundToOneTenant(t *testing.T) {
	mp := &mockProvider{}
	mkv := &mockKeyVerifier{}
	logger := slog.Default()
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "iss", 30*time.Second)
	tv := NewTicketVerifier(signer.PublicKey(), "iss")

	ticket, _, _ := iss.Mint(&Claims{Subject: "alice"}, "pipelines:team-a")

	for _, tc := range []struct {
		name string
		path string
		want int
	}{
		{"the ticket's own tenant", "/api/v1/pipelines/team-a/stream", http.StatusOK},
		{"another tenant", "/api/v1/pipelines/team-b/stream", http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			})
			mw := AuthMiddleware(mp, mkv, tv, nil, nil, next, logger)
			req := httptest.NewRequest(http.MethodGet, tc.path+"?ticket="+ticket, nil)
			rec := httptest.NewRecorder()
			mw.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("%s: status = %d, want %d", tc.path, rec.Code, tc.want)
			}
		})
	}
}

// TestAuthMiddleware_BrowserLoginOptionalSession proves that GET /api/v1/login
// runs without a token. A valid session adds its claims, and any other token
// adds none. None of these answers 401.
func TestAuthMiddleware_BrowserLoginOptionalSession(t *testing.T) {
	mp := &mockProvider{}
	mkv := &mockKeyVerifier{}
	logger := slog.Default()

	for _, tc := range []struct {
		name        string
		cookie      string
		wantSubject string
	}{
		{"no cookie", "", ""},
		{"valid cookie", "valid-jwt", "jwt-user"},
		{"refused cookie", "bad", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var called bool
			var gotSubject string
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				if c := ClaimsFromContext(r.Context()); c != nil {
					gotSubject = c.Subject
				}
				w.WriteHeader(http.StatusOK)
			})
			mw := AuthMiddleware(mp, mkv, nil, nil, nil, next, logger)
			req := httptest.NewRequest(http.MethodGet, "/api/v1/login?state=x", nil)
			if tc.cookie != "" {
				req.AddCookie(&http.Cookie{Name: "varroa_token", Value: tc.cookie})
			}
			rec := httptest.NewRecorder()
			mw.ServeHTTP(rec, req)

			if !called {
				t.Fatalf("expected the handler to run, got status %d", rec.Code)
			}
			if rec.Code == http.StatusUnauthorized {
				t.Fatalf("expected no 401, got %d", rec.Code)
			}
			if gotSubject != tc.wantSubject {
				t.Errorf("subject = %q, want %q", gotSubject, tc.wantSubject)
			}
		})
	}
}

// TestAuthMiddleware_BrowserLoginHeadWithoutTokenIs401 proves that only GET
// reaches the realm entry without a token. HEAD keeps the 401 of other routes.
func TestAuthMiddleware_BrowserLoginHeadWithoutTokenIs401(t *testing.T) {
	var called bool
	next := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { called = true })
	mw := AuthMiddleware(&mockProvider{}, &mockKeyVerifier{}, nil, nil, nil, next, slog.Default())
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/api/v1/login?state=x", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("HEAD /api/v1/login: expected 401, got %d", rec.Code)
	}
	if called {
		t.Error("HEAD /api/v1/login reached the handler without a token")
	}
}

// TestIdentityPathsNeedNoSignIn proves that the exemption of the identity
// documents opens exactly two paths, and only for GET. It also lists each public
// operation of the contract, so a new public path fails the test.
func TestIdentityPathsNeedNoSignIn(t *testing.T) {
	mw := AuthMiddlewareWith(MiddlewareConfig{Provider: &mockProvider{}, KeyVerifier: &mockKeyVerifier{}, OAuthEnabled: true},
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }), slog.New(slog.DiscardHandler))
	public := func(method, path string) bool {
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		return rec.Code == http.StatusTeapot
	}

	identityPaths := []string{"/api/v1/identity/.well-known/openid-configuration", "/api/v1/identity/jwks.json"}
	if got := slices.Sorted(maps.Keys(identityKeyPaths)); !slices.Equal(got, identityPaths) {
		t.Errorf("the exemption names %q, want %q", got, identityPaths)
	}
	for _, path := range identityPaths {
		for _, target := range []string{path, path + "?a=b", path + "?a=%2F", "http://varroa.example.test" + path} {
			if !public(http.MethodGet, target) {
				t.Errorf("GET %s needs a sign-in", target)
			}
		}
		for _, method := range []string{http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions} {
			if public(method, path) {
				t.Errorf("%s %s needs no sign-in", method, path)
			}
		}
	}
	for _, path := range []string{
		"/api/v1/identity", "/api/v1/identity/", "/api/v1/identity/.well-known/", "/api/v1/identity/.well-known/jwks.json",
		"/api/v1/identity/.well-known/openid-configuration/", "/api/v1/identity/jwks.json/", "/api/v1/identity/jwks.json/x",
		"/api/v1/identity/x/../jwks.json", "/api/v1/identity/JWKS.json", "/api/v1/identity//jwks.json", "/api/v1/identity/x",
		"/api/v1/identity-settings", "/api/v1/x/identity/jwks.json",
		// Each path decodes to a public path, but the router reads it as sent.
		"/api/v1/identity%2Fjwks.json", "/api/v1/identity%2fjwks.json", "/api%2Fv1/identity/jwks.json",
		"/api/v1/identity/jwks%2Ejson", "/api/v1/identity/jwks%2ejson", "/api/v1/identity/%6Awks.json",
		"/api/v1/identity%2F.well-known/openid-configuration", "/api/v1/identity/.well-known%2Fopenid-configuration",
		"/api/v1/identity/%2Ewell-known/openid-configuration", "/api/v1/identity/%2ewell-known/openid-configuration",
		"/api/v1/identity%2Fjwks.json?a=b", "/api/v1/identity/./jwks.json",
		"http://varroa.example.test/api/v1/identity%2Fjwks.json",
	} {
		if public(http.MethodGet, path) {
			t.Errorf("GET %s needs no sign-in", path)
		}
	}

	doc, err := (&openapi3.Loader{IsExternalRefsAllowed: false}).LoadFromData(openapi.SpecJSON)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	parameter := regexp.MustCompile(`\{[^}]*\}`)
	for path, item := range doc.Paths.Map() {
		for method := range item.Operations() {
			if strings.HasPrefix(path, "/api/") && public(method, parameter.ReplaceAllString(path, "x")) {
				got = append(got, method+" "+path)
			}
		}
	}
	slices.Sort(got)
	want := []string{
		"GET /api/v1/auth-config",
		"GET /api/v1/auth/login",
		"GET /api/v1/callback",
		"GET /api/v1/docs",
		"GET /api/v1/docs/{asset}",
		"GET /api/v1/identity/.well-known/openid-configuration",
		"GET /api/v1/identity/jwks.json",
		"GET /api/v1/login",
		"GET /api/v1/oauth/authorize",
		"GET /api/v1/oauth/authorize/{callback}",
		"GET /api/v1/openapi.json",
		"POST /api/v1/login",
		"POST /api/v1/oauth/register",
		"POST /api/v1/oauth/revoke",
		"POST /api/v1/oauth/token",
	}
	if !slices.Equal(got, want) {
		t.Errorf("public operations\n%q\nwant\n%q", got, want)
	}
}
