package controller

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/transport"
)

// idleGaugeTransport reports an idle mite on top of the scripted transport.
type idleGaugeTransport struct{ *scriptedSendTransport }

func (idleGaugeTransport) IdleGauges(_, _ string) (*mitev1.IdleGauges, time.Time, bool) {
	return freshGauges(), time.Now(), true
}

// newIdleChange returns a manual-mode controller whose delivered content
// applied and which is idle for longer than its grace period.
func newIdleChange(t *testing.T) *manualChange {
	t.Helper()
	m := newManualChange(t, "ctl-idle")
	m.answerDelivered(true)
	bakePlugins(t, m.rec, m.cr)
	m.tick()
	m.goIdle()
	return m
}

// setPlugins replaces the plugin set of the pod. A nil set removes the
// ConfigMap that holds it.
func (m *manualChange) setPlugins(lines []string) {
	name := controllerPrefix(m.cr) + "-plugins"
	delete(m.client.configMapData, name)
	if lines != nil {
		m.client.configMapData[name] = map[string]string{"plugins.txt": strings.Join(lines, "\n")}
	}
}

// goIdle turns hibernation on and moves the last activity out of the grace
// period.
func (m *manualChange) goIdle() {
	m.cr.Spec.Hibernation = &v1alpha1.HibernationSpec{Enabled: true, GracePeriodMinutes: 60}
	past := metav1.NewTime(time.Now().Add(-2 * time.Hour))
	m.cr.Status.FirstConnectedAt = &past
	for i := range m.cr.Status.Conditions {
		if m.cr.Status.Conditions[i].Type == v1alpha1.ConditionReady {
			m.cr.Status.Conditions[i].LastTransitionTime = past
		}
	}
	m.rec.miteTransport = idleGaugeTransport{m.tr}
}

// ageStatus moves the last apply result one minute back, because a stored
// time holds whole seconds only.
func (m *manualChange) ageStatus() {
	m.cr.Status.LastApplyResult.Timestamp = metav1.NewTime(time.Now().Add(-time.Minute))
}

// approve approves the pending restart through the store and reads the
// controller back.
func (m *manualChange) approve() {
	m.t.Helper()
	m.ageStatus()
	crdstore.MustSeed(m.client.store, m.cr)
	if err := m.rec.ApproveRestart(context.Background(), "", m.cr.Namespace, m.cr.Name, "approve", ""); err != nil {
		m.t.Fatalf("approve: %v", err)
	}
	m.cr = getController(m.t, m.client, m.cr.Name)
}

// TestReconcileConnected_IdleControllerHibernatesInEachMode pins that no
// return of a pass that sends nothing skips the automatic hibernation.
func TestReconcileConnected_IdleControllerHibernatesInEachMode(t *testing.T) {
	for _, mode := range []v1alpha1.ReconciliationMode{
		v1alpha1.ReconciliationModeAutomatic, v1alpha1.ReconciliationModeIdle, v1alpha1.ReconciliationModeManual,
	} {
		for _, window := range []string{"inside", "outside"} {
			t.Run(string(mode)+" "+window+" the drift window", func(t *testing.T) {
				m := newIdleChange(t)
				m.cr.Spec.ReconciliationPolicy.Mode = mode
				if window == "outside" {
					m.leaveDriftWindow()
				}
				m.tick()
				if !m.cr.Status.Hibernated {
					t.Fatal("the idle controller stayed awake")
				}
				if m.tr.sends != 1 {
					t.Fatalf("sends = %d, want 1: a controller that goes to sleep gets no push", m.tr.sends)
				}
			})
		}
	}
}

