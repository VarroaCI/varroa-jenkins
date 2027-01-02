package controller

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller/cells"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// connectedCell returns a Ready cell that hosts the tenant payments on the
// pod pod-1.
func connectedCell(t *testing.T) (*Reconciler, *testClient, *v1alpha1.Controller) {
	t.Helper()
	rec, client, cr := readyGateCell(t, 10*time.Minute)
	client.controllerPod = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID("pod-1")}}
	cr.Status.Phase = v1alpha1.ControllerPhaseConnected
	cr.Status.MiteStatus = &v1alpha1.MiteStatus{Connected: true}
	cr.Status.Conditions = append(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type: v1alpha1.ConditionCellReady, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonConnected,
	})
	cr.Status.Cell = &v1alpha1.CellStatus{
		Instance: "pod-1", Tenants: []string{"payments"}, AppliedTenants: []string{"payments"},
	}
	return rec, client, cr
}

func tickCell(t *testing.T, rec *Reconciler, cr *v1alpha1.Controller) {
	t.Helper()
	if err := rec.reconcileController(context.Background(), cr); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

// TestStoppedCellReportsItsLostPod asserts that a stop makes the cell not
// ready at once, and that the instance stays until the pod is gone.
func TestStoppedCellReportsItsLostPod(t *testing.T) {
	rec, client, cr := connectedCell(t)
	cr.Spec.PowerState = "Stopped"

	tickCell(t, rec, cr)
	cond := findCondition(cr.Status.Conditions, v1alpha1.ConditionCellReady)
	if cond.Status != metav1.ConditionFalse || cond.Reason != v1alpha1.ReasonNotProvisioned ||
		cond.Message != cellStoppedMessage {
		t.Errorf("CellReady = %+v, want False/NotProvisioned with the stop message", cond)
	}
	if cr.Status.Cell.UnreadySince == nil {
		t.Error("unreadySince is not set")
	}
	if cr.Status.Cell.Instance != "pod-1" {
		t.Errorf("instance = %q while the pod ends, want pod-1", cr.Status.Cell.Instance)
	}

	client.controllerPod = nil
	tickCell(t, rec, cr)
	if cr.Status.Cell.Instance != "" || cr.Status.Cell.PreviousInstance != "pod-1" {
		t.Errorf("instance = %q, previousInstance = %q, want no instance and pod-1",
			cr.Status.Cell.Instance, cr.Status.Cell.PreviousInstance)
	}
	if cr.Status.Phase != v1alpha1.ControllerPhaseStopped {
		t.Errorf("phase = %q, want Stopped", cr.Status.Phase)
	}
}

// TestStoppedCellEvacuatesWithoutARoll asserts that a stopped cell never
// loses a pod to the roll rule, and that it evacuates at twice the grace.
func TestStoppedCellEvacuatesWithoutARoll(t *testing.T) {
	rec, client, cr := connectedCell(t)
	cr.Spec.PowerState = "Stopped"
	cr.Status.Phase = v1alpha1.ControllerPhaseStopped
	cr.Status.Cell.Instance = ""
	client.controllerPod = nil
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		age      time.Duration
		evacuate bool
	}{{0, false}, {11 * time.Minute, false}, {21 * time.Minute, true}, {time.Hour, true}} {
		rec.evaluateCellReadiness(context.Background(), cr, start.Add(tc.age))
		if cr.Status.Cell.Evacuate != tc.evacuate {
			t.Errorf("age %s: evacuate = %v, want %v", tc.age, cr.Status.Cell.Evacuate, tc.evacuate)
		}
		cond := findCondition(cr.Status.Conditions, v1alpha1.ConditionCellReady)
		if cond.Reason != v1alpha1.ReasonNotProvisioned || cond.Message != cellStoppedMessage {
			t.Errorf("age %s: CellReady = %+v, want NotProvisioned with the stop message", tc.age, cond)
		}
	}
	if client.deleteControllerPodCalls != 0 || len(client.podUIDDeletes) != 0 || cr.Status.Cell.RolledAt != nil {
		t.Errorf("a stopped cell rolled: deletes = %d, UID deletes = %v, rolledAt = %v",
			client.deleteControllerPodCalls, client.podUIDDeletes, cr.Status.Cell.RolledAt)
	}
}

