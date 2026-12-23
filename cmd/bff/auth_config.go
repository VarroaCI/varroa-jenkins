package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// errNoAuthProvider stops the BFF when no authentication provider exists.
// Each /api/ route needs the authentication middleware, and the middleware
// needs a provider.
var errNoAuthProvider = errors.New("no authentication provider: each /api/ route needs one")

// The mux patterns of the token doors at the host root. The badge door has the
// pattern api.JobBadgePattern.
const (
	hibernationDoorPattern = "/hibernation/"
	runnerDoorPattern      = "/runners/"
)

// makesSpan reports whether a request that matches the mux pattern gets a
// trace span. The path of a door holds a credential, and a span holds the path.
// The empty pattern is a path that matches no route, such as a badge path with
// one more segment, so it can hold a credential too.
func makesSpan(pattern string) bool {
	switch pattern {
	case "", hibernationDoorPattern, runnerDoorPattern, api.JobBadgePattern:
		return false
	}
	return true
}

// checkAuthConfig gives an error that names the missing setting when the
// auth mode cannot build an authentication provider. The BFF logs the error
// and stops before it serves a route.
func checkAuthConfig(mode, oidcIssuer, bffURL, ldapURL string, localAccounts bool) error {
	switch mode {
	case "oidc":
		if strings.TrimSpace(oidcIssuer) == "" {
			return errors.New("auth-mode oidc needs an OIDC issuer: set --oidc-issuer or VARROA_OIDC_ISSUER (chart value auth.oidc.issuer)")
		}
		if localAccounts && bffURL == "" {
			return errors.New("--local-accounts needs --bff-url or VARROA_BFF_URL (chart value auth.bffUrl)")
		}
	case "local", "ldap":
		if bffURL == "" {
			return fmt.Errorf("auth-mode %s needs --bff-url or VARROA_BFF_URL (chart value auth.bffUrl)", mode)
		}
		if mode == "ldap" && ldapURL == "" {
			return errors.New("auth-mode ldap needs --ldap-url or VARROA_LDAP_URL")
		}
	default:
		return fmt.Errorf("auth-mode %q is not supported: use oidc, local, or ldap", mode)
	}
	return nil
}

// apiHandler wraps mux in the authentication middleware, with the trace
// handler inside it when telemetry is on. It refuses a configuration with no
// provider, so no route is ever served without the middleware.
func apiHandler(mux *http.ServeMux, cfg auth.MiddlewareConfig, telemetryOn bool, logger *slog.Logger) (http.Handler, error) {
	if cfg.Provider == nil {
		return nil, errNoAuthProvider
	}
	var h http.Handler = mux
	if telemetryOn {
		h = otelhttp.NewHandler(mux, "varroa-bff", otelhttp.WithFilter(func(r *http.Request) bool {
			_, pattern := mux.Handler(r)
			return makesSpan(pattern)
		}))
	}
	return auth.AuthMiddlewareWith(cfg, h, logger), nil
}
