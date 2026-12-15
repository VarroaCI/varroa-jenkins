package oauthserver

import (
	"net/url"
	"regexp"
	"strings"
)

// HTTPSOriginExpr matches an https dashboard origin with an optional port and
// an optional final "/". The chart helper varroa.mcpOAuthEffective holds the
// same bytes, and a test compares them.
const HTTPSOriginExpr = `(?i)^https://[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*(:([1-9][0-9]{0,3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5]))?/?$`

// LoopbackOriginExpr matches an http dashboard origin on a loopback host with
// an optional port and an optional final "/". The chart helper
// varroa.mcpOAuthEffective holds the same bytes, and a test compares them.
const LoopbackOriginExpr = `(?i)^http://(localhost|127\.0\.0\.1|\[::1\])(:([1-9][0-9]{0,3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5]))?/?$`

var (
	httpsOrigin    = regexp.MustCompile(HTTPSOriginExpr)
	loopbackOrigin = regexp.MustCompile(LoopbackOriginExpr)
)

// Reasons that Effective gives for OAuth off.
const (
	reasonDisabled  = "auth.mcp.oauth.enabled is false"
	reasonDashboard = "auth.dashboardUrl must be an https origin, or an http origin on a loopback host"
)

// Effective gives the effective OAuth state. OAuth is on only when enabled is
// true and the whole dashboard URL matches one of the two origin expressions.
// The issuer is the dashboard URL without its final "/". With OAuth off, the
// reason names the value to change.
func Effective(enabled bool, dashboardURL string) (on bool, issuer string, reason string) {
	if !enabled {
		return false, "", reasonDisabled
	}
	if !httpsOrigin.MatchString(dashboardURL) && !loopbackOrigin.MatchString(dashboardURL) {
		return false, "", reasonDashboard
	}
	return true, strings.TrimSuffix(dashboardURL, "/"), ""
}

// CanonicalResource compares a received resource value with the canonical
// resource. The compare ignores the case of the scheme and the host and one
// final "/" of the path, and keeps the port as written. A match gives the
// canonical value, because the library compares the exact string. Each other
// value comes back unchanged with false.
func CanonicalResource(v, canonical string) (string, bool) {
	nv, ok := normResource(v)
	if !ok {
		return v, false
	}
	nc, ok := normResource(canonical)
	if !ok || nv != nc {
		return v, false
	}
	return canonical, true
}

// normResource gives the compare form of a resource URL. A value with a
// query, a fragment, or userinfo has no compare form.
func normResource(x string) (string, bool) {
	if strings.ContainsAny(x, "?#") {
		return "", false
	}
	u, err := url.Parse(x)
	if err != nil || u.Opaque != "" || u.User != nil || u.Host == "" {
		return "", false
	}
	p := strings.TrimSuffix(u.EscapedPath(), "/")
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + p, true
}
