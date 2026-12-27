package sandboxapi

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"
)

// TestStartRequestFields pins the fields of a start request, so a new field
// that can carry a credential needs a change of this list.
func TestStartRequestFields(t *testing.T) {
	t.Parallel()

	fields := func(v any) []string {
		var out []string
		for f := range reflect.TypeOf(v).Fields() {
			out = append(out, f.Name)
		}
		return out
	}
	for _, tc := range []struct {
		value any
		want  []string
	}{
		{StartRequest{}, []string{"Tenant", "TenantUID", "RunID", "Image", "Command", "Env", "Workspace", "Reach", "CPUMillis", "MemoryBytes", "Deadline", "Fork"}},
		{Workspace{}, []string{"Repository", "Ref", "Commit"}},
		{Reach{}, []string{"Host", "Port", "Scheme", "Passthrough", "AllowForks", "SecretName", "Declaration", "Header", "Prefix"}},
	} {
		if got := fields(tc.value); !slices.Equal(got, tc.want) {
			t.Errorf("%T fields = %v, want %v", tc.value, got, tc.want)
		}
	}
}

// TestStartRequestRoundTrip checks that the JSON form keeps each field.
func TestStartRequestRoundTrip(t *testing.T) {
	t.Parallel()

	in := StartRequest{
		Tenant: "payments", TenantUID: "uid-1", RunID: "run-1", Image: "registry.invalid/a", Command: []string{"a"},
		Env:       map[string]string{"MODE": "fast"},
		Workspace: &Workspace{Repository: "https://forge.test/a/b", Ref: "main", Commit: "c1"},
		Reach: []Reach{{
			Host: "api.test", Port: 8443, Scheme: "https", Passthrough: true, AllowForks: true,
			SecretName: "model", Declaration: "engine-model", Header: "Authorization", Prefix: "Bearer ",
		}},
		CPUMillis: 1000, MemoryBytes: 1 << 30, Deadline: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Fork: true,
	}
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out StartRequest
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("round trip = %+v, want %+v", out, in)
	}
}