// TestStoppedCellEvacuatesPastAStoredFault asserts that the state of the cell
// before the stop changes neither the condition nor the eviction clock.
func TestStoppedCellEvacuatesPastAStoredFault(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rolled := metav1.NewTime(start.Add(time.Minute))
	since := metav1.NewTime(start)
	for name, edit := range map[string]func(*v1alpha1.Controller){
		"a failed artifact storage gate": func(cr *v1alpha1.Controller) {
			cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
				Type: ConditionArtifactStorage, Status: metav1.ConditionFalse, Reason: "CredentialIssueFailed",
			})
		},
		"a roll in this unready period": func(cr *v1alpha1.Controller) {
			cr.Status.Cell.UnreadySince, cr.Status.Cell.RolledAt = &since, &rolled
		},
	} {
		t.Run(name, func(t *testing.T) {
			rec, client, cr := connectedCell(t)
			client.controllerPod = nil
			cr.Status.Phase = v1alpha1.ControllerPhaseStopped
			edit(cr)
			for _, age := range []time.Duration{0, 21 * time.Minute} {
				rec.evaluateCellReadiness(context.Background(), cr, start.Add(age))
				cond := findCondition(cr.Status.Conditions, v1alpha1.ConditionCellReady)
				if cond.Reason != v1alpha1.ReasonNotProvisioned || cond.Message != cellStoppedMessage {
					t.Errorf("age %s: CellReady = %+v, want NotProvisioned with the stop message", age, cond)
				}
				if want := age > 0; cr.Status.Cell.Evacuate != want {
					t.Errorf("age %s: evacuate = %v, want %v", age, cr.Status.Cell.Evacuate, want)
				}
			}
		})
	}
}

// TestPowerOnStartsANewUnreadyPeriod asserts that the time a cell was
// stopped does not count against its new pod.
func TestPowerOnStartsANewUnreadyPeriod(t *testing.T) {
	rec, client, cr := connectedCell(t)
	client.controllerPod = nil
	stopped := metav1.NewTime(time.Now().Add(-time.Hour))
	cr.Status.Phase = v1alpha1.ControllerPhaseStopped
	cr.Status.Cell.Instance = ""
	cr.Status.Cell.UnreadySince = &stopped
	cr.Status.Cell.Evacuate = true

	tickCell(t, rec, cr)
	if cr.Status.Phase != v1alpha1.ControllerPhasePending {
		t.Fatalf("phase = %q, want Pending", cr.Status.Phase)
	}
	rec.evaluateCellReadiness(context.Background(), cr, time.Now())
	if client.deleteControllerPodCalls != 0 || cr.Status.Cell.RolledAt != nil {
		t.Errorf("the first ticks after a power-on rolled the cell: deletes = %d, rolledAt = %v",
			client.deleteControllerPodCalls, cr.Status.Cell.RolledAt)
	}
	if !cr.Status.Cell.Evacuate {
		t.Error("evacuate cleared before the cell is ready")
	}
}

// TestHibernatedCellStaysReadyForItsTenants asserts that a hibernated cell
// keeps its tenants: a trigger wakes it, so nothing evacuates it.
func TestHibernatedCellStaysReadyForItsTenants(t *testing.T) {
	rec, client, cr := connectedCell(t)
	client.controllerPod = nil
	cr.Status.Hibernated = true

	tickCell(t, rec, cr)
	tickCell(t, rec, cr)
	cond := findCondition(cr.Status.Conditions, v1alpha1.ConditionCellReady)
	if cond.Status != metav1.ConditionTrue || cr.Status.Cell.UnreadySince != nil || cr.Status.Cell.Evacuate {
		t.Errorf("CellReady = %+v, cell = %+v, want a ready cell that does not evacuate", cond, cr.Status.Cell)
	}
}

