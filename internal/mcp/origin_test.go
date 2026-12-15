package mcp

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// TestCheckOrigin checks the Origin rule of /api/v1/mcp.
func TestCheckOrigin(t *testing.T) {
	allowed := AllowedOrigins("https://dash.example/", []string{"https://a.example", "https://B.example:8443"})
	cases := []struct {
		name    string
		origins []string
		wantOK  bool
	}{
		{"no header", nil, true},
		{"dashboard", []string{"https://dash.example"}, true},
		{"dashboard URL with a final slash", []string{"https://dash.example/"}, false},
		{"listed with upper case", []string{"HTTPS://B.EXAMPLE:8443"}, true},
		{"foreign", []string{"https://evil.example"}, false},
		{"null", []string{"null"}, false},
		{"two headers", []string{"https://dash.example", "https://dash.example"}, false},
		{"a path", []string{"https://dash.example/x"}, false},
		{"userinfo", []string{"https://u@dash.example"}, false},
		{"parse error", []string{"://bad"}, false},
		{"another port", []string{"https://dash.example:8443"}, false},
		{"default port added", []string{"https://a.example:443"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", nil)
			for _, o := range tc.origins {
				r.Header.Add("Origin", o)
			}
			_, ok := CheckOrigin(r, allowed)
			if ok != tc.wantOK {
				t.Fatalf("CheckOrigin ok = %v, want %v", ok, tc.wantOK)
			}
		})
	}
}

// TestOriginGuard checks the answers of the guard: the refusal, the preflight,
// the CORS headers, and the paths that the guard does not touch.
func TestOriginGuard(t *testing.T) {
	allowed := AllowedOrigins("https://dash.example", nil)
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	guard := OriginGuard(allowed, ok)

	t.Run("foreign origin refused", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", nil)
		r.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		guard.ServeHTTP(rec, r)
		if rec.Code != http.StatusForbidden || rec.Body.String() != `{"error":"origin not allowed"}` {
			t.Fatalf("code %d body %s", rec.Code, rec.Body.String())
		}
		if rec.Header().Get("WWW-Authenticate") != "" || rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatal("the refusal carries a challenge or a CORS header")
		}
	})

	t.Run("options without origin gets no 204", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodOptions, "/api/v1/mcp", nil)
		r.Header.Set("Access-Control-Request-Method", "POST")
		rec := httptest.NewRecorder()
		guard.ServeHTTP(rec, r)
		if rec.Code == http.StatusNoContent || rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("code %d with CORS header %q", rec.Code, rec.Header().Get("Access-Control-Allow-Origin"))
		}
	})

	t.Run("valid preflight", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodOptions, "/api/v1/mcp", nil)
		r.Header.Set("Origin", "https://dash.example")
		r.Header.Set("Access-Control-Request-Method", "POST")
		r.Header.Set("Access-Control-Request-Headers", "authorization,content-type")
		rec := httptest.NewRecorder()
		guard.ServeHTTP(rec, r)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("code %d, want 204", rec.Code)
		}
		want := map[string]string{
			"Access-Control-Allow-Origin":  "https://dash.example",
			"Access-Control-Allow-Methods": "POST",
			"Access-Control-Max-Age":       "600",
		}
		for k, v := range want {
			if got := rec.Header().Get(k); got != v {
				t.Errorf("%s = %q, want %q", k, got, v)
			}
		}
		if rec.Header().Get("Access-Control-Allow-Credentials") != "" {
			t.Error("the preflight sets Access-Control-Allow-Credentials")
		}
	})

	t.Run("preflight with a refused header passes no CORS", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodOptions, "/api/v1/mcp", nil)
		r.Header.Set("Origin", "https://dash.example")
		r.Header.Set("Access-Control-Request-Method", "POST")
		r.Header.Set("Access-Control-Request-Headers", "x-other")
		rec := httptest.NewRecorder()
		guard.ServeHTTP(rec, r)
		if rec.Code == http.StatusNoContent {
			t.Fatal("a refused header got 204")
		}
	})

	t.Run("CORS headers on a real 401", func(t *testing.T) {
		next := auth.AuthMiddlewareWith(auth.MiddlewareConfig{}, ok, nil)
		g := OriginGuard(allowed, next)
		r := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", nil)
		r.Header.Set("Origin", "https://dash.example")
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, r)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("code %d, want 401", rec.Code)
		}
		if rec.Header().Get("Access-Control-Allow-Origin") != "https://dash.example" ||
			rec.Header().Get("Access-Control-Expose-Headers") != "WWW-Authenticate" {
			t.Fatalf("CORS headers %v", rec.Header())
		}
		if rec.Header().Get("Access-Control-Allow-Credentials") != "" {
			t.Fatal("the 401 sets Access-Control-Allow-Credentials")
		}
	})

	t.Run("other path passes unchecked", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/controllers", nil)
		r.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		guard.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("code %d, want 200", rec.Code)
		}
	})

	t.Run("port is not defaulted", func(t *testing.T) {
		list := AllowedOrigins("https://a.example", nil)
		if slices.Contains(list, "https://a.example:443") {
			t.Fatal("the allowed list gained a default port")
		}
		r := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", nil)
		r.Header.Set("Origin", "https://a.example:443")
		if _, ok := CheckOrigin(r, list); ok {
			t.Fatal("https://a.example:443 matched https://a.example")
		}
	})
}
