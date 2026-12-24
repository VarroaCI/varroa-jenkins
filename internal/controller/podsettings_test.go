package controller

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

func podStampJSON(t *testing.T, spec v1alpha1.ControllerSpec) string {
	t.Helper()
	raw, err := json.Marshal(podSettingsStamp(&spec))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestPodSettingsStamp asserts that the stamp holds one key for each setting
// with a value, and that an edit of the overlay format is not a change.
func TestPodSettingsStamp(t *testing.T) {
	empty := v1alpha1.ControllerSpec{
		PodOverrides:    &v1alpha1.PodOverrides{},
		Probes:          &v1alpha1.ProbesSpec{},
		ResourceOverlay: &v1alpha1.ResourceOverlay{StatefulSet: "# only a comment\n", Service: "metadata: {}"},
	}
	if got := podStampJSON(t, empty); got != "{}" {
		t.Errorf("stamp of empty settings = %s, want {}", got)
	}
	if got := podStampJSON(t, v1alpha1.ControllerSpec{}); got != "{}" {
		t.Errorf("stamp of a spec with no pod settings = %s, want {}", got)
	}

	overlay := func(y string) string {
		return podStampJSON(t, v1alpha1.ControllerSpec{ResourceOverlay: &v1alpha1.ResourceOverlay{StatefulSet: y}})
	}
	base := overlay("spec:\n  minReadySeconds: 5\n  replicas: 1\n")
	if got := overlay("# note\nspec: {replicas: 1, minReadySeconds: 5}\n"); got != base {
		t.Errorf("a format edit changes the stamp: %s, want %s", got, base)
	}
	if got := overlay("spec:\n  minReadySeconds: 6\n  replicas: 1\n"); got == base {
		t.Error("a value edit keeps the stamp")
	}
	if got := overlay("spec: ["); got == "{}" {
		t.Error("an overlay that does not parse has no key")
	}
}

// TestCreateStatefulSet_StampsPodSettings asserts that a create and an update
// write the stamp on the object metadata, and that the pod template and a
// user overlay do not carry or change it.
func TestCreateStatefulSet_StampsPodSettings(t *testing.T) {
	ctx := context.Background()
	c, dyn := newFakeStsClient()
	if _, found, err := c.GetStatefulSetPodSettings(ctx, "ci-pod-stamp", "ns"); err != nil || found {
		t.Fatalf("missing StatefulSet: found = %v, err = %v, want false and nil", found, err)
	}
	spec := baseCascHashSpec("ci-pod-stamp", "")
	for _, want := range []map[string]string{{}, {"spec.probes": "a1"}} {
		spec.PodSettings = want
		spec.ResourceOverlay = &v1alpha1.ResourceOverlay{StatefulSet: "metadata: {annotations: {varroa.dev/pod-settings: user}}"}
		if err := c.CreateStatefulSet(ctx, spec, noStatefulSetFence); err != nil {
			t.Fatalf("CreateStatefulSet: %v", err)
		}
		raw, found, err := c.GetStatefulSetPodSettings(ctx, "ci-pod-stamp", "ns")
		if err != nil || !found {
			t.Fatalf("found = %v, err = %v", found, err)
		}
		wantJSON, _ := json.Marshal(want)
		if raw != string(wantJSON) {
			t.Errorf("stamp = %s, want %s", raw, wantJSON)
		}
	}
	got, err := dyn.Resource(stsGVR).Namespace("ns").Get(ctx, "ci-pod-stamp", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := podTemplateAnnotation(t, got, podSettingsAnnotation); ok {
		t.Error("the pod template carries the stamp, so a stamp-only change restarts the pod")
	}
}

// TestReconcilePodSettings asserts when a pod change sets or clears the
// PodChangePending condition, and that only an empty cell rolls by itself.
func TestReconcilePodSettings(t *testing.T) {
	old := v1alpha1.ControllerSpec{PodOverrides: &v1alpha1.PodOverrides{JvmOpts: "-Xmx1g"}}
	edited := v1alpha1.ControllerSpec{
		PodOverrides:    &v1alpha1.PodOverrides{JvmOpts: "-Xmx2g", Env: []corev1.EnvVar{{Name: "A", Value: "b"}}},
		ResourceOverlay: &v1alpha1.ResourceOverlay{StatefulSet: "spec: {minReadySeconds: 5}"},
	}
	cellSpec := edited
	cellSpec.Cell = &v1alpha1.CellSpec{Enabled: true}
	oldStamp := podStampJSON(t, old)
	pending := []v1alpha1.ControllerCondition{{
		Type: v1alpha1.ConditionPodChangePending, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonPodSettingsChanged,
	}}

	cases := []struct {
		name     string
		spec     v1alpha1.ControllerSpec
		status   v1alpha1.ControllerStatus
		stamp    string
		missing  bool
		err      error
		want     metav1.ConditionStatus // empty means no condition
		wantRoll bool
	}{
		{name: "edit waits", spec: edited, stamp: oldStamp, want: metav1.ConditionTrue},
		{name: "removed value waits", spec: v1alpha1.ControllerSpec{}, stamp: oldStamp, want: metav1.ConditionTrue},
		{name: "same settings write no condition", spec: old, stamp: oldStamp},
		{name: "reverted edit clears", spec: old, status: v1alpha1.ControllerStatus{Conditions: pending}, stamp: oldStamp, want: metav1.ConditionFalse},
		{name: "no stamp", spec: edited},
		{name: "missing StatefulSet", spec: edited, missing: true},
		{name: "read error keeps the condition", spec: old, status: v1alpha1.ControllerStatus{Conditions: pending}, stamp: oldStamp, err: errors.New("boom"), want: metav1.ConditionTrue},
		{name: "empty cell rolls", spec: cellSpec, stamp: oldStamp, wantRoll: true},
		{name: "cell with a tenant waits", spec: cellSpec, stamp: oldStamp, want: metav1.ConditionTrue,
			status: v1alpha1.ControllerStatus{Cell: &v1alpha1.CellStatus{Tenants: []string{"ns/a"}}}},
		{name: "cell with a released tenant waits", spec: cellSpec, stamp: oldStamp, want: metav1.ConditionTrue,
			status: v1alpha1.ControllerStatus{Cell: &v1alpha1.CellStatus{AppliedTenants: []string{"a"}}}},
		{name: "cell with a deferred deletion waits", spec: cellSpec, stamp: oldStamp, want: metav1.ConditionTrue,
			status: v1alpha1.ControllerStatus{PendingItemDeletions: []v1alpha1.PendingDeletion{{}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient()
			client.stsPodSettings, client.stsPodSettingsFound, client.stsPodSettingsErr = tc.stamp, !tc.missing, tc.err
			rec := newTestReconciler(client)
			cr := testController("t", "ns", v1alpha1.ControllerPhaseConnected)
			cr.Spec, cr.Status = tc.spec, tc.status
			cr.Status.Phase = v1alpha1.ControllerPhaseConnected
			cr.Status.Conditions = slices.Clone(tc.status.Conditions)

			if got := rec.reconcilePodSettings(context.Background(), cr); got != tc.wantRoll {
				t.Fatalf("reconcilePodSettings() = %v, want %v", got, tc.wantRoll)
			}
			if rolled := cr.Status.Phase == v1alpha1.ControllerPhaseProvisioning; rolled != tc.wantRoll {
				t.Errorf("phase = %s, want a roll: %v", cr.Status.Phase, tc.wantRoll)
			}
			cond := findCondition(cr.Status.Conditions, v1alpha1.ConditionPodChangePending)
			switch {
			case tc.want == "" && cond != nil:
				t.Errorf("condition = %+v, want none", cond)
			case tc.want != "" && (cond == nil || cond.Status != tc.want):
				t.Errorf("condition = %+v, want %s", cond, tc.want)
			}
			if tc.name == "edit waits" && cond != nil {
				for _, want := range []string{"spec.podOverrides, spec.resourceOverlay.statefulSet", "Reprovision", "A restart does not"} {
					if !strings.Contains(cond.Message, want) {
						t.Errorf("message %q does not contain %q", cond.Message, want)
					}
				}
			}
		})
	}
}

// connectedSteady returns a reconciler and a Connected controller whose
// desired state is already delivered, so a plain pass sends nothing.
func connectedSteady(t *testing.T, name string) (*testClient, *Reconciler, *scriptedSendTransport, *v1alpha1.Controller) {
	t.Helper()
	client := newTestClientWithGateBundle()
	client.composedBundles["gate-bundle"].Status.ResolvedHash = "hash-xyz"
	rec, mites := newTestReconcilerForGate(client)
	tr := &scriptedSendTransport{Transport: rec.miteTransport, epoch: 1}
	rec.miteTransport = tr
	cr := newGateCtrl(name, 0, "", nil)
	first := metav1.NewTime(time.Now().Add(-time.Hour))
	cr.Status.FirstConnectedAt = &first
	mites.connect(cr.Name, cr.Namespace)
	for i := 0; i < 2; i++ {
		if err := rec.reconcileController(context.Background(), cr); err != nil {
			t.Fatalf("settle pass %d: %v", i, err)
		}
	}
	if tr.sends != 1 || cr.Status.Phase != v1alpha1.ControllerPhaseConnected {
		t.Fatalf("sends = %d, phase = %s after the settle passes, want 1 and Connected", tr.sends, cr.Status.Phase)
	}
	return client, rec, tr, cr
}

// TestReconcileController_PodChangeWaits asserts that a Connected controller
// keeps its phase on a pod change, and that the next provisioning pass writes
// the StatefulSet with the new stamp and ends the condition.
func TestReconcileController_PodChangeWaits(t *testing.T) {
	client, rec, _, cr := connectedSteady(t, "pod-change")
	client.stsPodSettings, client.stsPodSettingsFound = "{}", true
	cr.Spec.PodOverrides = &v1alpha1.PodOverrides{JvmOpts: "-Xmx2g"}

	if err := rec.reconcileController(context.Background(), cr); err != nil {
		t.Fatalf("connected pass: %v", err)
	}
	if cr.Status.Phase != v1alpha1.ControllerPhaseConnected {
		t.Fatalf("phase = %s after a pod change, want Connected", cr.Status.Phase)
	}
	cond := findCondition(cr.Status.Conditions, v1alpha1.ConditionPodChangePending)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("PodChangePending = %+v, want True", cond)
	}

	cr.Status.Phase = v1alpha1.ControllerPhaseProvisioning
	if err := rec.reconcileController(context.Background(), cr); err != nil {
		t.Fatalf("provisioning pass: %v", err)
	}
	if n := len(client.stsSpecs); n == 0 || client.stsSpecs[n-1].PodSettings["spec.podOverrides"] == "" {
		t.Error("the provisioning pass wrote no stamp for spec.podOverrides")
	}
	cond = findCondition(cr.Status.Conditions, v1alpha1.ConditionPodChangePending)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != v1alpha1.ReasonPodSettingsApplied {
		t.Errorf("PodChangePending = %+v after the write, want False/PodSettingsApplied", cond)
	}
}

// TestReconcile_ReprovisionPushesThenProvisions asserts that Reconcile
// honors a force-reprovision request of a Connected controller: it pushes
// the unchanged desired state again and moves the phase to Provisioning. A
// dangling class blocks provisioning, so the phase then stays Connected.
func TestReconcile_ReprovisionPushesThenProvisions(t *testing.T) {
	for _, tc := range []struct {
		name, class string
		want        v1alpha1.ControllerPhase
	}{
		{name: "no class", want: v1alpha1.ControllerPhaseProvisioning},
		{name: "dangling class", class: "absent", want: v1alpha1.ControllerPhaseConnected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, rec, tr, cr := connectedSteady(t, "reprovision")
			cr.Spec.ClassName = tc.class
			cr.Annotations = map[string]string{annotationForceReprovision: "2026-07-06T00:00:00Z"}
			crdstore.MustSeed(client.store, cr)

			req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: cr.Namespace, Name: cr.Name}}
			if _, err := rec.Reconcile(context.Background(), req); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if tr.sends != 2 {
				t.Errorf("sends = %d after a reprovision, want 2", tr.sends)
			}
			if got := client.statuses[cr.Name]; got != string(tc.want) {
				t.Errorf("persisted phase = %q after a reprovision, want %s", got, tc.want)
			}
		})
	}
}
