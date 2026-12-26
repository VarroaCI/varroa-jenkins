package controller

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// edit stores a new generation of the bundle with these inputs.
func (p *passBundle) edit(inputs ...v1alpha1.ComposedInput) {
	p.t.Helper()
	cb := p.get()
	cb.Generation++
	cb.Spec.Inputs = inputs
	crdstore.MustSeed(p.tc.store, cb)
}

func (p *passBundle) checkFindings(st v1alpha1.ComposedBundleStatus, missing, drifted []string) {
	p.t.Helper()
	if !slices.Equal(st.MissingItems, missing) || !slices.Equal(st.DriftedItems, drifted) {
		p.t.Errorf("missingItems = %q, driftedItems = %q, want %q and %q", st.MissingItems, st.DriftedItems, missing, drifted)
	}
}

func itemInput(name, namespace, pin string) v1alpha1.ComposedInput {
	return v1alpha1.ComposedInput{ItemRef: &v1alpha1.ComposedItemRef{Name: name, Namespace: namespace, PinnedContentHash: pin}}
}

// TestReconcileComposedBundle_ListsMissingAndDriftedItems pins that the two
// status lists follow each change of an item and of the spec, and that they go
// empty again.
func TestReconcileComposedBundle_ListsMissingAndDriftedItems(t *testing.T) {
	p := newItemBundle(t)
	p.checkFindings(p.get().Status, nil, nil)

	p.edit(itemInput("jcasc-1", "", "item-v1"), itemInput("gone", "", ""), itemInput("gone", "other", ""))
	p.setItem("v2")
	st := p.pass()
	if st.Phase != v1alpha1.ComposedBundleInvalid {
		t.Errorf("phase = %s, want Invalid", st.Phase)
	}
	p.checkFindings(st, []string{"gone", "other/gone"}, []string{"jcasc-1"})

	p.edit(itemInput("jcasc-1", "", "item-v1"))
	st = p.pass()
	if st.Phase != v1alpha1.ComposedBundleDrifted {
		t.Errorf("phase = %s, want Drifted", st.Phase)
	}
	p.checkFindings(st, nil, []string{"jcasc-1"})
	if len(st.ObservedRevisions) != 2 {
		t.Errorf("observedRevisions = %v, want the entries of input 0 alone", st.ObservedRevisions)
	}

	p.edit(itemInput("jcasc-1", "", "item-v2"))
	st = p.pass()
	p.checkVersion(st, "v2")
	p.checkFindings(st, nil, nil)
	p.checkSteady(st)

	if err := crdstore.Delete[v1alpha1.CatalogItem](context.Background(), p.tc.store, "jcasc-1", "ns"); err != nil {
		t.Fatal(err)
	}
	p.checkFindings(p.pass(), []string{"jcasc-1"}, nil)
}

// TestReconcileComposedBundle_SteadyBundleGetsItsLists pins that a bundle with
// no change writes absent lists one time.
func TestReconcileComposedBundle_SteadyBundleGetsItsLists(t *testing.T) {
	p := newItemBundle(t)
	if err := crdstore.Delete[v1alpha1.CatalogItem](context.Background(), p.tc.store, "jcasc-1", "ns"); err != nil {
		t.Fatal(err)
	}
	p.pass()
	cb := p.get()
	cb.Status.MissingItems = nil
	crdstore.MustSeed(p.tc.store, cb)
	st := p.pass()
	p.checkFindings(st, []string{"jcasc-1"}, nil)
	if !strings.Contains(strings.Join(st.Errors, " "), "missing items: jcasc-1") || st.ContentRef != "cb-content" {
		t.Errorf("errors = %q, contentRef = %q, want both kept", st.Errors, st.ContentRef)
	}
	p.checkSteady(st)
}

// TestReconcileComposedBundle_ConditionPatchKeepsTheFindings pins that the
// plugin pin check of a controller, which patches only a condition of the
// bundle, removes no finding of the last compose.
func TestReconcileComposedBundle_ConditionPatchKeepsTheFindings(t *testing.T) {
	p := newItemBundle(t)
	p.edit(itemInput("jcasc-1", "", "item-v0"))
	before := p.pass()
	p.checkFindings(before, nil, []string{"jcasc-1"})

	client := newTestClient()
	client.store = p.tc.store
	newTestReconciler(client).clearPluginPinConflict(context.Background(), &v1alpha1.Controller{}, bundleIdentity{Name: "cb", Namespace: "ns"})
	after := p.get().Status
	if len(after.Conditions) != 1 {
		t.Fatalf("conditions = %+v, want the patched one", after.Conditions)
	}
	p.checkFindings(after, nil, []string{"jcasc-1"})
	if len(before.Warnings) == 0 || !slices.Equal(after.Warnings, before.Warnings) || after.Message != before.Message {
		t.Errorf("warnings = %q, message = %q, want %q and %q", after.Warnings, after.Message, before.Warnings, before.Message)
	}
}

