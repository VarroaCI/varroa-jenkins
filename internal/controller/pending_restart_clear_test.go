package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller/runners"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// manualChange drives one manual-mode controller through changes of its
// bundle. The first tick runs in automatic mode, so it delivers the
// original content and stamps both hashes.
type manualChange struct {
	t      *testing.T
	client *testClient
	rec    *Reconciler
	tr     *scriptedSendTransport
	cr     *v1alpha1.Controller
}

func newManualChange(t *testing.T, name string) *manualChange {
	t.Helper()
	client := newTestClientWithGateBundle()
	client.composedBundles["gate-bundle"].Status.ResolvedHash = "hash-xyz"
	rec, mites := newTestReconcilerForGate(client)
	tr := &scriptedSendTransport{Transport: rec.miteTransport, epoch: 1}
	rec.miteTransport = tr
	m := &manualChange{t: t, client: client, rec: rec, tr: tr, cr: newGateCtrl(name, 0, "", nil)}
	mites.connect(m.cr.Name, m.cr.Namespace)
	m.tick()
	if tr.sends != 1 || m.cr.Status.DesiredContentHash == "" {
		t.Fatalf("first push: sends=%d content=%q, want one delivered push", tr.sends, m.cr.Status.DesiredContentHash)
	}
	m.cr.Spec.ReconciliationPolicy.Mode = v1alpha1.ReconciliationModeManual
	return m
}

func (m *manualChange) tick() {
	m.t.Helper()
	if err := m.rec.handleConnected(context.Background(), m.cr, runners.RunnerContribution{}); err != nil {
		m.t.Fatalf("connected tick: %v", err)
	}
}

// setMessage changes the JCasC of the bundle.
func (m *manualChange) setMessage(message string) {
	m.client.configMapData["gate-bundle-content"]["jenkins.yaml"] = "jenkins:\n  systemMessage: \"" + message + "\""
}

func (m *manualChange) takeBack() { m.setMessage("Test Gate Bundle") }

// raiseChange changes the bundle and runs the tick that raises the
// pending restart for the change.
func (m *manualChange) raiseChange() {
	m.t.Helper()
	m.setMessage("Changed")
	m.tick()
	p := m.cr.Status.PendingRestart
	if p == nil || p.ContentHash == m.cr.Status.DesiredContentHash {
		m.t.Fatalf("pending restart = %+v, want one for the changed content", p)
	}
}

// answerDelivered queues the apply result of the delivered push.
func (m *manualChange) answerDelivered(ok bool) {
	m.tr.results = []*mitev1.CommandResult{{Result: &mitev1.CommandResult_DesiredState{
		DesiredState: &mitev1.DesiredStateResult{
			AppliedHash:   m.cr.Status.DesiredStateHash,
			ConfigSuccess: ok,
			RbacSuccess:   true,
			ItemsSuccess:  true,
		},
	}}}
}

// leaveDriftWindow moves the last push out of the convergence window, so
// the tick reaches the manual-mode gate.
func (m *manualChange) leaveDriftWindow() {
	old := metav1.NewTime(time.Now().Add(-10 * time.Minute))
	m.cr.Status.LastDesiredPushAt = &old
}

// TestReconcileConnected_ManualModeClearsAPendingRestartOfAChangeTakenBack
// pins that a pending restart ends when the desired content is the
// delivered content again, on each path that a tick can take.
func TestReconcileConnected_ManualModeClearsAPendingRestartOfAChangeTakenBack(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*manualChange)
		sends int
	}{
		{"inside the drift window", func(m *manualChange) { m.answerDelivered(true) }, 1},
		{"outside the drift window", func(m *manualChange) { m.answerDelivered(true); m.leaveDriftWindow() }, 1},
		{"after a reconnect", func(m *manualChange) { m.answerDelivered(true); m.tr.epoch = 2 }, 2},
		{"before the delivered push has a result", func(*manualChange) {}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newManualChange(t, "ctl-taken-back")
			m.raiseChange()

			m.takeBack()
			tc.setup(m)
			m.tick()
			if m.cr.Status.PendingRestart != nil {
				t.Fatalf("pending restart = %+v, want none", m.cr.Status.PendingRestart)
			}
			if m.tr.sends != tc.sends {
				t.Fatalf("sends = %d, want %d", m.tr.sends, tc.sends)
			}
		})
	}
}

// TestReconcileConnected_ManualModeKeepsThePendingRestartOfAFailedPush pins
// that a failed apply of the delivered content keeps its approval, also
// when another change is raised and taken back after the failure. The
// approval ends when the delivered content applies.
func TestReconcileConnected_ManualModeKeepsThePendingRestartOfAFailedPush(t *testing.T) {
	m := newManualChange(t, "ctl-failed-push")
	m.leaveDriftWindow()
	m.answerDelivered(false)
	m.tick()
	m.tick()
	p := m.cr.Status.PendingRestart
	if p == nil || p.ContentHash != m.cr.Status.DesiredContentHash {
		t.Fatalf("pending restart = %+v, want one for the delivered content", p)
	}

	m.raiseChange()
	m.takeBack()
	m.tick()
	p = m.cr.Status.PendingRestart
	if p == nil || p.ContentHash != m.cr.Status.DesiredContentHash {
		t.Fatalf("pending restart = %+v, want one for the delivered content", p)
	}

	m.answerDelivered(true)
	m.tick()
	if m.cr.Status.PendingRestart != nil {
		t.Fatalf("pending restart = %+v after the content applied, want none", m.cr.Status.PendingRestart)
	}
	if m.tr.sends != 1 {
		t.Fatalf("sends = %d, want 1: no approval was given", m.tr.sends)
	}
}