// TestReconcileConnected_HeldChangeKeepsAnIdleControllerAwake pins that a
// change that waits for an approval, a rollout, or an apply result keeps an
// idle controller awake. A wake would apply the change past its gate. The
// pass still records the last activity.
func TestReconcileConnected_HeldChangeKeepsAnIdleControllerAwake(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*manualChange)
	}{
		{"a pending change", func(m *manualChange) { m.setMessage("Changed") }},
		{"a pending plugin roll", func(m *manualChange) { m.setPlugins([]string{"git:1.0"}) }},
		{"a plugin set that cannot be read", func(m *manualChange) { m.setPlugins(nil) }},
		{"a pending plugin roll in idle mode", func(m *manualChange) {
			m.cr.Spec.ReconciliationPolicy.Mode = v1alpha1.ReconciliationModeIdle
			m.setPlugins([]string{"git:1.0"})
		}},
		{"a failed apply", func(m *manualChange) { m.answerDelivered(false) }},
		{"a delivered push with no result", func(m *manualChange) { m.cr.Status.LastApplyResult = nil }},
		{"a paused rollout in automatic mode", func(m *manualChange) {
			m.cr.Spec.ReconciliationPolicy.Mode = v1alpha1.ReconciliationModeAutomatic
			m.cr.Status.AppliedBundleHash = "hash-old"
			m.client.composedBundles["gate-bundle"].Annotations = map[string]string{"varroa.dev/rollout-paused": "true"}
			seedClientCRDs(m.client)
			m.setMessage("Changed")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newIdleChange(t)
			tc.setup(m)
			for range 2 {
				m.tick()
				if m.cr.Status.Hibernated {
					t.Fatal("the controller went to sleep with a held change")
				}
			}
			if m.cr.Status.LastActivityAt == nil {
				t.Fatal("lastActivityAt is not set")
			}
			if m.tr.sends != 1 {
				t.Fatalf("sends = %d, want 1: the change must stay held", m.tr.sends)
			}
		})
	}
}

// TestReconcileConnected_WaitingRequestKeepsAnIdleControllerAwake pins that a
// reprovision request goes out before the sleep, also after a failed push.
func TestReconcileConnected_WaitingRequestKeepsAnIdleControllerAwake(t *testing.T) {
	m := newIdleChange(t)
	m.cr.Annotations = map[string]string{annotationReprovisionRequest: "2026-12-25T10:00:00Z"}
	m.tr.sendErr = transport.ErrMiteUnreachable
	m.tick()
	if m.cr.Status.Hibernated || m.tr.sends != 2 {
		t.Fatalf("hibernated = %v, sends = %d; want an awake controller and a second push", m.cr.Status.Hibernated, m.tr.sends)
	}
	m.tr.sendErr = nil
	m.tick()
	m.answerDelivered(true)
	m.tick()
	if !m.cr.Status.Hibernated || m.tr.sends != 3 {
		t.Fatalf("hibernated = %v, sends = %d; want a sleep after the delivered request", m.cr.Status.Hibernated, m.tr.sends)
	}
}

// TestReconcileConnected_ApprovedChangeAppliesBeforeTheSleep pins that an
// approval on an idle controller does not end in a sleep before the mite
// reports the result. The approval here repeats a failed push, so the
// delivered hash does not change.
func TestReconcileConnected_ApprovedChangeAppliesBeforeTheSleep(t *testing.T) {
	m := newIdleChange(t)
	m.answerDelivered(false)
	m.tick()
	m.approve()

	m.tick()
	if m.cr.Status.Hibernated {
		t.Fatal("the controller went to sleep before the approved push had a result")
	}
	m.answerDelivered(true)
	m.tick()
	if !m.cr.Status.Hibernated {
		t.Fatal("the idle controller stayed awake after the approved change applied")
	}
}

// TestReconcileConnected_IdleCellStaysAwakeInManualMode pins that a cell
// never hibernates, and that a pass that sends nothing records the warning.
func TestReconcileConnected_IdleCellStaysAwakeInManualMode(t *testing.T) {
	m := newIdleChange(t)
	m.cr.Spec.Cell = &v1alpha1.CellSpec{Enabled: true}
	m.cr.Status.Cell = &v1alpha1.CellStatus{Tenants: []string{"payments"}}
	m.tick()
	if m.cr.Status.Hibernated {
		t.Fatal("the cell went to sleep")
	}
	if w := m.cr.Status.Cell.TenantWarnings; len(w) != 1 || w[0].Reason != v1alpha1.TenantReasonHibernationIgnored {
		t.Fatalf("tenant warnings = %+v, want one HibernationIgnored", w)
	}
}

