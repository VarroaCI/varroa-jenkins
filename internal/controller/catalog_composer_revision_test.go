package controller

import (
	"maps"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// upgrade starts a new operator over the content of an earlier one, which
// recorded no composer revision.
func (p *passBundle) upgrade() {
	p.t.Helper()
	delete(p.tc.configMapData["cb-content"], "composer-revision")
	p.rec = newComposedBundleReconciler(p.tc, p.t)
	p.rec.client = p.writes
}

// TestReconcileComposedBundle_NewComposerRulesReachASteadyBundle pins that a
// bundle with no change takes the variable order of a new operator one time. A
// pass that cannot read an input waits and writes nothing.
func TestReconcileComposedBundle_NewComposerRulesReachASteadyBundle(t *testing.T) {
	p, bare := newGitBundle(t, "")
	p.setV2()
	// setV2 writes a manifest with no variable file, so this commit comes after it.
	work := filepath.Join(filepath.Dir(bare), "work")
	writeFile(t, filepath.Join(work, "bundle.yaml"), "id: test\nversion: \"1\"\napiVersion: \"1\"\njcasc:\n  - jenkins.yaml\nvariables:\n  - vars.yaml\n")
	writeFile(t, filepath.Join(work, "vars.yaml"), "color: git\nsize: git\n")
	gitCmd(t, work, "add", ".")
	gitCmd(t, work, "commit", "-m", "variable file")
	gitCmd(t, work, "push", "origin", "main")
	cb := p.get()
	cb.Generation++
	cb.Spec.Variables = map[string]string{"color": "spec"}
	crdstore.MustSeed(p.tc.store, cb)
	p.checkVersion(p.pass(), "v2")
	// Only the file sets size, so this proves that the compose reads the file.
	const want = "color: spec\nsize: git"
	if got := p.tc.configMapData["cb-content"]["variables.yaml"]; got != want {
		t.Fatalf("variables = %q, want %q", got, want)
	}

	// The earlier operator stored the value of the file, under its own hash.
	p.upgrade()
	data := p.tc.configMapData["cb-content"]
	data["variables.yaml"], data["resolved-hash"] = "color: git\nsize: git", "earlier"
	cb = p.get()
	cb.Status.ResolvedHash = "earlier"
	crdstore.MustSeed(p.tc.store, cb)

	writes, patches := p.writes.writes, p.patches()
	renameFile(t, bare, bare+".away")
	p.pass()
	renameFile(t, bare+".away", bare)
	if p.writes.writes != writes || p.patches() != patches {
		t.Errorf("a pass with an unread input wrote the content %d times and the status %d times", p.writes.writes-writes, p.patches()-patches)
	}

	st := p.pass()
	p.checkVersion(st, "v2")
	if got := p.tc.configMapData["cb-content"]["variables.yaml"]; got != want || st.ResolvedHash == "earlier" {
		t.Errorf("variables = %q, hash = %q, want %q under a new hash", got, st.ResolvedHash, want)
	}
	p.checkSteady(st)
	if got := p.writes.writes - writes; got != 1 {
		t.Errorf("content writes = %d, want 1", got)
	}
}

// TestReconcileComposedBundle_EqualResultOfNewRulesChangesNothing pins that the
// one compose after an upgrade gives a controller no change, and that a restart
// with the same rules writes nothing.
func TestReconcileComposedBundle_EqualResultOfNewRulesChangesNothing(t *testing.T) {
	p := newItemBundle(t)
	content, status := maps.Clone(p.tc.configMapData["cb-content"]), p.get().Status

	p.upgrade()
	st := p.pass()
	if got := p.tc.configMapData["cb-content"]; !maps.Equal(got, content) || got["composer-revision"] == "" {
		t.Errorf("content = %q, want %q with a composer revision", got, content)
	}
	if !reflect.DeepEqual(st, status) {
		t.Errorf("status = %+v, want %+v", st, status)
	}

	writes := p.writes.writes
	p.rec = newComposedBundleReconciler(p.tc, t)
	p.rec.client = p.writes
	p.checkSteady(st)
	if p.writes.writes != writes {
		t.Errorf("a restart with the same rules wrote the content %d times", p.writes.writes-writes)
	}
}
