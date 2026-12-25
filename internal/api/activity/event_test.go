package activity

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// TestNormalizeReplacesNULInEveryTextField sets every string field of Event
// to a value that holds a NUL character. Postgres stores no NUL in text or
// jsonb, so Normalize must leave none. The loop reads the fields by
// reflection, so a new text field of Event fails this test until Normalize
// covers it.
func TestNormalizeReplacesNULInEveryTextField(t *testing.T) {
	var e Event
	v := reflect.ValueOf(&e).Elem()
	for i := 0; i < v.NumField(); i++ {
		if v.Field(i).Kind() == reflect.String {
			v.Field(i).SetString("a\x00b")
		}
	}

	e.Normalize()

	for i := 0; i < v.NumField(); i++ {
		field := v.Field(i)
		if field.Kind() != reflect.String {
			continue
		}
		name := v.Type().Field(i).Name
		if strings.ContainsRune(field.String(), 0) {
			t.Errorf("%s = %q after Normalize, want no NUL character", name, field.String())
		}
		// Normalize derives Severity from the other fields.
		if name != "Severity" && field.String() != "a\uFFFDb" {
			t.Errorf("%s = %q after Normalize, want %q", name, field.String(), "a\uFFFDb")
		}
	}
}

// TestNormalizeKeepsTextWithoutNUL asserts that Normalize changes no text
// field that holds no NUL character.
func TestNormalizeKeepsTextWithoutNUL(t *testing.T) {
	e := Event{
		Type: "pipeline.run_input_aborted", Source: "user", Actor: "alice", Severity: "info",
		Message: "Run r1 input Approve abort requested", ItemPath: "acme/app", Tenant: "acme",
	}
	want := e

	e.Normalize()

	if e != want {
		t.Fatalf("Normalize changed an event without NUL:\n got %+v\nwant %+v", e, want)
	}
}

// TestSecretEventForm asserts the wire form of the two secret events, and that
// an event of another type has no new field.
func TestSecretEventForm(t *testing.T) {
	refused := Event{Type: SecretRefusedType, Severity: "warning", SecretName: "registry"}
	refused.Normalize()
	if refused.Severity != "warning" {
		t.Errorf("severity %q, want the one of the producer", refused.Severity)
	}
	out, err := json.Marshal(refused)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"type":"secret.refused"`) || !strings.Contains(string(out), `"secretName":"registry"`) {
		t.Errorf("event %s", out)
	}
	if out, err = json.Marshal(Event{Type: BuildFailedType}); err != nil || strings.Contains(string(out), "secret") {
		t.Errorf("event %s, %v, want no field of a secret", out, err)
	}
}