// TestReconcileConnected_OtherModesHoldNoPendingRestart pins that a change
// of the mode from manual to a mode that pushes without approval ends the
// pending restart and pushes the change.
func TestReconcileConnected_OtherModesHoldNoPendingRestart(t *testing.T) {
	for _, mode := range []v1alpha1.ReconciliationMode{
		v1alpha1.ReconciliationModeAutomatic, v1alpha1.ReconciliationModeIdle,
	} {
		t.Run(string(mode), func(t *testing.T) {
			m := newManualChange(t, "ctl-mode-change")
			m.raiseChange()

			m.cr.Spec.ReconciliationPolicy.Mode = mode
			m.tick()
			if m.tr.sends != 2 {
				t.Fatalf("sends = %d, want 2: the change must go out", m.tr.sends)
			}
			if m.cr.Status.PendingRestart != nil {
				t.Fatalf("pending restart = %+v, want none", m.cr.Status.PendingRestart)
			}
		})
	}
}

// TestApproveRestart_ClearsAPendingRestartOfAChangeTakenBack pins that an
// approval that arrives before the tick sends nothing when the content is
// the delivered content again. A failed push of that content still needs
// an approval, so the refusal records it.
func TestApproveRestart_ClearsAPendingRestartOfAChangeTakenBack(t *testing.T) {
	for _, tc := range []struct {
		name    string
		applied bool
	}{
		{"the delivered push applied", true},
		{"the delivered push failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClientWithBundle()
			rec := newTestReconciler(client)
			cr := testController("mine", "ns", v1alpha1.ControllerPhaseConnected)
			delivered := pendingRestartFor(t, rec, cr)
			cr.Status.DesiredStateHash = delivered.DesiredStateHash
			cr.Status.DesiredContentHash = delivered.ContentHash
			cr.Status.LastApplyResult = &v1alpha1.ApplyResult{Hash: delivered.DesiredStateHash, Succeeded: tc.applied}
			cr.Status.PendingRestart = &v1alpha1.PendingRestart{
				DesiredStateHash: "taken-back",
				ContentHash:      "taken-back-content",
				Changes:          []string{"config"},
			}
			crdstore.MustSeed(client.store, cr)
			tr := &captureTransport{}
			rec.miteTransport = tr

			err := rec.ApproveRestart(context.Background(), "", "ns", "mine", "restart", "taken-back-content")
			if tr.lastDesired != nil {
				t.Fatal("a refused approval sent a desired state")
			}
			p := getController(t, client, "mine").Status.PendingRestart
			if tc.applied {
				if !errors.Is(err, ErrNoPendingRestart) {
					t.Fatalf("err = %v, want ErrNoPendingRestart", err)
				}
				if p != nil {
					t.Fatalf("pending restart = %+v, want none", p)
				}
				return
			}
			var changed *PendingRestartChangedError
			if !errors.As(err, &changed) {
				t.Fatalf("err = %v, want a PendingRestartChangedError", err)
			}
			if p == nil || p.ContentHash != delivered.ContentHash {
				t.Fatalf("pending restart = %+v, want one for the delivered content", p)
			}
		})
	}
}

// TestApproveRestart_ActsDuringARolloutPause pins that a rollout pause does not
// hold an approved configuration change. The API marks the change as one that
// waits for an approval during a pause.
func TestApproveRestart_ActsDuringARolloutPause(t *testing.T) {
	m := newManualChange(t, "mine")
	m.answerDelivered(true)
	m.tick()
	m.raiseChange()
	m.cr.Status.AppliedBundleHash = "hash-old"
	m.client.composedBundles["gate-bundle"].Annotations = map[string]string{rolloutPausedAnno: "true"}
	seedClientCRDs(m.client)
	m.tick()
	if m.cr.Status.Rollout == nil || !m.cr.Status.Rollout.Paused || m.cr.Status.PendingRestart == nil {
		t.Fatalf("rollout = %+v, pending = %+v, want a paused rollout and the pending change", m.cr.Status.Rollout, m.cr.Status.PendingRestart)
	}
	sends := m.tr.sends
	m.approve()
	if m.tr.sends != sends+1 || m.cr.Status.PendingRestart != nil {
		t.Fatalf("sends = %d, pending = %+v, want one push and no pending change", m.tr.sends-sends, m.cr.Status.PendingRestart)
	}
	m.tick()
	m.answerDelivered(true)
	m.tick()
	if m.tr.sends != sends+1 || m.cr.Status.PendingRestart != nil {
		t.Fatalf("after the apply result: sends = %d, pending = %+v, want no second approval", m.tr.sends-sends, m.cr.Status.PendingRestart)
	}
}
