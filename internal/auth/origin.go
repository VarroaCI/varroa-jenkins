package auth

import (
	"net/url"
	"strings"
)

// NormalizeOrigin answers the origin form of a configured value.
func NormalizeOrigin(v string) (string, bool) {
	u, err := url.Parse(v)
	if err != nil {
		return "", false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", false
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(v, "#") || u.Opaque != "" {
		return "", false
	}
	if u.Path != "" && u.Path != "/" {
		return "", false
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host), true
}

// OriginHeader answers the origin form of one received Origin value.
func OriginHeader(v string) (string, bool) {
	if v == "null" {
		return "", false
	}
	u, err := url.Parse(v)
	if err != nil || u.Path != "" {
		return "", false
	}
	return NormalizeOrigin(v)
}
