package oauthserver

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// routesServer builds a Server over a new store and mounts its routes on a
// new mux.
func routesServer(t *testing.T) (*Server, *http.ServeMux) {
	t.Helper()
	cfg := testConfig()
	cfg.StaticClients = []StaticClient{{ClientID: "static1", ClientName: "Static", RedirectURIs: []string{"http://127.0.0.1/cb"}}}
	st := newTestStore(t, store.Config{})
	s, err := NewServer(cfg, "https://app.example.com", st, newFakeUsers(), "ns", auth.AuthModeLocal, slog.Default())
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	s.Register(mux)
	return s, mux
}

// TestMethods checks that each OAuth route answers its exact method (R9).
func TestMethods(t *testing.T) {
	t.Run("authorize answers GET and refuses each other method", func(t *testing.T) {
		s, mux := routesServer(t)
		for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodOptions, http.MethodHead} {
			before := s.authorizeWindow.n
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(m, "/api/v1/oauth/authorize", nil))
			if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodGet {
				t.Fatalf("%s: code %d, Allow %q; want 405 with Allow GET", m, rec.Code, rec.Header().Get("Allow"))
			}
			if rec.Body.String() != `{"error":"method not allowed"}` || rec.Header().Get("Content-Type") != "application/json" {
				t.Fatalf("%s: body %s, Content-Type %q", m, rec.Body.String(), rec.Header().Get("Content-Type"))
			}
			if s.authorizeWindow.n != before {
				t.Fatalf("%s: a refused method used the authorize limiter", m)
			}
		}
	})

	t.Run("authorize GET reaches the handler", func(t *testing.T) {
		s, mux := routesServer(t)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/oauth/authorize", nil))
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/oauth/error?code=invalid_client" {
			t.Fatalf("code %d, Location %q; want the error page", rec.Code, rec.Header().Get("Location"))
		}
		if s.authorizeWindow.n != 1 {
			t.Fatalf("limiter count %d, want 1", s.authorizeWindow.n)
		}
	})

	t.Run("callback answers GET and refuses each other method", func(t *testing.T) {
		_, mux := routesServer(t)
		for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodOptions, http.MethodHead} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(m, "/api/v1/oauth/authorize/zzz", nil))
			if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodGet {
				t.Fatalf("%s: code %d, Allow %q; want 405 with Allow GET", m, rec.Code, rec.Header().Get("Allow"))
			}
		}
	})

	t.Run("callback GET reaches the handler", func(t *testing.T) {
		_, mux := routesServer(t)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/oauth/authorize/zzz", nil))
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/oauth/error?code=request_expired" {
			t.Fatalf("code %d, Location %q; want request_expired", rec.Code, rec.Header().Get("Location"))
		}
	})

	t.Run("token, revoke, and register answer POST and refuse each other method", func(t *testing.T) {
		_, mux := routesServer(t)
		for _, path := range []string{"/api/v1/oauth/token", "/api/v1/oauth/revoke", "/api/v1/oauth/register"} {
			for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodDelete, http.MethodHead} {
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, httptest.NewRequest(m, path, nil))
				if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
					t.Fatalf("%s %s: code %d, Allow %q; want 405 with Allow POST", m, path, rec.Code, rec.Header().Get("Allow"))
				}
				if rec.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("%s %s: Cache-Control %q; want no-store", m, path, rec.Header().Get("Cache-Control"))
				}
			}
		}
	})

	t.Run("the token route answers an unsupported grant type with 400", func(t *testing.T) {
		_, mux := routesServer(t)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/token", strings.NewReader("grant_type=password"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || rec.Body.String() != `{"error":"unsupported_grant_type"}` {
			t.Fatalf("code %d, body %s; want 400 unsupported_grant_type", rec.Code, rec.Body.String())
		}
	})
}