// TestStoppedCellLosesItsTenantToTheStandby runs the stop through the
// placement pass. The pass first confirms the stopped pod gone to the record
// store, and then moves the tenant to the standby when the cell evacuates.
func TestStoppedCellLosesItsTenantToTheStandby(t *testing.T) {
	rec, client, cellA := connectedCell(t)
	client.tenants = map[string]*v1alpha1.Tenant{}
	client.namespaces = map[string]bool{"payments-ns": true}
	crdstore.MustSeed(client.store, &v1alpha1.VarroaRole{ObjectMeta: metav1.ObjectMeta{Name: "developer"}})
	client.statusToStore = true
	seedJenkinsVersionProfile(client)

	profile := map[string]string{cells.LabelCellProfile: "jenkins-lts"}
	cellA.Name, cellA.Namespace, cellA.Labels = "cell-a", "cells-ns", profile
	cellB := cellA.DeepCopy()
	cellB.Name = "cell-b"
	cellB.Status.Cell.Instance = "pod-2"
	crdstore.MustSeed(client.store, cellA, cellB)

	zero, one := int32(0), int32(1)
	tenantWith(client, "payments", v1alpha1.TenantSpec{
		Namespaces: []string{"payments-ns"},
		Pipelines: &v1alpha1.TenantPipelinesSpec{
			Profile: "jenkins-lts", AgentNamespace: "payments-ns", Standby: &one,
		},
	}, types.UID("10000000-0000-0000-0000-000000000001"))
	tenant := client.tenants["payments"]
	tenant.Status.Placement = &v1alpha1.TenantPlacementStatus{
		Cluster: "core", Cell: "cell-a", CellNamespace: "cells-ns", Generation: 1,
		Members: []v1alpha1.TenantMemberStatus{
			{Cell: "cell-a", CellNamespace: "cells-ns", Role: v1alpha1.TenantMemberRoleActive, Slot: &zero, Applied: true},
			{Cell: "cell-b", CellNamespace: "cells-ns", Role: v1alpha1.TenantMemberRoleStandby, Applied: true},
		},
	}
	crdstore.MustSeed(client.store, tenant)

	var last cells.AnnounceRequest
	tenants := newPipelinesTenantReconciler(client, nil)
	tenants.SetSyncAnnouncer(func(_ context.Context, req cells.AnnounceRequest) (cells.AnnounceResult, error) {
		last = req
		return cells.AnnounceResult{OK: true}, nil
	})
	// pass ticks the stopped cell and then the tenant, and returns the placement.
	pass := func() *v1alpha1.TenantPlacementStatus {
		t.Helper()
		ctx := context.Background()
		cell, err := crdstore.Get[v1alpha1.Controller](ctx, client.store, "cell-a", "cells-ns")
		if err != nil {
			t.Fatalf("read cell-a: %v", err)
		}
		tickCell(t, rec, cell)
		crdstore.MustSeed(client.store, cell)
		if _, err := tenants.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "payments"}}); err != nil {
			t.Fatalf("reconcile the tenant: %v", err)
		}
		got, err := crdstore.Get[v1alpha1.Tenant](ctx, client.store, "payments", "")
		if err != nil {
			t.Fatalf("read the tenant: %v", err)
		}
		return got.Status.Placement
	}

	cellA.Spec.PowerState = "Stopped"
	crdstore.MustSeed(client.store, cellA)
	client.controllerPod = nil
	if p := pass(); p.Cell != "cell-a" || p.Generation != 1 {
		t.Errorf("placement after the stop = %s/%d, want cell-a/1", p.Cell, p.Generation)
	}
	if last.CellInstance != "" || len(last.DeadInstances) != 1 ||
		last.DeadInstances[0].Instance != "pod-1" || last.DeadInstances[0].ConfirmedGoneAt == nil {
		t.Errorf("announce = instance %q, dead %+v, want no instance and pod-1 confirmed gone",
			last.CellInstance, last.DeadInstances)
	}

	stopped, err := crdstore.Get[v1alpha1.Controller](context.Background(), client.store, "cell-a", "cells-ns")
	if err != nil {
		t.Fatalf("read cell-a: %v", err)
	}
	if stopped.Status.Cell.UnreadySince == nil {
		t.Fatal("the stopped cell has no unreadySince")
	}
	// Twice the grace of connectedCell passes.
	past := metav1.NewTime(time.Now().Add(-21 * time.Minute))
	stopped.Status.Cell.UnreadySince = &past
	crdstore.MustSeed(client.store, stopped)
	p := pass()
	if p.Cell != "cell-b" || p.Generation != 2 {
		t.Errorf("placement after twice the grace = %s/%d, want cell-b/2", p.Cell, p.Generation)
	}
	if last.Cell != "cell-b" || last.CellInstance != "pod-2" || last.Generation != 2 {
		t.Errorf("announce = %s/%s generation %d, want cell-b/pod-2 generation 2", last.Cell, last.CellInstance, last.Generation)
	}
}
