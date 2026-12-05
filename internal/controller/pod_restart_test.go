package controller

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// TestRestartControllerPodNamesTheDeletedPod asserts which restart delete
// writes an event and which pod the event names. Only a delete that the
// UID precondition admits names the pod. A failed pod read still restarts,
// and its event names no pod.
func TestRestartControllerPodNamesTheDeletedPod(t *testing.T) {
	terminating := startedCellPod("pod-uid-1")
	terminating.DeletionTimestamp = &metav1.Time{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	cases := []struct {
		name string
		// setup prepares the client for the restart.
		setup        func(c *testClient)
		wantUIDDel   int
		wantNameDel  int
		wantEvent    bool
		wantInstance string
	}{
		{
			name:         "a running pod",
			setup:        func(c *testClient) { c.controllerPod = startedCellPod("pod-uid-1") },
			wantUIDDel:   1,
			wantEvent:    true,
			wantInstance: "pod-uid-1",
		},
		{
			name:  "no pod",
			setup: func(*testClient) {},
		},
		{
			name:  "a terminating pod",
			setup: func(c *testClient) { c.controllerPod = terminating },
		},
		{
			name: "a pod replaced before the delete",
			setup: func(c *testClient) {
				c.controllerPod = startedCellPod("pod-uid-1")
				c.beforePodUIDDelete = func() { c.controllerPod = startedCellPod("pod-uid-2") }
			},
		},
		{
			name: "a failed pod read",
			setup: func(c *testClient) {
				c.controllerPod = startedCellPod("pod-uid-1")
				c.controllerPodErr = context.DeadlineExceeded
			},
			wantNameDel: 1,
			wantEvent:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient()
			tc.setup(client)

			e, err := restartControllerPod(context.Background(), client, "ns", "cell1",
				v1alpha1.ReasonRestartRequested, "deleted the pod for a restart request")
			if err != nil {
				t.Fatalf("restartControllerPod: %v", err)
			}
			if len(client.podUIDDeletes) != tc.wantUIDDel || client.deleteControllerPodCalls != tc.wantNameDel {
				t.Fatalf("UID deletes = %+v, deletes by name = %d, want %d and %d",
					client.podUIDDeletes, client.deleteControllerPodCalls, tc.wantUIDDel, tc.wantNameDel)
			}
			if tc.wantUIDDel == 1 {
				want := podUIDDelete{namespace: "ns", pod: "cell1-0", uid: "pod-uid-1", graceSeconds: 0}
				if client.podUIDDeletes[0] != want {
					t.Fatalf("UID delete = %+v, want %+v: the pod keeps its own grace", client.podUIDDeletes[0], want)
				}
			}
			if !tc.wantEvent {
				if e != nil {
					t.Fatalf("event = %+v, want none", *e)
				}
				return
			}
			if e == nil {
				t.Fatal("event = nil, want a pod.replaced event")
			}
			if e.Type != "pod.replaced" || e.Source != "operator" || e.Severity != "info" ||
				e.Namespace != "ns" || e.Controller != "cell1" {
				t.Fatalf("event = %+v, want an info pod.replaced event of ns/cell1 from the operator", *e)
			}
			if e.Reason != v1alpha1.ReasonRestartRequested || e.Instance != tc.wantInstance {
				t.Fatalf("reason = %q, instance = %q, want %q and %q",
					e.Reason, e.Instance, v1alpha1.ReasonRestartRequested, tc.wantInstance)
			}
		})
	}
}

// TestApproveRestartPublishesTheRestartCause asserts that the restart and
// force-restart approvals each delete the pod that the read found and
// publish one pod.replaced event that names it with the cause of the action.
func TestApproveRestartPublishesTheRestartCause(t *testing.T) {
	cases := []struct {
		action string
		cause  string
	}{
		{"restart", v1alpha1.ReasonRestartApproved},
		{"force-restart", v1alpha1.ReasonForceRestartApproved},
	}
	for _, tc := range cases {
		t.Run(tc.action, func(t *testing.T) {
			client := newTestClientWithBundle()
			rec := newTestReconciler(client)
			collect := captureActivity(t, rec, "ns", "mine")
			client.controllerPod = startedCellPod("pod-uid-1")
			cr := testController("mine", "ns", v1alpha1.ControllerPhaseConnected)
			cr.ResourceVersion = "1"
			if tc.action == "restart" {
				cr.Status.PendingRestart = pendingRestartFor(t, rec, cr)
			}
			crdstore.MustSeed(client.store, cr)
			rec.miteTransport = &captureTransport{}

			if err := rec.ApproveRestart(context.Background(), "", "ns", "mine", tc.action, ""); err != nil {
				t.Fatalf("approve %s: %v", tc.action, err)
			}

			if len(client.podUIDDeletes) != 1 || client.podUIDDeletes[0].uid != "pod-uid-1" || client.deleteControllerPodCalls != 0 {
				t.Fatalf("UID deletes = %+v, deletes by name = %d, want one UID delete of pod-uid-1",
					client.podUIDDeletes, client.deleteControllerPodCalls)
			}
			replaced := eventsOfType(collect(time.Second), "pod.replaced")
			if len(replaced) != 1 || replaced[0].Reason != tc.cause || replaced[0].Instance != "pod-uid-1" {
				t.Fatalf("pod.replaced events = %+v, want one with %s and instance pod-uid-1", replaced, tc.cause)
			}
		})
	}
}