// TestReconcileConnected_ManualModeRaisesAFailedApplyInsideTheDriftWindow
// pins that a redelivered state whose apply fails gives a person a change to
// approve. The record stays one record until an approval, and the approval
// does not raise the old failure again.
func TestReconcileConnected_ManualModeRaisesAFailedApplyInsideTheDriftWindow(t *testing.T) {
	m := newManualChange(t, "ctl-failed-redelivery")
	m.answerDelivered(true)
	m.tick()
	m.tr.epoch = 2
	m.tick()
	if m.tr.sends != 2 {
		t.Fatalf("sends = %d, want 2: the reconnect sends the delivered state again", m.tr.sends)
	}

	m.answerDelivered(false)
	m.tick()
	first := m.cr.Status.PendingRestart
	if first == nil || first.ContentHash != m.cr.Status.DesiredContentHash || !slices.Equal(first.Changes, []string{"config"}) {
		t.Fatalf("pending restart = %+v, want one for the failed config section", first)
	}
	m.answerDelivered(false)
	m.tick()
	m.leaveDriftWindow()
	m.tick()
	if m.cr.Status.PendingRestart != first {
		t.Fatalf("pending restart = %+v, want the first record %+v", m.cr.Status.PendingRestart, first)
	}

	m.approve()
	m.tick()
	if m.cr.Status.PendingRestart != nil {
		t.Fatalf("pending restart = %+v while the approved push is in flight, want none", m.cr.Status.PendingRestart)
	}
	m.answerDelivered(false)
	m.tick()
	if m.cr.Status.PendingRestart == nil {
		t.Fatal("no pending restart after the approved push failed")
	}
	m.answerDelivered(true)
	m.tick()
	if m.cr.Status.PendingRestart != nil {
		t.Fatalf("pending restart = %+v after the content applied, want none", m.cr.Status.PendingRestart)
	}
	if m.tr.sends != 3 {
		t.Fatalf("sends = %d, want 3: only the approval sends again", m.tr.sends)
	}
}

// TestReconcileConnected_AutomaticModeRetriesAFailedApply pins that a failed
// apply raises no pending restart in automatic mode, and that a later change
// to manual mode raises it.
func TestReconcileConnected_AutomaticModeRetriesAFailedApply(t *testing.T) {
	m := newManualChange(t, "ctl-automatic-failure")
	m.cr.Spec.ReconciliationPolicy.Mode = v1alpha1.ReconciliationModeAutomatic
	m.answerDelivered(false)
	m.tick()
	m.leaveDriftWindow()
	m.tick()
	if m.cr.Status.PendingRestart != nil || m.tr.sends != 2 {
		t.Fatalf("pending restart = %+v, sends = %d; want none and a second push", m.cr.Status.PendingRestart, m.tr.sends)
	}

	m.answerDelivered(false)
	m.tick()
	m.cr.Spec.ReconciliationPolicy.Mode = v1alpha1.ReconciliationModeManual
	m.tick()
	if m.cr.Status.PendingRestart == nil {
		t.Fatal("no pending restart after the change to manual mode")
	}
}

// TestReconcileConnected_ManualModeEndsAPluginRollFailure pins that a pass
// that sends nothing ends a recorded plugin roll failure.
func TestReconcileConnected_ManualModeEndsAPluginRollFailure(t *testing.T) {
	m := newManualChange(t, "ctl-roll-failed")
	m.answerDelivered(true)
	m.cr.Status.Conditions = setCondition(m.cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:   v1alpha1.ConditionPluginRollFailed,
		Status: metav1.ConditionTrue,
		Reason: v1alpha1.ReasonPluginRollFailed,
	})
	m.tick()
	if c := findCondition(m.cr.Status.Conditions, v1alpha1.ConditionPluginRollFailed); c == nil || c.Status != metav1.ConditionFalse {
		t.Fatalf("PluginRollFailed = %+v, want False", c)
	}
}
