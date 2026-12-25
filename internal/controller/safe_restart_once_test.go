package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// ageTimes moves each RFC 3339 time in v back by d. It reaches a time in any
// field, so a test can let time pass with no list of the fields that hold one.
func ageTimes(v any, d time.Duration) any {
	switch x := v.(type) {
	case map[string]any:
		for k := range x {
			x[k] = ageTimes(x[k], d)
		}
	case []any:
		for i := range x {
			x[i] = ageTimes(x[i], d)
		}
	case string:
		if at, err := time.Parse(time.RFC3339, x); err == nil {
			return at.Add(-d).Format(time.RFC3339)
		}
	}
	return v
}

// ageStoredStatus moves each time in the stored status of the controller back
// by d.
func ageStoredStatus(t *testing.T, store *crdstore.Fake, namespace, name string, d time.Duration) {
	t.Helper()
	gvr, err := crdstore.GVRFor[v1alpha1.Controller]()
	if err != nil {
		t.Fatalf("controller gvr: %v", err)
	}
	obj, err := store.GetObject(context.Background(), gvr, namespace, name)
	if err != nil {
		t.Fatalf("get controller: %v", err)
	}
	status, found, err := unstructured.NestedMap(obj.Object, "status")
	if err != nil || !found {
		t.Fatalf("stored status: found=%v err=%v", found, err)
	}
	obj.Object["status"] = ageTimes(status, d)
	if err := store.SeedObject(gvr, obj); err != nil {
		t.Fatalf("seed the aged controller: %v", err)
	}
}

// refusedPodDelete refuses each pod delete, as an API server fault does.
type refusedPodDelete struct{ *testClient }

var errPodDeleteRefused = errors.New("the API server refused the delete")

func (refusedPodDelete) DeleteControllerPodUID(context.Context, string, string, types.UID, int64) (bool, error) {
	return false, errPodDeleteRefused
}

// newPendingRestart returns a manual-mode controller with a pending change in
// the store and a running pod.
func newPendingRestart(t *testing.T) *manualChange {
	t.Helper()
	m := newManualChange(t, "ctl-restart")
	m.answerDelivered(true)
	m.raiseChange()
	m.client.statusToStore = true
	crdstore.MustSeed(m.client.store, m.cr)
	m.client.controllerPod = startedCellPod("pod-uid-1")
	return m
}

// approveRestart sends one restart approval through the store.
func (m *manualChange) approveRestart(action string) error {
	return m.rec.ApproveRestart(context.Background(), "", m.cr.Namespace, m.cr.Name, action, "")
}

// reconcileAfterDays runs one full reconcile for each of days days, with a
// day of time between them. Each pass must keep the controller connected.
func (m *manualChange) reconcileAfterDays(days int) {
	m.t.Helper()
	req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: m.cr.Namespace, Name: m.cr.Name}}
	for day := 1; day <= days; day++ {
		ageStoredStatus(m.t, m.client.store, m.cr.Namespace, m.cr.Name, 24*time.Hour)
		before := m.client.patchCount
		if _, err := m.rec.Reconcile(context.Background(), req); err != nil {
			m.t.Fatalf("day %d: reconcile: %v", day, err)
		}
		if m.client.patchCount == before {
			m.t.Fatalf("day %d: the tick wrote no status, so it did not run", day)
		}
		if phase := getController(m.t, m.client, m.cr.Name).Status.Phase; phase != v1alpha1.ControllerPhaseConnected {
			m.t.Fatalf("day %d: phase = %s, want Connected", day, phase)
		}
	}
}

// TestReconcile_ApprovedRestartDeletesThePodOnce pins that a restart approval
// is one pod delete. The ticks of the days after it keep the new pod, with no
// result of a mite command and no other approval.
func TestReconcile_ApprovedRestartDeletesThePodOnce(t *testing.T) {
	for _, action := range []string{"restart", "force-restart"} {
		t.Run(action, func(t *testing.T) {
			m := newPendingRestart(t)
			if err := m.approveRestart(action); err != nil {
				t.Fatalf("approve %s: %v", action, err)
			}
			if len(m.client.podUIDDeletes) != 1 || m.client.podUIDDeletes[0].uid != "pod-uid-1" {
				t.Fatalf("UID deletes after the approval = %+v, want one of pod-uid-1", m.client.podUIDDeletes)
			}

			m.client.controllerPod = startedCellPod("pod-uid-2")
			m.reconcileAfterDays(3)
			if n := m.client.podDeletes(); n != 1 {
				t.Fatalf("pod deletes = %d (%+v), want only the delete of the approval", n, m.client.podUIDDeletes)
			}
		})
	}
}

// TestApproveRestart_FailedDeleteKeepsThePendingChange pins that a refused
// pod delete fails the approval and keeps the pending change. No tick sends
// the delete again, and a second approval restarts the pod.
func TestApproveRestart_FailedDeleteKeepsThePendingChange(t *testing.T) {
	m := newPendingRestart(t)
	m.rec.client = refusedPodDelete{m.client}
	if err := m.approveRestart("restart"); !errors.Is(err, errPodDeleteRefused) {
		t.Fatalf("approve error = %v, want the refused delete", err)
	}
	if getController(t, m.client, m.cr.Name).Status.PendingRestart == nil {
		t.Fatal("the failed approval cleared the pending change")
	}

	m.rec.client = m.client
	m.reconcileAfterDays(2)
	if n := m.client.podDeletes(); n != 0 {
		t.Fatalf("pod deletes = %d, want none before a second approval", n)
	}
	if err := m.approveRestart("restart"); err != nil {
		t.Fatalf("second approval: %v", err)
	}
	if n := m.client.podDeletes(); n != 1 {
		t.Fatalf("pod deletes = %d, want one for the second approval", n)
	}
}