// TestBackoffRestartPublishesTheRestartCause asserts that the second delete
// of a restart whose drain passed its retry time names the pod and the cause
// RestartRetried.
func TestBackoffRestartPublishesTheRestartCause(t *testing.T) {
	client := newTestClientWithBundle()
	rec := newTestReconciler(client)
	collect := captureActivity(t, rec, "ns", "mine")
	client.controllerPod = startedCellPod("pod-uid-1")
	cr := testController("mine", "ns", v1alpha1.ControllerPhaseConnected)

	if err := rec.issueSafeRestart(context.Background(), cr, 60); err != nil {
		t.Fatalf("issueSafeRestart: %v", err)
	}

	if len(client.podUIDDeletes) != 1 || client.podUIDDeletes[0].uid != "pod-uid-1" {
		t.Fatalf("UID deletes = %+v, want one UID delete of pod-uid-1", client.podUIDDeletes)
	}
	if cr.Status.RestartDrain == nil || cr.Status.RestartDrain.CommandID == "" {
		t.Fatalf("restart drain = %+v, want a command ID", cr.Status.RestartDrain)
	}
	replaced := eventsOfType(collect(time.Second), "pod.replaced")
	if len(replaced) != 1 || replaced[0].Reason != v1alpha1.ReasonRestartRetried || replaced[0].Instance != "pod-uid-1" {
		t.Fatalf("pod.replaced events = %+v, want one with RestartRetried and instance pod-uid-1", replaced)
	}
}

// TestHandleDeletePodPublishesTheRestartCause asserts the restart of the
// controller restart route: the operator deletes the pod that its read found
// and publishes one pod.replaced event with RestartRequested and that pod's
// UID. A pod that is already gone answers success and publishes nothing.
func TestHandleDeletePodPublishesTheRestartCause(t *testing.T) {
	cases := []struct {
		name      string
		pod       *corev1.Pod
		wantEvent bool
	}{
		{"a running pod", startedCellPod("pod-uid-1"), true},
		{"no pod", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeCRUDClient()
			fake.pod = tc.pod
			crud := &CommandCRUD{Client: fake, Store: crdstore.NewFake(), Logger: testLogger()}
			collect := captureCRUDActivity(t, crud, "ns", "cell1")

			req, _ := json.Marshal(bus.ControllersDeletePodRequest{Namespace: "ns", Name: "cell1"})
			var resp bus.ControllersDeleteResponse
			if err := json.Unmarshal(crud.HandleDeletePod(req), &resp); err != nil || resp.Error != "" {
				t.Fatalf("delete pod reply = %+v (err %v), want success", resp, err)
			}

			replaced := eventsOfType(collect(300*time.Millisecond), "pod.replaced")
			if !tc.wantEvent {
				if len(fake.podUIDDeletes) != 0 || fake.deletePodCalls != 0 || len(replaced) != 0 {
					t.Fatalf("UID deletes = %v, deletes by name = %d, events = %+v, want nothing",
						fake.podUIDDeletes, fake.deletePodCalls, replaced)
				}
				return
			}
			if len(fake.podUIDDeletes) != 1 || fake.podUIDDeletes[0] != "pod-uid-1" || fake.deletePodCalls != 0 {
				t.Fatalf("UID deletes = %v, deletes by name = %d, want one UID delete of pod-uid-1",
					fake.podUIDDeletes, fake.deletePodCalls)
			}
			if len(replaced) != 1 || replaced[0].Reason != v1alpha1.ReasonRestartRequested || replaced[0].Instance != "pod-uid-1" {
				t.Fatalf("pod.replaced events = %+v, want one with RestartRequested and instance pod-uid-1", replaced)
			}
		})
	}
}
