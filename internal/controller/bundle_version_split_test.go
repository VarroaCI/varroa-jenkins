package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// writeContent does the first of the two writes of a bundle version: the
// content changes, and the bundle status keeps the earlier hash.
func (s *approvedStart) writeContent(version, message, plugin string) {
	s.t.Helper()
	s.setBundle(message, plugin)
	s.client.configMapData["test-bundle-content"][bundle.ResolvedHashConfigMapKey] = version
}

// writeHash does the second write of a bundle version.
func (s *approvedStart) writeHash(version string) {
	s.t.Helper()
	s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Status.ResolvedHash = version })
}

// checkNoFault fails when a condition reports the wait as a fault.
func (s *approvedStart) checkNoFault() {
	s.t.Helper()
	for _, ctype := range []v1alpha1.ControllerConditionType{v1alpha1.ConditionBundleFailed, v1alpha1.ConditionReconcileBlocked} {
		if s.conditionTrue(ctype) {
			s.t.Errorf("%s is True, but the version is only between its two writes", ctype)
		}
	}
}

// TestReconcile_ContentBeforeItsHashPassesNoRolloutGate pins that a pass
// between the two writes of a bundle version applies nothing, awake and at a
// pod start, and that the gate then holds the version until it opens.
func TestReconcile_ContentBeforeItsHashPassesNoRolloutGate(t *testing.T) {
	for gateName, gate := range rolloutGates {
		for _, phase := range []v1alpha1.ControllerPhase{v1alpha1.ControllerPhaseConnected, v1alpha1.ControllerPhaseProvisioning} {
			t.Run(gateName+"/"+string(phase), func(t *testing.T) {
				s := newRolloutStart(t, v1alpha1.ReconciliationModeAutomatic)
				s.writeContent("version-1", "approved", "")
				s.tick()
				gate.shut(s)
				s.update(func(cr *v1alpha1.Controller) { cr.Status.Phase = phase })
				sends, pods := s.tr.sends, len(s.client.stsSpecs)

				s.writeContent("version-2", "waiting", "waiting-plugin")
				_, err := s.rec.Reconcile(context.Background(), mineRequest)
				if phase == v1alpha1.ControllerPhaseConnected && err != nil {
					t.Fatalf("reconcile: %v", err)
				}
				if phase == v1alpha1.ControllerPhaseProvisioning && !errors.Is(err, errBundleVersionSplit) {
					t.Fatalf("reconcile error = %v, want the wait for the second write", err)
				}
				if s.tr.sends != sends || len(s.client.stsSpecs) != pods {
					t.Errorf("sends = %d, StatefulSet writes = %d, want %d and %d", s.tr.sends, len(s.client.stsSpecs), sends, pods)
				}
				if s.seedMessage() != "approved" || strings.Contains(s.pluginList(), "waiting-plugin") {
					t.Errorf("seed = %q, plugins = %q, want both as before the pass", s.seed(), s.pluginList())
				}
				if st := s.get().Status; st.Phase != phase || st.AppliedBundleHash != "version-1" {
					t.Errorf("phase = %s, appliedBundleHash = %q, want %s on version-1", st.Phase, st.AppliedBundleHash, phase)
				}
				s.checkNoFault()

				s.writeHash("version-2")
				s.toConnected()
				s.checkHeld(gate, sends)

				gate.open(s)
				s.tick()
				s.tr.epoch++
				s.toConnected()
				s.apply()
				s.checkApplied("waiting")
			})
		}
	}
}

// TestApproveRestart_ContentBeforeItsHashSendsNothing pins that an approval
// between the two writes of a bundle version sends nothing and stays open.
func TestApproveRestart_ContentBeforeItsHashSendsNothing(t *testing.T) {
	s := newRolloutStart(t, v1alpha1.ReconciliationModeManual)
	s.writeContent("version-2", "waiting", "")
	s.writeHash("version-2")
	s.tick()
	if s.get().Status.PendingRestart == nil {
		t.Fatal("no change waits for an approval")
	}
	sends := s.tr.sends
	s.writeContent("version-3", "waiting for version-3", "")
	err := s.rec.ApproveRestart(context.Background(), "", "ns", "mine", "reload", "")
	if !errors.Is(err, errBundleVersionSplit) {
		t.Fatalf("approve = %v, want the wait for the second write", err)
	}
	if s.tr.sends != sends || s.get().Status.PendingRestart == nil {
		t.Errorf("sends = %d, want %d, and the change must still wait", s.tr.sends, sends)
	}
}

