package main

import (
	"errors"
	"net/url"
	"strings"
)

// The two start errors of --dashboard-url. The BFF logs the text and stops.
var (
	errInvalidDashboardURL  = errors.New("invalid --dashboard-url: must be an absolute origin (scheme://host) without a path; use HTTPS in production")
	errInsecureDashboardURL = errors.New("insecure --dashboard-url: non-HTTPS origin is only allowed for local development (localhost or *.localtest.me)")
)

// validateDashboardURL checks the dashboard origin and gives it without a
// final "/". It accepts each issuer form of the MCP OAuth rule: an https
// origin, and an http origin on 127.0.0.1, ::1, a localhost host, or a
// *.localtest.me host, each with an optional final "/". The compare of the
// host ignores case.
func validateDashboardURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.Opaque != "" {
		return "", errInvalidDashboardURL
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || strings.Contains(raw, "#") || u.User != nil {
		return "", errInvalidDashboardURL
	}
	switch u.Scheme {
	case "https":
	case "http":
		h := strings.ToLower(u.Host)
		hostname := u.Hostname()
		if hostname != "127.0.0.1" && hostname != "::1" &&
			!strings.HasPrefix(h, "localhost") && !strings.HasSuffix(h, ".localtest.me") {
			return "", errInsecureDashboardURL
		}
	default:
		return "", errInvalidDashboardURL
	}
	return strings.TrimSuffix(raw, "/"), nil
}
