package controller

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/controller/runners"
)

// TestDesiredStateGolden pins the bytes of a desired state with the secrets
// engine off. With the engine on, a cell gets one more field, and no hash
// changes.
func TestDesiredStateGolden(t *testing.T) {
	want, err := os.ReadFile("testdata/desired-state.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	render := func(on, cell bool) (raw []byte, hash string) {
		t.Helper()
		rec := newTestReconciler(newTestClient())
		if on {
			rec.SetSecretsState(&SecretsStateSender{}, nil)
		}
		cr := testCell(v1alpha1.ControllerPhaseConnected)
		if !cell {
			cr.Spec.Cell = nil
		}
		cmd, err := rec.buildDesiredStateCommand(cr, &bundle.MaterializedBundle{
			JenkinsYAML: "jenkins:\n  systemMessage: golden\n", ItemsYAML: "items: []\n",
		}, runners.RunnerContribution{})
		if err != nil {
			t.Fatal(err)
		}
		// The id is the time of the build.
		cmd.CommandId = "1"
		raw, err = json.Marshal(cmd)
		if err != nil {
			t.Fatal(err)
		}
		return raw, cmd.DesiredStateHash
	}
	off, offHash := render(false, true)
	if !bytes.Equal(off, bytes.TrimSpace(want)) {
		t.Errorf("the desired state of a cell changed:\n%s\nwant\n%s", off, want)
	}
	on, onHash := render(true, true)
	if onHash != offHash {
		t.Error("the field secrets_engine changes the hash")
	}
	var fields map[string]any
	if err := json.Unmarshal(on, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["secrets_engine"] != true {
		t.Errorf("secrets_engine = %v, want true", fields["secrets_engine"])
	}
	delete(fields, "secrets_engine")
	var plain map[string]any
	if err := json.Unmarshal(off, &plain); err != nil {
		t.Fatal(err)
	}
	if len(fields) != len(plain) {
		t.Errorf("the engine adds %d fields, want only secrets_engine", len(fields)-len(plain))
	}
	a, _ := render(true, false)
	b, _ := render(false, false)
	if !bytes.Equal(a, b) {
		t.Error("the engine changes the desired state of a controller that is not a cell")
	}
}
