package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// errNoAuthProvider stops the BFF when no authentication provider exists.
// Each /api/ route needs the authentication middleware, and the middleware
// needs a provider.
var errNoAuthProvider = errors.New("no authentication provider: each /api/ route needs one")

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
func apiHandler(mux http.Handler, cfg auth.MiddlewareConfig, telemetryOn bool, logger *slog.Logger) (http.Handler, error) {
	if cfg.Provider == nil {
		return nil, errNoAuthProvider
	}
	h := mux
	if telemetryOn {
		h = otelhttp.NewHandler(mux, "varroa-bff")
	}
	return auth.AuthMiddlewareWith(cfg, h, logger), nil
}
