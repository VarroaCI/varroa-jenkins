// Package strictjson refuses a JSON object that names one field by more than one
// key. encoding/json matches a key to a struct field under Unicode case folding,
// and a later key that matches can replace the earlier value. A relay that sets
// fields on a decoded map therefore needs this check, because a second spelling of
// a field can replace the value it sets.
package strictjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
)

// The errors hold no key and no value of the input, so a caller can log them and
// answer them to the sender. An error of encoding/json can hold both, so this
// package never wraps one.
var (
	// ErrMalformed means that the input is not valid JSON, or that a value does not
	// fit its field.
	ErrMalformed = errors.New("the input is not valid JSON, or a value does not fit its field")
	// ErrNotObject means that the input is not a JSON object.
	ErrNotObject = errors.New("the input is not a JSON object")
	// ErrAmbiguousKey means that a key folds to a field but is not its exact name,
	// or that the exact name of a field occurs two times.
	ErrAmbiguousKey = errors.New("a field has an inexact or a repeated key")
)

// CheckKeys reads the top-level keys of the object in data. Each key that equals a
// name of fields under case folding must be the exact name, and it must occur one
// time. A key that equals no name passes. The keys of a nested object are not read.
//
// strings.EqualFold uses the folding of encoding/json. TestFoldingMatchesTheDecoder
// holds the two together.
func CheckKeys(data []byte, fields ...string) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	start, err := dec.Token()
	if err != nil {
		return ErrMalformed
	}
	if start != json.Delim('{') {
		return ErrNotObject
	}
	seen := make([]bool, len(fields))
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return ErrMalformed
		}
		key, ok := token.(string)
		if !ok {
			return ErrNotObject
		}
		for i, field := range fields {
			if !strings.EqualFold(key, field) {
				continue
			}
			if key != field || seen[i] {
				return ErrAmbiguousKey
			}
			seen[i] = true
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return ErrMalformed
		}
	}
	if _, err := dec.Token(); err != nil {
		return ErrMalformed
	}
	return nil
}

// Decode decodes the object in data into the struct that v points to, after
// CheckKeys accepts it for each field of the struct. It ignores a key that no field
// has, as json.Unmarshal does. The struct has no embedded field, and no two of its
// field names are equal under case folding.
func Decode(data []byte, v any) error {
	fields, err := fieldNames(v)
	if err != nil {
		return err
	}
	if err := CheckKeys(data, fields...); err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return ErrMalformed
	}
	return nil
}

// fieldNames answers the JSON name of each field of the struct that v points to.
func fieldNames(v any) ([]string, error) {
	t := reflect.TypeOf(v)
	if t == nil || t.Kind() != reflect.Pointer || t.Elem().Kind() != reflect.Struct {
		return nil, errors.New("strictjson: the target is not a pointer to a struct")
	}
	t = t.Elem()
	names := make([]string, 0, t.NumField())
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Anonymous {
			return nil, errors.New("strictjson: the target has an embedded field")
		}
		tag := f.Tag.Get("json")
		if !f.IsExported() || tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name == "" {
			name = f.Name
		}
		names = append(names, name)
	}
	return names, nil
}
