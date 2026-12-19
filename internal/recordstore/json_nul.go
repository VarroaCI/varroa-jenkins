package recordstore

import "bytes"

// jsonNULEscape and jsonFFFDEscape are the JSON escapes of a NUL character
// and of U+FFFD. Both have six bytes, so a replacement keeps each offset.
var (
	jsonNULEscape  = []byte(`\u0000`)
	jsonFFFDEscape = []byte(`\ufffd`)
)

// replaceNULEscapes returns data with each \u0000 escape changed to \ufffd.
// Postgres stores no NUL character in text or jsonb, so a build event that
// holds one could never be stored. The activity side replaces the same
// character in activity.Event.Normalize.
//
// In valid JSON, a backslash occurs only in a string, and it always starts
// an escape. The scan therefore reads a backslash and the next byte as one
// pair. The text \\u0000 is an escaped backslash and the letters u0000, so
// it stays as it is. Invalid JSON fails the decode with or without this
// change. The result depends only on data, so a redelivery decodes the same
// event. data comes back unchanged when it holds no NUL escape.
func replaceNULEscapes(data []byte) []byte {
	if !bytes.Contains(data, jsonNULEscape) {
		return data
	}
	out := bytes.Clone(data)
	for i := 0; i < len(out); i++ {
		if out[i] != '\\' {
			continue
		}
		if bytes.HasPrefix(out[i:], jsonNULEscape) {
			copy(out[i:], jsonFFFDEscape)
		}
		// The second byte of a pair never starts an escape.
		i++
	}
	return out
}
