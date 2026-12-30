package provider

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/varroaci/varroa-jenkins/internal/secretredact"
)

// redacted is the only text that a Key prints or encodes.
const redacted = "[redacted]"

// minRedactBytes is the shortest start of a key that Redact removes. A shorter one can
// be a part of ordinary words.
const minRedactBytes = 8

// Key is a provider credential. Every formatter, logger, and encoder prints
// redacted. The bytes leave the Key only through SetHeader.
type Key struct {
	b []byte
}

// NewKey returns a Key that holds a copy of b.
func NewKey(b []byte) Key {
	return Key{b: append([]byte(nil), b...)}
}

// Empty reports whether the key holds no bytes.
func (k Key) Empty() bool { return len(k.b) == 0 }

// Format prints the redacted text for every verb.
func (k Key) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, redacted)
}

// GoString prints the redacted text for %#v.
func (k Key) GoString() string { return redacted }

// String returns the redacted text.
func (k Key) String() string { return redacted }

// LogValue returns the redacted text for slog.
func (k Key) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalJSON encodes the redacted text.
func (k Key) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }

// MarshalText encodes the redacted text.
func (k Key) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// SetHeader sets header name to prefix followed by the key bytes. It does
// nothing for an empty key. Only SetHeader gives the key bytes to a caller.
func (k Key) SetHeader(h http.Header, name, prefix string) {
	if k.Empty() {
		return
	}
	h.Set(name, prefix+string(k.b))
}

// Redact returns text with *** in place of each copy of the key, by the rule of
// secretredact.Values. It also replaces a start of the key at the end of text, because
// a caller can cut an answer inside the key. An adapter passes each text of a provider
// through Redact before the text goes into an error. A start below minRedactBytes and
// an encoded key stay in the text.
func (k Key) Redact(text string) string {
	key := string(k.b)
	text = secretredact.Values(text, key)
	for n := min(len(key)-1, len(text)); n >= minRedactBytes; n-- {
		if head, found := strings.CutSuffix(text, key[:n]); found {
			return head + "***"
		}
	}
	return text
}
