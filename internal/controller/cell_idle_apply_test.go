package controller

import (
	"context"
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller/runners"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// TestIdleModePushWaitsForBuildsExceptOnACell pins that an idle-mode push
// carries the idle gating for a dedicated controller only. A cell applies the
// push at once, because one tenant's build must not hold another tenant's
// folder.
func TestIdleModePushWaitsForBuildsExceptOnACell(t *testing.T) {
	for name, want := range map[string]string{"dedicated": "idle", "cell": ""} {
		t.Run(name, func(t *testing.T) {
			client := newTestClientWithGateBundle()
			client.composedBundles["gate-bundle"].Status.ResolvedHash = "hash-xyz"
			rec, mites := newTestReconcilerForGate(client)
			tr := &scriptedSendTransport{Transport: rec.miteTransport, epoch: 1}
			rec.miteTransport = tr
			cr := newGateCtrl("ctl-idle-"+name, 0, "", nil)
			cr.Spec.ReconciliationPolicy.Mode = v1alpha1.ReconciliationModeIdle
			if name == "cell" {
				cr.Spec.Cell = &v1alpha1.CellSpec{Enabled: true}
			}
			mites.connect(cr.Name, cr.Namespace)

			_ = rec.handleConnected(context.Background(), cr, runners.RunnerContribution{})

			if tr.sends != 1 || tr.last.ApplyWhen != want {
				t.Fatalf("sends = %d, last = %+v, want one push with applyWhen %q", tr.sends, tr.last, want)
			}
		})
	}
}

// TestApprovalOfACellChangeAppliesAtOnce pins the same rule for an approval of
// a manual-mode cell.
func TestApprovalOfACellChangeAppliesAtOnce(t *testing.T) {
	for _, action := range []string{"approve", "restart"} {
		t.Run(action, func(t *testing.T) {
			client := newTestClientWithBundle()
			rec := newTestReconciler(client)
			cr := testController("mine", "ns", v1alpha1.ControllerPhaseConnected)
			cr.ResourceVersion = "1"
			cr.Spec.Cell = &v1alpha1.CellSpec{Enabled: true}
			cr.Status.PendingRestart = pendingRestartFor(t, rec, cr)
			crdstore.MustSeed(client.store, cr)
			tr := &captureTransport{}
			rec.miteTransport = tr

			if err := rec.ApproveRestart(context.Background(), "", "ns", "mine", action, ""); err != nil {
				t.Fatalf("approve: %v", err)
			}
			sent := tr.lastDesired
			if sent == nil || sent.ApplyWhen != "" {
				t.Fatalf("sent = %+v, want a push with no idle gating", sent)
			}
		})
	}
}
