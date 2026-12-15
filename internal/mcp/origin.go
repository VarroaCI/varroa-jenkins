package mcp

import (
	"net/http"
	"slices"
	"strings"

	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// AllowedOrigins answers the origins that the guard admits.
func AllowedOrigins(dashboardURL string, extra []string) []string {
	var out []string
	for _, v := range append([]string{dashboardURL}, extra...) {
		if o, ok := auth.NormalizeOrigin(v); ok {
			out = append(out, o)
		}
	}
	return out
}

// CheckOrigin answers the received origin and whether it passes.
func CheckOrigin(r *http.Request, allowed []string) (string, bool) {
	vals := r.Header.Values("Origin")
	if len(vals) == 0 {
		return "", true
	}
	if len(vals) > 1 {
		return "", false
	}
	o, ok := auth.OriginHeader(vals[0])
	if !ok {
		return "", false
	}
	if slices.Contains(allowed, o) {
		return vals[0], true
	}
	return "", false
}

var preflightHeaders = []string{"authorization", "content-type", "mcp-protocol-version", "mcp-method", "mcp-name"}

func preflightHeadersAllowed(r *http.Request) bool {
	for _, v := range r.Header.Values("Access-Control-Request-Headers") {
		for _, h := range strings.Split(v, ",") {
			h = strings.ToLower(strings.TrimSpace(h))
			if h != "" && !slices.Contains(preflightHeaders, h) {
				return false
			}
		}
	}
	return true
}

// OriginGuard checks the Origin of /api/v1/mcp before authentication.
func OriginGuard(allowed []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/mcp" {
			next.ServeHTTP(w, r)
			return
		}
		origin, ok := CheckOrigin(r, allowed)
		if !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"origin not allowed"}`))
			return
		}
		if origin == "" {
			next.ServeHTTP(w, r)
			return
		}
		if ValidPreflight(r) {
			WritePreflight(w, origin)
			return
		}
		SetCORS(w.Header(), origin)
		next.ServeHTTP(w, r)
	})
}

// ValidPreflight reports whether r is a valid CORS preflight: OPTIONS, the
// requested method POST, and only allowed request headers. The caller checks
// the origin first.
func ValidPreflight(r *http.Request) bool {
	return r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") == http.MethodPost && preflightHeadersAllowed(r)
}

// WritePreflight answers a valid preflight from a listed origin with 204.
func WritePreflight(w http.ResponseWriter, origin string) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", origin)
	h.Set("Access-Control-Allow-Methods", "POST")
	h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Mcp-Protocol-Version, Mcp-Method, Mcp-Name")
	h.Set("Access-Control-Max-Age", "600")
	h.Add("Vary", "Origin")
	w.WriteHeader(http.StatusNoContent)
}

// SetCORS sets the CORS headers of a real answer to a listed origin. The
// caller sets them before the handler runs, so a 401 and a 403 carry them
// too. No answer carries Access-Control-Allow-Credentials.
func SetCORS(h http.Header, origin string) {
	h.Set("Access-Control-Allow-Origin", origin)
	h.Set("Access-Control-Expose-Headers", "WWW-Authenticate")
	h.Add("Vary", "Origin")
}
