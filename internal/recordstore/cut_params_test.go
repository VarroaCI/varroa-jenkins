package recordstore

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestShortParamValue(t *testing.T) {
	t.Parallel()

	x := func(n int) string { return strings.Repeat("x", n) }
	for _, tc := range []struct {
		name, value, want string
		cut               bool
	}{
		{"empty", "", "", false},
		{"below the length", x(511), x(511), false},
		{"at the length", x(512), x(512), true},
		{"above the length", x(513), x(512), true},
		{"a character of three bytes counts one unit", strings.Repeat("€", 511), strings.Repeat("€", 511), false},
		{"a character of two units is not split", x(511) + "😀", x(511), true},
	} {
		if got, cut := ShortParamValue(tc.value); got != tc.want || cut != tc.cut {
			t.Errorf("%s: ShortParamValue = %d bytes, %v; want %d bytes, %v", tc.name, len(got), cut, len(tc.want), tc.cut)
		}
	}
}

func TestShortRehydrationParams(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{``, `null`, `{"BRANCH": "main"}`, `{"BRANCH":`} {
		if got := shortRehydrationParams(json.RawMessage(raw)); string(got) != raw {
			t.Errorf("shortRehydrationParams(%s) = %s, want no change", raw, got)
		}
	}
	got := shortRehydrationParams(json.RawMessage(`{"BRANCH":"main","CONFIG":"` + strings.Repeat("x", 5000) + `"}`))
	var values map[string]string
	if err := json.Unmarshal(got, &values); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if values["BRANCH"] != "main" || values["CONFIG"] != strings.Repeat("x", CutParamLength) {
		t.Errorf("values = %v, want BRANCH whole and CONFIG cut", values)
	}
}

// TestCutParamLengthMatchesThePlugin asserts that the plugin cuts a value to
// the length this package reads as cut. A difference would let a cut value
// start a build.
func TestCutParamLengthMatchesThePlugin(t *testing.T) {
	t.Parallel()

	const source = "../../plugin/src/main/java/org/jenkinsci/plugins/varroamiteauth/VarroaRunRecorder.java"
	raw, err := os.ReadFile(source)
	if err != nil {
		t.Fatalf("read the plugin source: %v", err)
	}
	if want := "int CUT_PARAM_LENGTH = " + strconv.Itoa(CutParamLength) + ";"; !strings.Contains(string(raw), want) {
		t.Fatalf("%s does not hold %q", source, want)
	}
}