// TestCheckPluginRollFailed_ContentBeforeItsHashGivesNoVerdict pins that the
// check keeps its last verdict between the two writes of a bundle version.
func TestCheckPluginRollFailed_ContentBeforeItsHashGivesNoVerdict(t *testing.T) {
	s := newRolloutStart(t, v1alpha1.ReconciliationModeAutomatic)
	s.writeContent("version-2", "approved", "")
	cr := s.get()
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type: v1alpha1.ConditionPluginRollFailed, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonPluginRollFailed,
	})
	verdict := func() metav1.ConditionStatus {
		s.rec.checkPluginRollFailed(context.Background(), cr, nil, discardLogger())
		return findCondition(cr.Status.Conditions, v1alpha1.ConditionPluginRollFailed).Status
	}
	if got := verdict(); got != metav1.ConditionTrue {
		t.Errorf("PluginRollFailed = %s between the two writes, want True", got)
	}
	s.writeHash("version-2")
	if got := verdict(); got != metav1.ConditionFalse {
		t.Errorf("PluginRollFailed = %s after the second write, want False", got)
	}
}

// TestReconcileComposedBundle_FailedStatusWriteHealsTheVersion pins that the
// content names its version, and that the pass after a failed status write
// brings both to one version, also when the input went back to the old one.
func TestReconcileComposedBundle_FailedStatusWriteHealsTheVersion(t *testing.T) {
	for name, next := range map[string]string{"the input stays": "v2", "the input goes back": "v1"} {
		t.Run(name, func(t *testing.T) {
			tc := newCatalogTestClient()
			setItem := func(version string) {
				item := jcascItem("jcasc-1", "jenkins:\n  systemMessage: \""+version+"\"\n")
				item.Status.ContentHash = "item-" + version
				tc.seedItem(item)
			}
			crdstore.MustSeed(tc.store, &v1alpha1.ComposedBundle{
				ObjectMeta: metav1.ObjectMeta{Name: "cb", Namespace: "ns"},
				Spec: v1alpha1.ComposedBundleSpec{
					Inputs: []v1alpha1.ComposedInput{{ItemRef: &v1alpha1.ComposedItemRef{Name: "jcasc-1"}}},
				},
			})
			rec := newComposedBundleReconciler(tc, t)
			pass := func() (*v1alpha1.ComposedBundle, map[string]string) {
				t.Helper()
				var cb *v1alpha1.ComposedBundle
				for i := range 2 {
					got, err := crdstore.Get[v1alpha1.ComposedBundle](context.Background(), tc.store, "cb", "ns")
					if err != nil {
						t.Fatalf("get bundle: %v", err)
					}
					if cb = got; i == 0 {
						rec.ReconcileComposedBundle(context.Background(), cb)
					}
				}
				return cb, tc.configMapData["cb-content"]
			}

			setItem("v1")
			cb, data := pass()
			if cb.Status.ResolvedHash == "" || data[bundle.ResolvedHashConfigMapKey] != cb.Status.ResolvedHash {
				t.Fatalf("content hash = %q, status hash = %q, want one hash", data[bundle.ResolvedHashConfigMapKey], cb.Status.ResolvedHash)
			}

			gvr, err := crdstore.GVRFor[v1alpha1.ComposedBundle]()
			if err != nil {
				t.Fatal(err)
			}
			tc.store.FailNext("patchstatus", gvr, errors.New("etcdserver: request timed out"))
			setItem("v2")
			if cb, data = pass(); contentMatchesStatus(cb, data) {
				t.Fatal("the status write did not fail after the content write")
			}

			setItem(next)
			cb, data = pass()
			if !contentMatchesStatus(cb, data) || !strings.Contains(data["jenkins.yaml"], next) {
				t.Errorf("content = %q under status hash %q, want %s with its own hash", data, cb.Status.ResolvedHash, next)
			}
		})
	}
}

// TestReconcileComposedBundle_SteadyContentIsNotRewritten pins the two cases
// that do not compose again: content of an operator that wrote no hash, and
// the retained content of an Invalid bundle, whatever its composer revision is.
func TestReconcileComposedBundle_SteadyContentIsNotRewritten(t *testing.T) {
	for name, tt := range map[string]struct {
		phase v1alpha1.ComposedBundlePhase
		hash  string
	}{
		"no hash":          {v1alpha1.ComposedBundleReady, ""},
		"retained content": {v1alpha1.ComposedBundleInvalid, "version-1"},
	} {
		t.Run(name, func(t *testing.T) {
			tc := newCatalogTestClient()
			data := map[string]string{"jenkins.yaml": "kept"}
			if tt.phase == v1alpha1.ComposedBundleReady {
				data[bundle.ComposerRevisionConfigMapKey] = bundle.ComposerRevision
			}
			if tt.hash != "" {
				data[bundle.ResolvedHashConfigMapKey] = tt.hash
			}
			tc.configMapData["cb-content"] = data
			newComposedBundleReconciler(tc, t).ReconcileComposedBundle(context.Background(), &v1alpha1.ComposedBundle{
				ObjectMeta: metav1.ObjectMeta{Name: "cb", Namespace: "ns"},
				Status:     v1alpha1.ComposedBundleStatus{Phase: tt.phase, ContentRef: "cb-content", ResolvedHash: "version-2"},
			})
			if got := tc.configMapData["cb-content"]["jenkins.yaml"]; got != "kept" || tc.lastStatus() != nil {
				t.Errorf("content = %q, status patch = %+v, want no write", got, tc.lastStatus())
			}
		})
	}
}
