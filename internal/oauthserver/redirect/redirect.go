// Package redirect holds the one redirect URI rule of every OAuth client
// kind. It imports no other package of internal/oauthserver, so the server
// and the metadata document fetcher both import it.
package redirect

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// maxURILen is the longest redirect URI, in bytes.
const maxURILen = 2048

// Check refuses a redirect URI that no client may register: more than 2048
// bytes, a scheme that is not lower case as written, a parse error, a
// fragment, userinfo, a port outside 1 to 65535, http to a host that is not a
// loopback host, https with no host, and a scheme that is not https, http, or
// one of extraSchemes. An entry of extraSchemes may hold upper case. A host
// holds only ASCII letters, digits, hyphens, and dots, or is an IP literal with no zone,
// because the consent page shows the host to the user as written.
func Check(uri string, extraSchemes []string) error {
	if len(uri) > maxURILen {
		return fmt.Errorf("redirect URI longer than %d bytes", maxURILen)
	}
	if upperScheme(uri) {
		return errors.New("redirect URI scheme must be lower case")
	}
	u, err := url.Parse(uri)
	if err != nil {
		return fmt.Errorf("redirect URI: %w", err)
	}
	if !validPort(u) {
		return errors.New("redirect URI port is not in 1 to 65535")
	}
	if h := u.Hostname(); h != "" && !asciiHost(h) {
		return errors.New("redirect URI host must hold only ASCII letters, digits, hyphens, and dots")
	}
	if u.Fragment != "" || strings.Contains(uri, "#") {
		return errors.New("redirect URI holds a fragment")
	}
	if u.User != nil {
		return errors.New("redirect URI holds userinfo")
	}
	switch u.Scheme {
	case "https":
		if u.Hostname() == "" {
			return errors.New("https redirect URI has no host")
		}
		return nil
	case "http":
		if !loopbackHost(u) {
			return errors.New("http redirect URI must name 127.0.0.1, ::1, or localhost")
		}
		return nil
	}
	for _, s := range extraSchemes {
		if u.Scheme != "" && strings.EqualFold(s, u.Scheme) {
			return nil
		}
	}
	return fmt.Errorf("redirect URI scheme %q is not allowed", u.Scheme)
}

// Match finds the registered redirect URI that a requested one selects. A
// registered http URI on a loopback host matches the same scheme, host, path,
// and query with any port, and gives the requested URI. Each other
// registered URI matches only itself, byte for byte.
func Match(requested string, registered []string) (string, bool) {
	if upperScheme(requested) {
		return "", false
	}
	for _, r := range registered {
		if Loopback(r) {
			if loopbackMatch(requested, r) {
				return requested, true
			}
			continue
		}
		if requested == r {
			return r, true
		}
	}
	return "", false
}

// Loopback reports whether uri is http on 127.0.0.1, [::1], or localhost.
func Loopback(uri string) bool {
	u, err := url.Parse(uri)
	return err == nil && u.Scheme == "http" && loopbackHost(u)
}

// upperScheme reports whether the scheme part of uri, the text before the
// first colon, holds an upper-case letter.
func upperScheme(uri string) bool {
	i := strings.Index(uri, ":")
	return i > 0 && uri[:i] != strings.ToLower(uri[:i])
}

// asciiHost reports whether h is an IP literal with no zone or a name of ASCII letters, digits, hyphens, and dots.
func asciiHost(h string) bool {
	if a, err := netip.ParseAddr(h); err == nil {
		return a.Zone() == ""
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '.':
		default:
			return false
		}
	}
	return true
}

// validPort reports whether the port of u is absent or in 1 to 65535.
func validPort(u *url.URL) bool {
	p := u.Port()
	if p == "" {
		return true
	}
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535
}

func loopbackHost(u *url.URL) bool {
	switch strings.ToLower(u.Hostname()) {
	case "127.0.0.1", "::1", "localhost":
		return true
	}
	return false
}

// loopbackMatch compares the scheme, the host, the path, and the query of
// two URIs as written, and ignores the port.
func loopbackMatch(requested, registered string) bool {
	q, err := url.Parse(requested)
	if err != nil || q.User != nil || q.Fragment != "" || strings.Contains(requested, "#") || !validPort(q) {
		return false
	}
	r, err := url.Parse(registered)
	if err != nil {
		return false
	}
	return q.Scheme == r.Scheme && q.Hostname() == r.Hostname() &&
		q.EscapedPath() == r.EscapedPath() && q.RawQuery == r.RawQuery && q.ForceQuery == r.ForceQuery
}
