package tokenapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// TestReplyPrintsNoToken proves that only the JSON form holds the token.
func TestReplyPrintsNoToken(t *testing.T) {
	const value = "session-value"
	r := Reply{OK: true, SessionToken: value}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("reply", "reply", r, "pointer", &r)
	slog.New(slog.NewTextHandler(&buf, nil)).Info("reply", "reply", r, "pointer", &r)
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
		fmt.Fprintf(&buf, verb, r)
		fmt.Fprintf(&buf, verb, &r)
	}
	if strings.Contains(buf.String(), value) || !strings.Contains(buf.String(), "ok=true") {
		t.Errorf("output = %s", buf.String())
	}
	raw, err := json.Marshal(r)
	if err != nil || !strings.Contains(string(raw), value) {
		t.Errorf("JSON = %s, %v", raw, err)
	}
}
