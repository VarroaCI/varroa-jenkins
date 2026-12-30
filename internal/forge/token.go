package forge

import (
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
)

// Token is a forge credential. It has no String method, and every
// formatting path renders it as [redacted].
type Token struct {
	v string
}

// NewToken wraps the credential bytes without the line ends after them. A Secret
// from a file often ends with a line end, which no request header can hold. The
// result can be empty, and a client with an empty token is anonymous, so a caller
// tests Empty. The caller keeps no other copy.
func NewToken(b []byte) Token {
	return Token{v: strings.TrimRight(string(b), "\r\n")}
}

// Empty reports whether the token holds no value.
func (t Token) Empty() bool { return t.v == "" }

// hasPrefix reports whether the token starts with one of the prefixes.
func (t Token) hasPrefix(prefixes ...string) bool {
	return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(t.v, p) })
}

// LogValue renders the token as [redacted] in structured logs.
func (Token) LogValue() slog.Value { return slog.StringValue("[redacted]") }

// Format writes [redacted] for every verb.
func (Token) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "[redacted]") }

// GoString renders the token as [redacted] for %#v.
func (Token) GoString() string { return "forge.Token([redacted])" }

// MarshalJSON renders the token as the JSON string "[redacted]".
func (Token) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }

// MarshalText renders the token as [redacted].
func (Token) MarshalText() ([]byte, error) { return []byte("[redacted]"), nil }

// Reveal returns the raw value. TestRevealCallers pins the callers.
func (t Token) Reveal() string { return t.v }