// TestReconcileComposedBundle_ChangedInputDropsTheEarlierRevision pins that a
// verdict on a new generation records no revision of the input that was at the
// same index before.
func TestReconcileComposedBundle_ChangedInputDropsTheEarlierRevision(t *testing.T) {
	p, _ := newGitBundle(t, "")
	earlier := p.get()
	git := earlier.Spec.Inputs[0]
	p.edit(v1alpha1.ComposedInput{OCISource: &v1alpha1.OCIBundleSource{Ref: "not a reference"}})
	st := p.pass()
	if st.Phase != v1alpha1.ComposedBundleInvalid || st.ObservedGeneration != p.get().Generation {
		t.Fatalf("phase = %s at generation %d, want a verdict on the new spec: %q", st.Phase, st.ObservedGeneration, st.Warnings)
	}
	if rev, ok := st.ObservedRevisions["0"]; ok {
		t.Errorf("observedRevisions[0] = %q, want no entry", rev)
	}
	if st.ContentRef != "cb-content" || st.ResolvedHash != earlier.Status.ResolvedHash || !strings.Contains(p.tc.configMapData["cb-content"]["jenkins.yaml"], "v1") {
		t.Errorf("contentRef = %q, hash = %q, want the last good content", st.ContentRef, st.ResolvedHash)
	}

	p.edit(git)
	st = p.pass()
	p.checkVersion(st, "v1")
	if st.ObservedRevisions["0"] != earlier.Status.ObservedRevisions["0"] {
		t.Errorf("observedRevisions = %v, want %v", st.ObservedRevisions, earlier.Status.ObservedRevisions)
	}
	p.checkSteady(st)
}

// TestReconcileComposedBundle_FaultOnAChangedInput pins what a fault keeps for a
// new generation. With content, the status stays the one of the earlier
// generation. With no content, the status takes the new generation, so it holds
// no earlier revision.
func TestReconcileComposedBundle_FaultOnAChangedInput(t *testing.T) {
	for name, content := range map[string]bool{"with content": true, "with no content": false} {
		t.Run(name, func(t *testing.T) {
			p, _ := newGitBundle(t, "")
			cb := p.get()
			cb.Status.MissingItems = []string{"earlier"}
			if !content {
				cb.Status.ContentRef = ""
			}
			crdstore.MustSeed(p.tc.store, cb)
			p.setItem("v1")
			p.edit(itemInput("jcasc-1", "", ""))
			p.failComposeRead()
			st := p.pass()
			if !strings.Contains(st.Message, errAPIFault.Error()) {
				t.Fatalf("message = %q, want the fault", st.Message)
			}
			if content {
				if st.ObservedGeneration != cb.Generation || st.ObservedRevisions["0"] != cb.Status.ObservedRevisions["0"] {
					t.Errorf("generation = %d, revisions = %v, want those of the earlier generation", st.ObservedGeneration, st.ObservedRevisions)
				}
				p.checkFindings(st, []string{"earlier"}, nil)
			} else {
				if st.ObservedGeneration != cb.Generation+1 || len(st.ObservedRevisions) != 0 {
					t.Errorf("generation = %d, revisions = %v, want the new generation with none", st.ObservedGeneration, st.ObservedRevisions)
				}
				p.checkFindings(st, nil, nil)
			}
			st = p.pass()
			p.checkVersion(st, "v1")
			p.checkFindings(st, nil, nil)
			if st.ObservedRevisions["0"] != "item-v1" {
				t.Errorf("observedRevisions = %v, want the item", st.ObservedRevisions)
			}
			p.checkSteady(st)
		})
	}
}

// TestReconcileComposedBundle_CountsFollowTheInputs pins that the status counts
// the present inputs after each input goes and after a credential error.
func TestReconcileComposedBundle_CountsFollowTheInputs(t *testing.T) {
	p := newItemBundle(t)
	check := func(st v1alpha1.ComposedBundleStatus, phase v1alpha1.ComposedBundlePhase, inputs int) {
		t.Helper()
		if st.Phase != phase || st.ItemCount != inputs || len(st.InputSummary) != inputs {
			t.Errorf("phase = %s, itemCount = %d, inputSummary = %+v, want %s with %d inputs", st.Phase, st.ItemCount, st.InputSummary, phase, inputs)
		}
	}
	check(p.get().Status, v1alpha1.ComposedBundleReady, 1)
	p.edit()
	check(p.pass(), v1alpha1.ComposedBundleReady, 0)
	p.edit(itemInput("jcasc-1", "", ""), v1alpha1.ComposedInput{GitSource: &v1alpha1.GitBundleSource{
		RepoURL: "https://example.test/config.git", SecretRef: "absent",
	}})
	check(p.pass(), v1alpha1.ComposedBundleInvalid, 2)
}
