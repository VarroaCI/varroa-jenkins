package auth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
)

type contextKey string

const claimsKey contextKey = "oidc-claims"

// APIKeyVerifier validates vk_ API key tokens and returns Claims.
type APIKeyVerifier interface {
	Verify(ctx context.Context, token string) (*Claims, error)
	// CheckKey reads the key with prefix again for an open event stream. It
	// proves no secret, so only a prefix that Verify accepted reaches it.
	CheckKey(ctx context.Context, prefix string) (*Claims, error)
}

// AuthMiddleware returns an HTTP middleware that validates tokens on /api/ routes.
// Session JWTs and vk_ API keys are accepted only via the Authorization header or the
// httpOnly cookie — never a query parameter. SSE routes (which EventSource cannot send
// headers to) additionally accept a short-lived, single-purpose stream ticket via
// ?ticket=, verified by tv against the route's canonical scope.
//

// jsonError writes the uniform 401 {"error": msg} envelope (N1) with the
// correct content type; http.Error would ship text/plain.
func jsonError(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"error":"` + msg + `"}`))
}

// OAuthVerifier verifies an OAuth access token.
type OAuthVerifier interface {
	Verify(ctx context.Context, token string) (*Claims, Credential, error)
}

// MiddlewareConfig holds the verifiers of AuthMiddlewareWith.
type MiddlewareConfig struct {
	Provider            Provider
	KeyVerifier         APIKeyVerifier
	TicketVerifier      *TicketVerifier
	ScheduleVerifier    ScheduleVerifier
	TenantAgentVerifier TenantAgentVerifier
	// AgentTaskVerifier checks the session token of an agent task run. An error
	// that wraps ErrUnavailable is 503.
	AgentTaskVerifier   TenantAgentVerifier
	OAuthVerifier       OAuthVerifier
	OAuthEnabled        bool
	ResourceMetadataURL string
}

//nolint:revive // AuthMiddleware is the canonical name, stutter is acceptable
func AuthMiddleware(p Provider, kv APIKeyVerifier, tv *TicketVerifier, sv ScheduleVerifier, av TenantAgentVerifier, next http.Handler, logger *slog.Logger) http.Handler {
	return AuthMiddlewareWith(MiddlewareConfig{Provider: p, KeyVerifier: kv, TicketVerifier: tv, ScheduleVerifier: sv, TenantAgentVerifier: av}, next, logger)
}

// identityKeyPaths holds the two documents that a secrets engine reads with no
// credential: the issuer and the public keys. The match is exact, so no other
// path below /api/v1/identity/ is public. It uses the escaped path, which the
// router matches too: a decoded %2F would name another route there. With the
// feature off, the BFF has no such route, and both answer 404.
var identityKeyPaths = map[string]bool{
	"/api/v1/identity/.well-known/openid-configuration": true,
	"/api/v1/identity/jwks.json":                        true,
}

const mcpPath = "/api/v1/mcp"

// oauthPrefix holds the OAuth routes of the MCP endpoint.
const oauthPrefix = "/api/v1/oauth/"

// The classes of a path below oauthPrefix.
const (
	oauthChecked  = iota // the normal check
	oauthPass            // no credential; the route needs none, or OAuth is off
	oauthOptional        // an optional session
)

// oauthRoute classifies a path below oauthPrefix. With OAuth off the BFF
// mounts no OAuth route, so each path passes to a 404. With OAuth on, the
// authorize route and its one-segment callback read an optional session,
// the token, register, and revoke routes need no credential, and each other
// path gets the normal check.
func oauthRoute(enabled bool, path string) int {
	if !enabled {
		return oauthPass
	}
	rest := strings.TrimPrefix(path, oauthPrefix)
	switch rest {
	case "token", "register", "revoke":
		return oauthPass
	case "authorize":
		return oauthOptional
	}
	if cb, ok := strings.CutPrefix(rest, "authorize/"); ok && cb != "" && !strings.Contains(cb, "/") {
		return oauthOptional
	}
	return oauthChecked
}

var jwtShape = regexp.MustCompile(`^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*$`)

func bearerToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return h[7:]
	}
	return ""
}

func keyPrefix(token string) string {
	body := strings.TrimPrefix(token, "vk_")
	prefix, _, _ := strings.Cut(body, ".")
	return prefix
}

// The error descriptions of the MCP challenge.
const (
	challengeInvalid = "The access token is not valid."
	challengeJWT     = "Use an OAuth access token or an API key."
)

// mcpUnauthorized writes a 401 of the MCP endpoint. With OAuth on, it first
// sets the challenge: an empty description gives the challenge with no
// error, which a request with no bearer token gets. With OAuth off, it sets
// no challenge.
func mcpUnauthorized(cfg MiddlewareConfig, w http.ResponseWriter, msg, description string) {
	if cfg.OAuthEnabled {
		v := "Bearer "
		if description != "" {
			v += `error="invalid_token", error_description="` + description + `", `
		}
		v += `resource_metadata="` + cfg.ResourceMetadataURL + `", scope="mcp:write"`
		w.Header().Set("WWW-Authenticate", v)
	}
	jsonError(w, msg)
}

// storeUnavailable writes the 503 of a verifier that cannot read its store.
func storeUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "2")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte(`{"error":"authorization store unavailable"}`))
}

// serveAgentTask answers a request with the session token of an agent task run.
// It returns false for each other token and writes nothing then. A nil verifier
// matches no token. A store that is down is 503, because a 401 tells the
// sandbox that its run ended.
func serveAgentTask(v TenantAgentVerifier, w http.ResponseWriter, r *http.Request, tok string, next http.Handler, logger *slog.Logger, refuse func()) bool {
	if v == nil {
		return false
	}
	claims, sid, matched, err := v.Verify(r, tok)
	switch {
	case !matched:
		return false
	case errors.Is(err, ErrUnavailable):
		logger.Warn("agent task token verification unavailable", "error", err)
		storeUnavailable(w)
	case err != nil:
		logger.Warn("agent task token verification failed", "error", err)
		refuse()
	default:
		ctx := context.WithValue(r.Context(), claimsKey, claims)
		ctx = ContextWithAgentSession(ctx, sid)
		ctx = ContextWithCredential(ctx, Credential{Kind: CredentialAgentTask})
		next.ServeHTTP(w, r.WithContext(ctx))
	}
	return true
}

func serveMCP(cfg MiddlewareConfig, w http.ResponseWriter, r *http.Request, next http.Handler, logger *slog.Logger) {
	tok := bearerToken(r)
	ctx := r.Context()
	switch {
	case tok == "":
		mcpUnauthorized(cfg, w, "not authenticated", "")
		return
	case strings.HasPrefix(tok, "vk_"):
		if cfg.KeyVerifier == nil {
			mcpUnauthorized(cfg, w, "invalid token", challengeInvalid)
			return
		}
		claims, err := cfg.KeyVerifier.Verify(ctx, tok)
		if err != nil || ReservedSubject(claims) {
			logger.Warn("api key verification failed", "error", err)
			mcpUnauthorized(cfg, w, "invalid token", challengeInvalid)
			return
		}
		ctx = context.WithValue(ctx, claimsKey, claims)
		ctx = ContextWithCredential(ctx, Credential{Kind: CredentialAPIKey, KeyPrefix: keyPrefix(tok)})
	case strings.HasPrefix(tok, "vma_"):
		if cfg.OAuthVerifier == nil || !cfg.OAuthEnabled {
			mcpUnauthorized(cfg, w, "invalid token", challengeInvalid)
			return
		}
		claims, cred, err := cfg.OAuthVerifier.Verify(ctx, tok)
		if errors.Is(err, ErrUnavailable) {
			logger.Warn("oauth token verification unavailable", "error", err)
			storeUnavailable(w)
			return
		}
		if err != nil || ReservedSubject(claims) {
			mcpUnauthorized(cfg, w, "invalid token", challengeInvalid)
			return
		}
		ctx = context.WithValue(ctx, claimsKey, claims)
		ctx = ContextWithCredential(ctx, cred)
	default:
		if serveAgentTask(cfg.AgentTaskVerifier, w, r, tok, next, logger, func() {
			mcpUnauthorized(cfg, w, "invalid token", challengeInvalid)
		}) {
			return
		}
		if cfg.TenantAgentVerifier != nil {
			if aClaims, sid, matched, verr := cfg.TenantAgentVerifier.Verify(r, tok); matched {
				if verr != nil {
					mcpUnauthorized(cfg, w, "invalid token", challengeInvalid)
					return
				}
				ctx = context.WithValue(ctx, claimsKey, aClaims)
				ctx = ContextWithAgentSession(ctx, sid)
				ctx = ContextWithCredential(ctx, Credential{Kind: CredentialTenantAgent})
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
		}
		if jwtShape.MatchString(tok) {
			mcpUnauthorized(cfg, w, "credential not accepted on the MCP endpoint", challengeJWT)
			return
		}
		mcpUnauthorized(cfg, w, "invalid token", challengeInvalid)
		return
	}
	next.ServeHTTP(w, r.WithContext(ctx))
}

// AuthMiddlewareWith returns the HTTP middleware that validates tokens on
// /api/ routes with the verifiers of cfg.
//
//nolint:revive // the name pairs with AuthMiddleware
func AuthMiddlewareWith(cfg MiddlewareConfig, next http.Handler, logger *slog.Logger) http.Handler {
	p, kv, tv, sv, av := cfg.Provider, cfg.KeyVerifier, cfg.TicketVerifier, cfg.ScheduleVerifier, cfg.TenantAgentVerifier
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only require auth for /api/ routes.
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == mcpPath {
			serveMCP(cfg, w, r, next, logger)
			return
		}

		// Unauthenticated endpoints — no token required.
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/login" {
			next.ServeHTTP(w, r)
			return
		}
		// The Jenkins realm sign-in entry runs with or without a session. A
		// valid session adds its claims. A missing or refused token adds
		// none and never answers 401.
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/login" {
			next.ServeHTTP(w, r.WithContext(optionalSession(r, p)))
			return
		}
		if r.URL.Path == "/api/v1/auth-config" {
			next.ServeHTTP(w, r)
			return
		}
		// OpenAPI spec and docs pages: GET is unauthenticated (the spec is public in
		// the git repo and the docs page must load before login). Non-GET methods
		// fall through to the normal 401.
		if r.Method == http.MethodGet && (r.URL.Path == "/api/v1/openapi.json" ||
			r.URL.Path == "/api/v1/docs" || strings.HasPrefix(r.URL.Path, "/api/v1/docs/")) {
			next.ServeHTTP(w, r)
			return
		}

		if r.Method == http.MethodGet && identityKeyPaths[r.URL.EscapedPath()] {
			next.ServeHTTP(w, r)
			return
		}

		// OIDC auth endpoints: unauthenticated GET access.
		if r.Method == http.MethodGet && (r.URL.Path == "/api/v1/auth/login" || r.URL.Path == "/api/v1/callback") {
			next.ServeHTTP(w, r)
			return
		}

		if strings.HasPrefix(r.URL.Path, oauthPrefix) {
			switch oauthRoute(cfg.OAuthEnabled, r.URL.Path) {
			case oauthPass:
				next.ServeHTTP(w, r)
				return
			case oauthOptional:
				// The wrapper answers 405 for another method, so only GET
				// reads a session.
				if r.Method == http.MethodGet {
					r = r.WithContext(optionalSession(r, p))
				}
				next.ServeHTTP(w, r)
				return
			}
		}

		if strings.HasPrefix(bearerToken(r), "vma_") {
			jsonError(w, "invalid token")
			return
		}

		// SSE routes: a stream ticket in the query is the header-less auth path for
		// EventSource. It is scoped to exactly this stream and carries the caller's
		// identity. A full session token in the query is never accepted.
		if scope := sseScope(r.URL.Path); scope != "" && tv != nil {
			if ticket := r.URL.Query().Get("ticket"); ticket != "" {
				claims, err := tv.Verify(r.Context(), ticket, scope)
				if err != nil {
					logger.Warn("stream ticket verification failed", "error", err, "scope", scope)
					jsonError(w, "invalid stream ticket")
					return
				}
				if ReservedSubject(claims) {
					jsonError(w, "reserved subject")
					return
				}
				// A ticket holds the groups of its mint. Check its credential
				// again, so a deleted account or a revoked key opens no stream.
				check := streamCheck(p, kv, claims)
				if check != nil {
					claims, err = check(r.Context())
					if err != nil {
						logger.Warn("stream ticket credential check failed", "error", err, "scope", scope)
						jsonError(w, "invalid stream ticket")
						return
					}
				}
				ctx, cancel := watchStream(r.Context(), check, claims, logger)
				defer cancel()
				ctx = context.WithValue(ctx, claimsKey, claims)
				ctx = ContextWithCredential(ctx, Credential{Kind: CredentialTicket})
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
		}

		token := extractToken(r)
		if token == "" {
			jsonError(w, "not authenticated")
			return
		}

		var claims *Claims
		cred := Credential{Kind: CredentialSession}

		// Route vk_ API keys to the key verifier, JWT tokens to the provider.
		if strings.HasPrefix(token, "vk_") && kv != nil {
			var err error
			claims, err = kv.Verify(r.Context(), token)
			if err != nil {
				logger.Warn("api key verification failed", "error", err)
				jsonError(w, "invalid token")
				return
			}
			cred = Credential{Kind: CredentialAPIKey, KeyPrefix: keyPrefix(token)}
		} else {
			// Check for a BroodSchedule-triggered token before falling through
			// to the provider. The schedule verifier disambiguates on the aud
			// claim, so this is safe even when using local auth mode (same kid).
			if sv != nil {
				if sClaims, matched, verr := sv.Verify(r.Context(), token); matched {
					if verr != nil {
						logger.Warn("schedule token verification failed", "error", verr)
						jsonError(w, "invalid schedule token")
						return
					}
					if ReservedSubject(sClaims) {
						jsonError(w, "reserved subject")
						return
					}
					ctx := context.WithValue(r.Context(), claimsKey, sClaims)
					ctx = ContextWithCredential(ctx, Credential{Kind: CredentialSchedule})
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
			}
			if serveAgentTask(cfg.AgentTaskVerifier, w, r, token, next, logger, func() { jsonError(w, "invalid token") }) {
				return
			}
			// A Tenant agent token names its session. The verifier checks the
			// audience first, so a token of another kind falls through.
			if av != nil {
				if aClaims, sid, matched, verr := av.Verify(r, token); matched {
					if verr != nil {
						logger.Warn("tenant agent token verification failed", "error", verr)
						jsonError(w, "invalid tenant agent token")
						return
					}
					ctx := context.WithValue(r.Context(), claimsKey, aClaims)
					ctx = ContextWithAgentSession(ctx, sid)
					ctx = ContextWithCredential(ctx, Credential{Kind: CredentialTenantAgent})
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
			}
			var err error
			claims, err = p.Verify(r.Context(), token)
			if err != nil {
				logger.Warn("token validation failed", "error", err)
				jsonError(w, "invalid token")
				return
			}
		}

		if ReservedSubject(claims) {
			jsonError(w, "reserved subject")
			return
		}
		ctx := r.Context()
		if sseScope(r.URL.Path) != "" {
			// An event stream outlives the request check. Close it when its
			// credential fails a later check.
			var cancel context.CancelFunc
			ctx, cancel = watchStream(ctx, streamCheck(p, kv, claims), claims, logger)
			defer cancel()
		}
		ctx = context.WithValue(ctx, claimsKey, claims)
		ctx = ContextWithCredential(ctx, cred)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// sseScope returns the canonical stream scope for an SSE route, or "" if the path is
// not a server-sent-events route. Scopes:
//   - "brood", "activity"
//   - "controller:{cluster}/{ns}/{name}" for events, logs, and mite/stream
//   - "broodop:{ns}/{name}", "run:{run_id}"
//   - "pipelines-runs", "pipelines:{tenant}"
//   - "assistant:{session}"
//
// A stream ticket is bound to one scope, so a ticket minted for one stream cannot open
// another. Every event stream route must map to a scope here, because the credential
// watch of an open stream keys on it.
func sseScope(path string) string {
	p := strings.TrimPrefix(path, "/api/v1")
	switch p {
	case "/activity/stream":
		return "activity"
	case "/stream/brood":
		return "brood"
	}
	if strings.HasPrefix(p, "/assistant/sessions/") {
		segs := strings.Split(strings.TrimPrefix(p, "/assistant/sessions/"), "/")
		if len(segs) == 2 && segs[1] == "events" && segs[0] != "" {
			return "assistant:" + segs[0]
		}
	}
	if strings.HasPrefix(p, "/clusters/") {
		segs := strings.Split(strings.TrimPrefix(p, "/clusters/"), "/")
		// /clusters/{cluster}/controllers/{ns}/{name}/events|logs|mite/stream
		if len(segs) >= 5 && segs[1] == "controllers" && segs[0] != "" && segs[2] != "" && segs[3] != "" {
			switch strings.Join(segs[4:], "/") {
			case "events", "logs", "mite/stream":
				return "controller:" + segs[0] + "/" + segs[2] + "/" + segs[3]
			}
		}
	}
	if strings.HasPrefix(p, "/brood-operations/") {
		segs := strings.Split(strings.TrimPrefix(p, "/brood-operations/"), "/")
		if len(segs) == 3 && segs[2] == "stream" && segs[0] != "" && segs[1] != "" {
			return "broodop:" + segs[0] + "/" + segs[1]
		}
	}
	if strings.HasPrefix(p, "/runs/") {
		segs := strings.Split(strings.TrimPrefix(p, "/runs/"), "/")
		if len(segs) == 2 && segs[1] == "log" && segs[0] != "" {
			return "run:" + segs[0]
		}
	}
	if p == "/pipelines/runs/stream" {
		return "pipelines-runs"
	}
	if strings.HasPrefix(p, "/pipelines/") {
		segs := strings.Split(strings.TrimPrefix(p, "/pipelines/"), "/")
		// /pipelines/{tenant}/stream. A tenant name holds no "/".
		if len(segs) == 2 && segs[1] == "stream" && segs[0] != "" {
			return "pipelines:" + segs[0]
		}
	}
	return ""
}

// ClaimsFromContext returns the OIDC claims injected by the middleware.
// Returns nil if not authenticated.
func ClaimsFromContext(ctx context.Context) *Claims {
	claims, _ := ctx.Value(claimsKey).(*Claims)
	return claims
}

// ContextWithClaims returns a copy of ctx carrying the given claims, as the
// middleware would inject them. Primarily for handler tests in other packages,
// since the context key is unexported.
func ContextWithClaims(ctx context.Context, claims *Claims) context.Context {
	return context.WithValue(ctx, claimsKey, claims)
}

// optionalSession answers the request context with the claims of a valid
// session token. It answers the unchanged context for a missing token, an
// API key, a refused token, or a reserved subject.
func optionalSession(r *http.Request, p Provider) context.Context {
	ctx := r.Context()
	token := extractToken(r)
	if p == nil || token == "" || strings.HasPrefix(token, "vk_") || strings.HasPrefix(token, "vma_") {
		return ctx
	}
	claims, err := p.Verify(ctx, token)
	if err != nil || ReservedSubject(claims) {
		return ctx
	}
	ctx = context.WithValue(ctx, claimsKey, claims)
	return ContextWithCredential(ctx, Credential{Kind: CredentialSession})
}

// RequestToken answers the credential that AuthMiddleware reads from r: the
// Authorization bearer value, else the varroa_token cookie.
func RequestToken(r *http.Request) string {
	return extractToken(r)
}

func extractToken(r *http.Request) string {
	// Primary: Authorization Bearer header (programmatic API access).
	if auth := r.Header.Get("Authorization"); auth != "" {
		if strings.HasPrefix(auth, "Bearer ") {
			return auth[7:]
		}
	}
	// Fallback: httpOnly cookie set by OIDC callback (browser requests).
	if cookie, err := r.Cookie("varroa_token"); err == nil && cookie.Value != "" {
		return cookie.Value
	}
	// NOTE: session JWTs / vk_ keys are deliberately NOT read from the query string —
	// that would leak credentials into URLs, logs, and Referer headers. EventSource
	// authenticates via a short-lived stream ticket (?ticket=) handled in AuthMiddleware.
	return ""
}
