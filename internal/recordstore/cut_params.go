package recordstore

import (
	"encoding/json"
	"unicode/utf16"
)

// CutParamLength is the length of a cut parameter value, in UTF-16 code
// units. The plugin sends a long value whole while the values of the run fit
// in its byte bound, and cuts the value to this length when they do not. The
// two constants must stay equal (CUT_PARAM_LENGTH in VarroaRunRecorder.java).
const CutParamLength = 512

// RerunRefusalCutParameter is the reason a run with a cut parameter value
// starts no second build from its stored parameters.
const RerunRefusalCutParameter = "cut-parameter"

// ShortParamValue returns the start of a parameter value, at most
// CutParamLength UTF-16 code units, and never splits a character. The second
// result reports whether the value has at least that length, so the build can
// have a longer value than the first result.
func ShortParamValue(v string) (string, bool) {
	units := 0
	for i, r := range v {
		units += utf16.RuneLen(r)
		if units > CutParamLength {
			return v[:i], true
		}
	}
	return v, units == CutParamLength
}

// isCutParamValue reports whether a stored value can be a cut one. The record
// holds no other mark. A full value of exactly this length reads as cut too.
func isCutParamValue(v string) bool {
	short, cut := ShortParamValue(v)
	return cut && short == v
}

// shortRehydrationParams cuts each value of a stored parameter object to
// CutParamLength. One records reply holds the runs of up to 32 jobs in one
// bus message, and a rehydrated build only shows its parameters. It answers
// raw unchanged when no value is longer, or when raw does not decode.
func shortRehydrationParams(raw json.RawMessage) json.RawMessage {
	var values map[string]string
	if len(raw) == 0 || json.Unmarshal(raw, &values) != nil {
		return raw
	}
	changed := false
	for name, v := range values {
		if short, _ := ShortParamValue(v); short != v {
			values[name] = short
			changed = true
		}
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(values)
	if err != nil {
		return raw
	}
	return out
}
