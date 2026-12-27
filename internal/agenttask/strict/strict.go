// Package strict decodes a message or a stored value and refuses each part that this
// version does not know. It imports no other package of Varroa, so each component can
// use it.
package strict

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

// UnknownPartError names a part of a request or of a run that this version does
// not know. A newer version wrote it, so a caller must not act without the part.
// Part is a name and never a value.
type UnknownPartError struct{ Part string }

func (e *UnknownPartError) Error() string { return "the part " + e.Part + " is not known" }

// Decode decodes raw into out and refuses each field that out does not have.
func Decode(raw []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	err := dec.Decode(out)
	if err == nil {
		return nil
	}
	if name, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		return &UnknownPartError{Part: strings.Trim(name, `"`)}
	}
	var wrong *json.UnmarshalTypeError
	if errors.As(err, &wrong) {
		return &UnknownPartError{Part: wrong.Field}
	}
	return &UnknownPartError{Part: "a value"}
}
