package startreq

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestForgeInputs(t *testing.T) {
	in := ForgeInputs{Forge: "github", Event: EventIssueCommentCreated, Number: 7, Fork: true, Comment: strings.Repeat("a", maxComment-1) + "é"}
	m, err := in.Map()
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"forge", "repository", "event", "number", "head_sha", "head_ref", "base_sha", "base_ref", "sender", "fork", "comment", "delivery"} {
		if _, ok := m[key]; !ok {
			t.Errorf("no key %s", key)
		}
	}
	if len(m) != 12 {
		t.Errorf("keys = %d, want 12", len(m))
	}
	out, err := ReadForgeInputs(m)
	if err != nil || out.Number != 7 || !out.Fork || len(out.Comment) != maxComment-1 || !utf8.ValidString(out.Comment) {
		t.Errorf("read = %d bytes of comment, number %d, fork %v, %v", len(out.Comment), out.Number, out.Fork, err)
	}
	if _, err := ReadForgeInputs(map[string]any{"number": "canary"}); err == nil || strings.Contains(err.Error(), "canary") {
		t.Errorf("a wrong type = %v", err)
	}
}