// TestRoutesAllowList checks that no path below the OAuth prefix reaches
// another library route (R9).
func TestRoutesAllowList(t *testing.T) {
	t.Run("routes the wrapper does not mount answer 404", func(t *testing.T) {
		_, mux := routesServer(t)
		for _, p := range []string{
			"/api/v1/oauth/authorize/a/b",
			"/api/v1/oauth/userinfo",
			"/api/v1/oauth/jwks",
			"/.well-known/openid-configuration",
			"/api/v1/oauth/introspect",
			"/api/v1/oauth/register/x",
		} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("GET %s: code %d, want 404", p, rec.Code)
			}
		}
	})

	t.Run("register answers 404 while no registrar is set", func(t *testing.T) {
		s, _ := routesServer(t)
		if s.registrar != nil {
			t.Fatal("registrar set before group 5")
		}
		rec := httptest.NewRecorder()
		s.wrap(route{name: "register", method: http.MethodPost, protocol: true}, func(http.ResponseWriter, *http.Request, *store.Tx) {
			t.Fatal("the register handler ran")
		}).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/oauth/register", nil))
		if rec.Code != http.StatusNotFound || rec.Body.String() != `{"error":"not found"}` {
			t.Fatalf("code %d, body %s; want 404 not found", rec.Code, rec.Body.String())
		}
	})

	t.Run("protocol branch: origin, preflight, method, and CORS", func(t *testing.T) {
		s, _ := routesServer(t)
		stub := func(w http.ResponseWriter, r *http.Request, tx *store.Tx) {
			if tx.Route != "token" {
				t.Errorf("tx route %q, want token", tx.Route)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}
		h := s.wrap(route{name: "token", method: http.MethodPost, protocol: true}, stub)
		const origin = "https://app.example.com"
		serve := func(method, o string, mod func(*http.Request)) *httptest.ResponseRecorder {
			req := httptest.NewRequest(method, "/api/v1/oauth/token", nil)
			if o != "" {
				req.Header.Set("Origin", o)
			}
			if mod != nil {
				mod(req)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Header().Get("Access-Control-Allow-Credentials") != "" {
				t.Fatalf("%s: the answer carries Access-Control-Allow-Credentials", method)
			}
			return rec
		}
		preflight := func(req *http.Request) {
			req.Header.Set("Access-Control-Request-Method", http.MethodPost)
		}

		if rec := serve(http.MethodPost, "https://evil.example", nil); rec.Code != http.StatusForbidden ||
			rec.Body.String() != `{"error":"origin not allowed"}` {
			t.Fatalf("foreign origin: code %d, body %s; want 403", rec.Code, rec.Body.String())
		}
		if rec := serve(http.MethodOptions, origin, preflight); rec.Code != http.StatusNoContent ||
			rec.Header().Get("Access-Control-Allow-Origin") != origin {
			t.Fatalf("valid preflight: code %d; want 204 with the origin", rec.Code)
		}
		if rec := serve(http.MethodOptions, origin, func(req *http.Request) {
			req.Header.Set("Access-Control-Request-Method", http.MethodGet)
		}); rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("preflight for GET: code %d, want 405", rec.Code)
		}
		if rec := serve(http.MethodOptions, origin, func(req *http.Request) {
			preflight(req)
			req.Header.Set("Access-Control-Request-Headers", "x-evil")
		}); rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("preflight with another header: code %d, want 405", rec.Code)
		}
		if rec := serve(http.MethodOptions, "", preflight); rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("preflight with no origin: code %d, want 405", rec.Code)
		}
		if rec := serve(http.MethodPost, origin, nil); rec.Code != http.StatusOK ||
			rec.Header().Get("Access-Control-Allow-Origin") != origin ||
			!strings.Contains(rec.Header().Get("Access-Control-Expose-Headers"), "WWW-Authenticate") ||
			!strings.Contains(rec.Header().Get("Vary"), "Origin") {
			t.Fatalf("real answer: code %d, headers %v; want the CORS headers", rec.Code, rec.Header())
		}
		if rec := serve(http.MethodPost, "", nil); rec.Header().Get("Access-Control-Allow-Origin") != "" || rec.Code != http.StatusOK {
			t.Fatalf("real answer with no origin: code %d, headers %v", rec.Code, rec.Header())
		}
		if rec := serve(http.MethodGet, origin, nil); rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("GET on a POST route: code %d, want 405", rec.Code)
		}
	})

	t.Run("the protocol routes are mounted at their exact paths only", func(t *testing.T) {
		_, mux := routesServer(t)
		for _, p := range []string{"/api/v1/oauth/token/x", "/api/v1/oauth/revoke/x", "/api/v1/oauth/tokens"} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, p, nil))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("POST %s: code %d, want 404", p, rec.Code)
			}
		}
	})
}
