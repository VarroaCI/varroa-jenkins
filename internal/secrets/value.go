package secrets

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
)

const redacted = "[redacted]"

var errEncode = errors.New("a secret value has no encoded form")

// Value is one secret value. It prints [redacted], and it refuses each
// encoding. The bytes are inside a function, because fmt prints the unexported
// fields of an outer struct with no call of Format, and it follows a pointer.
type Value struct{ bytes func() []byte }

// NewValue holds a copy of b.
func NewValue(b []byte) Value {
	held := bytes.Clone(b)
	return Value{bytes: func() []byte { return held }}
}

// Reveal returns a copy of the bytes. A test lists each caller.
func (v Value) Reveal() []byte {
	if v.bytes == nil {
		return nil
	}
	return bytes.Clone(v.bytes())
}

// Len returns the number of bytes.
func (v Value) Len() int {
	if v.bytes == nil {
		return 0
	}
	return len(v.bytes())
}

// Format prints [redacted] for each verb.
func (Value) Format(s fmt.State, _ rune) { _, _ = io.WriteString(s, redacted) }

// String returns [redacted].
func (Value) String() string { return redacted }

// LogValue returns [redacted].
func (Value) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalJSON returns an error.
func (Value) MarshalJSON() ([]byte, error) { return nil, errEncode }

// MarshalText returns an error.
func (Value) MarshalText() ([]byte, error) { return nil, errEncode }
