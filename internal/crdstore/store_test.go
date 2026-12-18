package crdstore

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

func TestRegistry_AllTypesResolve(t *testing.T) {
	tests := []struct {
		name string
		gvr  func() (schema.GroupVersionResource, error)
	}{
		{"Controller", GVRFor[v1alpha1.Controller]},
		{"PodTemplate", GVRFor[v1alpha1.PodTemplate]},
		{"CatalogSource", GVRFor[v1alpha1.CatalogSource]},
		{"CatalogItem", GVRFor[v1alpha1.CatalogItem]},
		{"ComposedBundle", GVRFor[v1alpha1.ComposedBundle]},
		{"BroodOperation", GVRFor[v1alpha1.BroodOperation]},
		{"User", GVRFor[v1alpha1.User]},
		{"VarroaRole", GVRFor[v1alpha1.VarroaRole]},
		{"VarroaRoleBinding", GVRFor[v1alpha1.VarroaRoleBinding]},
		{"JenkinsRole", GVRFor[v1alpha1.JenkinsRole]},
		{"JenkinsRoleBinding", GVRFor[v1alpha1.JenkinsRoleBinding]},
		{"ProvisioningDefaults", GVRFor[v1alpha1.ProvisioningDefaults]},
		{"ControllerClass", GVRFor[v1alpha1.ControllerClass]},
		{"JenkinsVersionProfile", GVRFor[v1alpha1.JenkinsVersionProfile]},
		{"Group", GVRFor[v1alpha1.Group]},
		{"Tenant", GVRFor[v1alpha1.Tenant]},
		{"Runner", GVRFor[v1alpha1.Runner]},
		{"UpdateCenter", GVRFor[v1alpha1.UpdateCenter]},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gvr, err := tt.gvr()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gvr.Group != "varroa.dev" || gvr.Version != "v1alpha1" || gvr.Resource == "" {
				t.Errorf("unexpected GVR: %+v", gvr)
			}
		})
	}
}

func TestRegistry_UnregisteredTypeErrors(t *testing.T) {
	type notACRD struct{ metav1.TypeMeta }
	_, err := GVRFor[notACRD]()
	if err == nil {
		t.Fatal("expected error for unregistered type")
	}
}

func TestRoundTrip_Namespaced(t *testing.T) {
	ctx := context.Background()
	f := NewFake()

	want := &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "test-ctrl", Namespace: "test-ns"},
		Spec:       v1alpha1.ControllerSpec{Version: "2.479.1"},
	}
	MustSeed(f, want)

	got, err := Get[v1alpha1.Controller](ctx, f, "test-ctrl", "test-ns")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Spec.Version != want.Spec.Version {
		t.Errorf("spec version = %q, want %q", got.Spec.Version, want.Spec.Version)
	}
}

func TestRoundTrip_ClusterScoped(t *testing.T) {
	ctx := context.Background()
	f := NewFake()

	want := &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "platform-team"},
		Spec: v1alpha1.TenantSpec{
			DisplayName: "Platform Tenant",
			Members:     []string{"alice", "bob"},
		},
	}
	MustSeed(f, want)

	got, err := Get[v1alpha1.Tenant](ctx, f, "platform-team", "")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Spec.DisplayName != want.Spec.DisplayName {
		t.Errorf("display name = %q, want %q", got.Spec.DisplayName, want.Spec.DisplayName)
	}
	if len(got.Spec.Members) != 2 {
		t.Errorf("members len = %d, want 2", len(got.Spec.Members))
	}
}

func TestApply_CreatesWhenAbsent(t *testing.T) {
	ctx := context.Background()
	f := NewFake()

	obj := &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "new-ctrl", Namespace: "ns"},
		Spec:       v1alpha1.ControllerSpec{Version: "1.0"},
	}
	if err := Apply(ctx, f, obj); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	got, err := Get[v1alpha1.Controller](ctx, f, "new-ctrl", "ns")
	if err != nil {
		t.Fatalf("Get after apply: %v", err)
	}
	if got.Spec.Version != "1.0" {
		t.Errorf("version = %q, want %q", got.Spec.Version, "1.0")
	}
}

func TestApply_UpdatesWhenExists(t *testing.T) {
	ctx := context.Background()
	f := NewFake()

	existing := &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "ctrl", Namespace: "ns"},
		Spec:       v1alpha1.ControllerSpec{Version: "1.0"},
	}
	MustSeed(f, existing)

	obj := &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "ctrl", Namespace: "ns"},
		Spec:       v1alpha1.ControllerSpec{Version: "2.0"},
	}
	if err := Apply(ctx, f, obj); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	got, err := Get[v1alpha1.Controller](ctx, f, "ctrl", "ns")
	if err != nil {
		t.Fatalf("Get after apply: %v", err)
	}
	if got.Spec.Version != "2.0" {
		t.Errorf("version = %q, want %q", got.Spec.Version, "2.0")
	}
}

func TestApply_IgnoresPresetResourceVersion(t *testing.T) {
	ctx := context.Background()
	f := NewFake()

	// resourceVersion set by caller should be cleared before Create.
	obj := &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "ctrl", Namespace: "ns", ResourceVersion: "99999"},
		Spec:       v1alpha1.ControllerSpec{Version: "1.0"},
	}
	if err := Apply(ctx, f, obj); err != nil {
		t.Fatalf("Apply with preset RV: %v", err)
	}
	// Should not error — the preset RV was cleared.
}

func TestList_LabelSelector(t *testing.T) {
	ctx := context.Background()
	f := NewFake()

	a := &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", Labels: map[string]string{"env": "prod"}},
		Spec:       v1alpha1.ControllerSpec{Version: "1.0"},
	}
	b := &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "ns", Labels: map[string]string{"env": "dev"}},
		Spec:       v1alpha1.ControllerSpec{Version: "2.0"},
	}
	MustSeed(f, a, b)

	got, err := List[v1alpha1.Controller](ctx, f, "ns", "env=prod")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 result, got %d", len(got))
	}
	if got[0].Name != "a" {
		t.Errorf("expected 'a', got %q", got[0].Name)
	}
}

func TestList_CrossNamespace(t *testing.T) {
	ctx := context.Background()
	f := NewFake()

	a := &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns1"},
		Spec:       v1alpha1.ControllerSpec{Version: "1.0"},
	}
	b := &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "ns2"},
		Spec:       v1alpha1.ControllerSpec{Version: "2.0"},
	}
	MustSeed(f, a, b)

	got, err := List[v1alpha1.Controller](ctx, f, "", "")
	if err != nil {
		t.Fatalf("List cross-ns: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 results, got %d", len(got))
	}
}

func TestPatchStatus_RecordedAndVisible(t *testing.T) {
	ctx := context.Background()
	f := NewFake()

	obj := &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "ctrl", Namespace: "ns"},
		Spec:       v1alpha1.ControllerSpec{Version: "1.0"},
	}
	MustSeed(f, obj)

	status := &v1alpha1.ControllerStatus{Phase: "Connected"}
	if err := PatchStatus[v1alpha1.Controller](ctx, f, "ctrl", "ns", status); err != nil {
		t.Fatalf("PatchStatus: %v", err)
	}

	// Check recorded.
	gvr, _ := GVRFor[v1alpha1.Controller]()
	patches := f.StatusPatches(gvr)
	if len(patches) != 1 {
		t.Fatalf("expected 1 status patch, got %d", len(patches))
	}
	if patches[0].Name != "ctrl" {
		t.Errorf("patch name = %q, want %q", patches[0].Name, "ctrl")
	}

	// Check visible via Get.
	got, err := Get[v1alpha1.Controller](ctx, f, "ctrl", "ns")
	if err != nil {
		t.Fatalf("Get after patch: %v", err)
	}
	if got.Status.Phase != "Connected" {
		t.Errorf("status phase = %q, want %q", got.Status.Phase, "Connected")
	}
}

func TestPatchAnnotations_NilDeletes(t *testing.T) {
	ctx := context.Background()
	f := NewFake()

	obj := &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "ctrl",
			Namespace:   "ns",
			Annotations: map[string]string{"keep": "val", "remove": "old"},
		},
		Spec: v1alpha1.ControllerSpec{Version: "1.0"},
	}
	MustSeed(f, obj)

	ann := map[string]*string{
		"keep":   strPtr("new-val"),
		"remove": nil, // delete
		"add":    strPtr("added"),
	}
	if err := PatchAnnotations[v1alpha1.Controller](ctx, f, "ctrl", "ns", ann); err != nil {
		t.Fatalf("PatchAnnotations: %v", err)
	}

	got, err := Get[v1alpha1.Controller](ctx, f, "ctrl", "ns")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Annotations["keep"] != "new-val" {
		t.Errorf("keep = %q, want %q", got.Annotations["keep"], "new-val")
	}
	if _, ok := got.Annotations["remove"]; ok {
		t.Error("remove key should have been deleted")
	}
	if got.Annotations["add"] != "added" {
		t.Errorf("add = %q, want %q", got.Annotations["add"], "added")
	}
}

func TestDeletionTimestamp_Restored(t *testing.T) {
	ctx := context.Background()
	f := NewFake()

	now := metav1.Now()
	// Directly seed an unstructured with deletionTimestamp set so we test
	// the FromUnstructured restore path.
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "varroa.dev/v1alpha1",
		"kind":       "Controller",
		"metadata": map[string]any{
			"name":              "dying",
			"namespace":         "ns",
			"deletionTimestamp": now.UTC().Format("2006-01-02T15:04:05Z"),
		},
		"spec": map[string]any{},
	}}

	f.mu.Lock()
	gvr, _ := GVRFor[v1alpha1.Controller]()
	if f.objects[gvr] == nil {
		f.objects[gvr] = make(map[string]*unstructured.Unstructured)
	}
	f.objects[gvr]["ns/dying"] = u
	f.mu.Unlock()

	got, err := Get[v1alpha1.Controller](ctx, f, "dying", "ns")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.DeletionTimestamp == nil {
		t.Fatal("DeletionTimestamp should be non-nil")
	}
}

func TestFailNext_SurfacesError(t *testing.T) {
	ctx := context.Background()
	f := NewFake()

	gvr, _ := GVRFor[v1alpha1.Controller]()
	injected := errors.New("injected failure")
	f.FailNext("get", gvr, injected)

	_, err := Get[v1alpha1.Controller](ctx, f, "any", "ns")
	if err == nil {
		t.Fatal("expected injected error")
	}
	if !errors.Is(err, injected) {
		t.Errorf("error = %v, want %v", err, injected)
	}

	// Second call should succeed (one-shot).
	MustSeed(f, &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "any", Namespace: "ns"},
	})
	got, err := Get[v1alpha1.Controller](ctx, f, "any", "ns")
	if err != nil {
		t.Fatalf("second Get after FailNext: %v", err)
	}
	if got.Name != "any" {
		t.Errorf("name = %q, want %q", got.Name, "any")
	}
}

func TestFailAlways_PersistentError(t *testing.T) {
	ctx := context.Background()
	f := NewFake()

	gvr, _ := GVRFor[v1alpha1.Controller]()
	injected := errors.New("persistent failure")
	f.FailAlways("list", gvr, injected)

	_, err := List[v1alpha1.Controller](ctx, f, "", "")
	if err == nil {
		t.Fatal("expected injected error on first call")
	}

	_, err = List[v1alpha1.Controller](ctx, f, "", "")
	if err == nil {
		t.Fatal("expected injected error on second call")
	}
}

// --- helpers ---

func strPtr(s string) *string { return &s }

func seedCASController(t *testing.T, f *Fake) {
	t.Helper()
	MustSeed(f, &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "ctrl", Namespace: "ns", ResourceVersion: "1"},
		Status:     v1alpha1.ControllerStatus{Phase: "Connected", ConfigHash: "old"},
	})
}

// TestUpdate_StaleResourceVersionConflictsAndKeepsTheConcurrentWrite pins that
// Update sends the read resourceVersion, so a write since the read is not
// overwritten.
func TestUpdate_StaleResourceVersionConflictsAndKeepsTheConcurrentWrite(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	MustSeed(f, &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "ns"},
	})

	stale, err := Get[v1alpha1.User](ctx, f, "alice", "ns")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	other, err := Get[v1alpha1.User](ctx, f, "alice", "ns")
	if err != nil {
		t.Fatalf("Get second writer: %v", err)
	}
	other.Annotations = map[string]string{"x": "concurrent"}
	if err := Update(ctx, f, other); err != nil {
		t.Fatalf("concurrent Update: %v", err)
	}

	stale.Spec.Email = "stale@example.com"
	err = Update(ctx, f, stale)
	if !apierrors.IsConflict(err) {
		t.Fatalf("Update with a stale resourceVersion = %v, want Conflict", err)
	}
	got, err := Get[v1alpha1.User](ctx, f, "alice", "ns")
	if err != nil {
		t.Fatalf("Get after conflict: %v", err)
	}
	if got.Annotations["x"] != "concurrent" {
		t.Errorf("concurrent annotation = %q, want %q", got.Annotations["x"], "concurrent")
	}
	if got.Spec.Email == "stale@example.com" {
		t.Errorf("stale write reached the store")
	}
}

// TestMutateStatus_RetriesOnConflictAndKeepsAConcurrentWrite pins that a
// write between the read and the status update makes MutateStatus read
// again, and that the final status holds both writes.
func TestMutateStatus_RetriesOnConflictAndKeepsAConcurrentWrite(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	seedCASController(t, f)
	gvr, _ := GVRFor[v1alpha1.Controller]()
	fired := false
	f.SetAfterGet(gvr, func(ns, name string) {
		if fired {
			return
		}
		fired = true
		if err := f.PatchObjectStatus(ctx, gvr, ns, name, map[string]any{"configHash": "owner"}); err != nil {
			t.Errorf("concurrent patch: %v", err)
		}
	})

	calls := 0
	changed, err := MutateStatus(ctx, f, "ctrl", "ns", func(c *v1alpha1.Controller) (bool, error) {
		calls++
		c.Status.RBACHash = "approve"
		return true, nil
	})
	if err != nil {
		t.Fatalf("MutateStatus: %v", err)
	}
	if !changed {
		t.Fatal("changed = false, want true")
	}
	if calls != 2 {
		t.Fatalf("mutate calls = %d, want 2", calls)
	}
	got, err := Get[v1alpha1.Controller](ctx, f, "ctrl", "ns")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status.ConfigHash != "owner" || got.Status.RBACHash != "approve" {
		t.Fatalf("status = configHash %q rbacHash %q, want owner and approve", got.Status.ConfigHash, got.Status.RBACHash)
	}
	if got.Status.Phase != "Connected" {
		t.Fatalf("phase = %q, want Connected", got.Status.Phase)
	}
}

// TestMutateStatus_NoChangeWritesNothing pins that a mutate that reports no
// change leaves the stored object and its resourceVersion as they are.
func TestMutateStatus_NoChangeWritesNothing(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	seedCASController(t, f)

	changed, err := MutateStatus(ctx, f, "ctrl", "ns", func(*v1alpha1.Controller) (bool, error) {
		return false, nil
	})
	if err != nil || changed {
		t.Fatalf("MutateStatus = %v, %v; want false, nil", changed, err)
	}
	got, _ := Get[v1alpha1.Controller](ctx, f, "ctrl", "ns")
	if got.ResourceVersion != "1" {
		t.Fatalf("resourceVersion = %q, want 1", got.ResourceVersion)
	}
}

// TestMutateStatus_ReturnsTheMutateError pins that a mutate error stops the
// write and reaches the caller.
func TestMutateStatus_ReturnsTheMutateError(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	seedCASController(t, f)
	refused := errors.New("refused")

	changed, err := MutateStatus(ctx, f, "ctrl", "ns", func(*v1alpha1.Controller) (bool, error) {
		return true, refused
	})
	if !errors.Is(err, refused) || changed {
		t.Fatalf("MutateStatus = %v, %v; want false, refused", changed, err)
	}
}

// TestMutateStatus_ReturnsTheConflictAfterTheRetryBudget pins that a status
// write that always conflicts ends with the conflict, not a silent success.
func TestMutateStatus_ReturnsTheConflictAfterTheRetryBudget(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	seedCASController(t, f)
	gvr, _ := GVRFor[v1alpha1.Controller]()
	f.FailAlways("updatestatus", gvr, apierrors.NewConflict(
		schema.GroupResource{Group: gvr.Group, Resource: gvr.Resource}, "ctrl", errors.New("stale")))

	changed, err := MutateStatus(ctx, f, "ctrl", "ns", func(c *v1alpha1.Controller) (bool, error) {
		c.Status.RBACHash = "approve"
		return true, nil
	})
	if !apierrors.IsConflict(err) || changed {
		t.Fatalf("MutateStatus = %v, %v; want false and a conflict", changed, err)
	}
}

// TestFakeUpdateObjectStatus_BumpsResourceVersion pins that a second writer
// that holds the same read loses the precondition.
func TestFakeUpdateObjectStatus_BumpsResourceVersion(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	seedCASController(t, f)

	first, _ := Get[v1alpha1.Controller](ctx, f, "ctrl", "ns")
	second, _ := Get[v1alpha1.Controller](ctx, f, "ctrl", "ns")
	first.Status.ConfigHash = "first"
	if err := UpdateStatus(ctx, f, first); err != nil {
		t.Fatalf("first UpdateStatus: %v", err)
	}
	if first.ResourceVersion != "2" {
		t.Fatalf("resourceVersion after write = %q, want 2", first.ResourceVersion)
	}
	second.Status.ConfigHash = "second"
	if err := UpdateStatus(ctx, f, second); !apierrors.IsConflict(err) {
		t.Fatalf("second UpdateStatus = %v, want a conflict", err)
	}
}

// TestPatchMetaAt_ConflictsOnStaleVersion pins that a metadata patch from a
// stale resourceVersion answers a conflict and changes nothing, and that a
// patch from the current version lands and returns the next version.
func TestPatchMetaAt_ConflictsOnStaleVersion(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	seedCASController(t, f)
	gvr, _ := GVRFor[v1alpha1.Controller]()
	if err := f.PatchObjectStatus(ctx, gvr, "ns", "ctrl", map[string]any{"configHash": "other"}); err != nil {
		t.Fatalf("concurrent patch: %v", err)
	}

	meta := map[string]any{"labels": map[string]any{"k": "v"}}
	if _, err := PatchMetaAt[v1alpha1.Controller](ctx, f, "ctrl", "ns", "1", meta); !apierrors.IsConflict(err) {
		t.Fatalf("stale PatchMetaAt error = %v, want a conflict", err)
	}
	got, err := Get[v1alpha1.Controller](ctx, f, "ctrl", "ns")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Labels["k"] != "" {
		t.Fatalf("label after stale patch = %q, want none", got.Labels["k"])
	}

	rv, err := PatchMetaAt[v1alpha1.Controller](ctx, f, "ctrl", "ns", got.ResourceVersion, meta)
	if err != nil {
		t.Fatalf("current PatchMetaAt: %v", err)
	}
	got, err = Get[v1alpha1.Controller](ctx, f, "ctrl", "ns")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Labels["k"] != "v" {
		t.Fatalf("label = %q, want v", got.Labels["k"])
	}
	if rv != "3" || got.ResourceVersion != "3" {
		t.Fatalf("returned resourceVersion = %q, stored %q, want 3", rv, got.ResourceVersion)
	}
}

// TestPatchMetaAt_NoChangeKeepsVersion pins that a patch that changes
// nothing keeps the resourceVersion, as the apiserver does, so a caller that
// chains its writes keeps a valid version.
func TestPatchMetaAt_NoChangeKeepsVersion(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	MustSeed(f, &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "ctrl", Namespace: "ns", ResourceVersion: "4", Finalizers: []string{"varroa.dev/finalizer"}},
	})
	rv, err := PatchMetaAt[v1alpha1.Controller](ctx, f, "ctrl", "ns", "4",
		map[string]any{"finalizers": []string{"varroa.dev/finalizer"}})
	if err != nil {
		t.Fatalf("PatchMetaAt: %v", err)
	}
	if rv != "4" {
		t.Fatalf("resourceVersion = %q, want 4", rv)
	}
}

// TestMutate_RetriesOnConflictAndKeepsAConcurrentWrite pins that a write
// between the read and the update makes Mutate read again, and that the
// stored object holds both writes.
func TestMutate_RetriesOnConflictAndKeepsAConcurrentWrite(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	MustSeed(f, &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "ns", ResourceVersion: "1"},
	})
	gvr, _ := GVRFor[v1alpha1.User]()
	fired := false
	f.SetAfterGet(gvr, func(ns, name string) {
		if fired {
			return
		}
		fired = true
		if _, err := f.PatchObjectMetaAt(ctx, gvr, ns, name, "1", map[string]any{
			"annotations": map[string]any{"x": "concurrent"},
		}); err != nil {
			t.Errorf("concurrent patch: %v", err)
		}
	})

	calls := 0
	changed, err := Mutate(ctx, f, "alice", "ns", func(u *v1alpha1.User) (bool, error) {
		calls++
		u.Spec.Email = "new@example.com"
		return true, nil
	})
	if err != nil {
		t.Fatalf("Mutate: %v", err)
	}
	if !changed {
		t.Fatal("changed = false, want true")
	}
	if calls != 2 {
		t.Fatalf("mutate calls = %d, want 2", calls)
	}
	got, err := Get[v1alpha1.User](ctx, f, "alice", "ns")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Annotations["x"] != "concurrent" {
		t.Errorf("concurrent annotation = %q, want %q", got.Annotations["x"], "concurrent")
	}
	if got.Spec.Email != "new@example.com" {
		t.Errorf("email = %q, want new@example.com", got.Spec.Email)
	}
}

// TestMutate_NoChangeWritesNothing pins that a mutate that reports no change
// makes no update call.
func TestMutate_NoChangeWritesNothing(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	MustSeed(f, &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "ns", ResourceVersion: "1"},
	})
	gvr, _ := GVRFor[v1alpha1.User]()
	f.FailAlways("update", gvr, errors.New("boom"))

	changed, err := Mutate(ctx, f, "alice", "ns", func(*v1alpha1.User) (bool, error) {
		return false, nil
	})
	if err != nil || changed {
		t.Fatalf("Mutate = %v, %v; want false, nil", changed, err)
	}
	got, _ := Get[v1alpha1.User](ctx, f, "alice", "ns")
	if got.ResourceVersion != "1" {
		t.Fatalf("resourceVersion = %q, want 1", got.ResourceVersion)
	}
}

// TestMutate_NotFoundIsUnwrapped pins that a missing object reaches the
// caller as a NotFound error that apierrors.IsNotFound recognises.
func TestMutate_NotFoundIsUnwrapped(t *testing.T) {
	ctx := context.Background()
	f := NewFake()

	_, err := Mutate(ctx, f, "missing", "ns", func(*v1alpha1.User) (bool, error) {
		return true, nil
	})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("Mutate = %v, want NotFound", err)
	}
}

// TestMutate_MutateErrorStopsWithoutWrite pins that a mutate error stops the
// write and reaches the caller, and that the stored object is unchanged.
func TestMutate_MutateErrorStopsWithoutWrite(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	MustSeed(f, &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "ns", ResourceVersion: "1"},
		Spec:       v1alpha1.UserSpec{Email: "old@example.com"},
	})
	refused := errors.New("refused")

	changed, err := Mutate(ctx, f, "alice", "ns", func(u *v1alpha1.User) (bool, error) {
		u.Spec.Email = "new@example.com"
		return true, refused
	})
	if !errors.Is(err, refused) || changed {
		t.Fatalf("Mutate = %v, %v; want false, refused", changed, err)
	}
	got, _ := Get[v1alpha1.User](ctx, f, "alice", "ns")
	if got.Spec.Email != "old@example.com" || got.ResourceVersion != "1" {
		t.Fatalf("stored = email %q rv %q, want the original", got.Spec.Email, got.ResourceVersion)
	}
}

// TestCreate_WritesBackMetadataOnly asserts Create copies the stored metadata
// back and leaves the caller's status as the caller set it.
func TestCreate_WritesBackMetadataOnly(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	src := &v1alpha1.CatalogItem{
		ObjectMeta: metav1.ObjectMeta{Name: "i", Namespace: "ns"},
		Status:     v1alpha1.CatalogItemStatus{ContentHash: "h1", Valid: true},
	}
	if err := Create(ctx, f, src); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if src.ResourceVersion == "" {
		t.Error("resourceVersion was not written back")
	}
	if src.Generation != 1 {
		t.Errorf("generation = %d, want 1", src.Generation)
	}
	if src.Status.ContentHash != "h1" || !src.Status.Valid {
		t.Errorf("status changed by Create: %+v", src.Status)
	}
}

// TestUpdate_WritesBackMetadataOnly asserts Update on a status-subresource kind
// moves the caller's resourceVersion and keeps the caller's status value.
func TestUpdate_WritesBackMetadataOnly(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	src := &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "cat", Namespace: "ns"},
		Spec:       v1alpha1.CatalogSourceSpec{RepoURL: "https://example.test/a"},
	}
	if err := Create(ctx, f, src); err != nil {
		t.Fatalf("Create: %v", err)
	}
	before := src.ResourceVersion
	src.Spec.RepoURL = "https://example.test/b"
	src.Status.Message = "caller value"
	if err := Update(ctx, f, src); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if src.ResourceVersion == before {
		t.Error("resourceVersion did not move")
	}
	if src.Status.Message != "caller value" {
		t.Errorf("status = %q, want the caller value", src.Status.Message)
	}
}

// deleteOnceAfterGet deletes the object once, right after the first Get of
// gvr that finds it. The delete opens the window between a read and the
// write that follows it.
func deleteOnceAfterGet(f *Fake, gvr schema.GroupVersionResource) {
	fired := false
	f.SetAfterGet(gvr, func(ns, name string) {
		if fired {
			return
		}
		fired = true
		_ = f.DeleteObject(context.Background(), gvr, ns, name)
	})
}

func TestCreateOrMutate_CreatesWhenAbsent(t *testing.T) {
	ctx := context.Background()
	f := NewFake()

	obj := &v1alpha1.Group{
		ObjectMeta: metav1.ObjectMeta{Name: "admins"},
		Spec:       v1alpha1.GroupSpec{Members: []string{"a"}},
	}
	calls := 0
	err := CreateOrMutate(ctx, f, obj, func(*v1alpha1.Group) (bool, error) {
		calls++
		return true, nil
	})
	if err != nil {
		t.Fatalf("CreateOrMutate: %v", err)
	}
	if calls != 0 {
		t.Errorf("mutate calls = %d, want 0", calls)
	}
	got, err := Get[v1alpha1.Group](ctx, f, "admins", "")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !slices.Equal(got.Spec.Members, []string{"a"}) {
		t.Errorf("members = %v, want [a]", got.Spec.Members)
	}
}

func TestCreateOrMutate_MutatesWhenExists(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	MustSeed(f, &v1alpha1.Group{
		ObjectMeta: metav1.ObjectMeta{Name: "admins", Labels: map[string]string{"ops": "true"}},
		Spec:       v1alpha1.GroupSpec{DisplayName: "Ops", Members: []string{"a"}},
	})

	obj := &v1alpha1.Group{
		ObjectMeta: metav1.ObjectMeta{Name: "admins"},
		Spec:       v1alpha1.GroupSpec{Members: []string{"b"}},
	}
	err := CreateOrMutate(ctx, f, obj, func(g *v1alpha1.Group) (bool, error) {
		g.Spec.Members = append(g.Spec.Members, "b")
		return true, nil
	})
	if err != nil {
		t.Fatalf("CreateOrMutate: %v", err)
	}
	got, err := Get[v1alpha1.Group](ctx, f, "admins", "")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !slices.Equal(got.Spec.Members, []string{"a", "b"}) {
		t.Errorf("members = %v, want [a b]", got.Spec.Members)
	}
	if got.Spec.DisplayName != "Ops" || got.Labels["ops"] != "true" {
		t.Errorf("other fields not kept: display=%q labels=%v", got.Spec.DisplayName, got.Labels)
	}
}

func TestCreateOrMutate_RecreatesAfterConcurrentDelete(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	MustSeed(f, &v1alpha1.Group{
		ObjectMeta: metav1.ObjectMeta{Name: "admins"},
		Spec:       v1alpha1.GroupSpec{Members: []string{"old"}},
	})
	gvr, _ := GVRFor[v1alpha1.Group]()
	deleteOnceAfterGet(f, gvr)

	obj := &v1alpha1.Group{
		ObjectMeta: metav1.ObjectMeta{Name: "admins"},
		Spec:       v1alpha1.GroupSpec{Members: []string{"new"}},
	}
	calls := 0
	err := CreateOrMutate(ctx, f, obj, func(g *v1alpha1.Group) (bool, error) {
		calls++
		g.Spec.Members = append(g.Spec.Members, "x")
		return true, nil
	})
	if err != nil {
		t.Fatalf("CreateOrMutate: %v", err)
	}
	if calls != 1 {
		t.Errorf("mutate calls = %d, want 1", calls)
	}
	got, err := Get[v1alpha1.Group](ctx, f, "admins", "")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !slices.Equal(got.Spec.Members, []string{"new"}) {
		t.Errorf("members = %v, want the created shape [new]", got.Spec.Members)
	}
}

func TestCreateOrMutate_ReturnsNotFoundAfterTwoRounds(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	MustSeed(f, &v1alpha1.Group{ObjectMeta: metav1.ObjectMeta{Name: "admins"}})
	gvr, _ := GVRFor[v1alpha1.Group]()
	f.FailAlways("get", gvr, apierrors.NewNotFound(gvr.GroupResource(), "admins"))

	obj := &v1alpha1.Group{ObjectMeta: metav1.ObjectMeta{Name: "admins"}}
	err := CreateOrMutate(ctx, f, obj, func(*v1alpha1.Group) (bool, error) { return true, nil })
	if !apierrors.IsNotFound(err) {
		t.Fatalf("err = %v, want NotFound", err)
	}
}

func TestApply_RecreatesWhenDeletedBeforeUpdate(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	MustSeed(f, &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "ctrl", Namespace: "ns"},
		Spec:       v1alpha1.ControllerSpec{Version: "1.0"},
	})
	gvr, _ := GVRFor[v1alpha1.Controller]()
	deleteOnceAfterGet(f, gvr)

	obj := &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "ctrl", Namespace: "ns"},
		Spec:       v1alpha1.ControllerSpec{Version: "2.0"},
	}
	if err := Apply(ctx, f, obj); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	got, err := Get[v1alpha1.Controller](ctx, f, "ctrl", "ns")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Spec.Version != "2.0" {
		t.Errorf("version = %q, want 2.0", got.Spec.Version)
	}
}

func TestApply_RetriesWhenGetAnswersNotFound(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	MustSeed(f, &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "ctrl", Namespace: "ns"},
		Spec:       v1alpha1.ControllerSpec{Version: "1.0"},
	})
	gvr, _ := GVRFor[v1alpha1.Controller]()
	f.FailNext("get", gvr, apierrors.NewNotFound(gvr.GroupResource(), "ctrl"))

	obj := &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "ctrl", Namespace: "ns"},
		Spec:       v1alpha1.ControllerSpec{Version: "2.0"},
	}
	if err := Apply(ctx, f, obj); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	got, err := Get[v1alpha1.Controller](ctx, f, "ctrl", "ns")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Spec.Version != "2.0" {
		t.Errorf("version = %q, want 2.0", got.Spec.Version)
	}
}

func TestApply_ReturnsNotFoundAfterTwoRounds(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	MustSeed(f, &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "ctrl", Namespace: "ns"},
	})
	gvr, _ := GVRFor[v1alpha1.Controller]()
	f.FailAlways("get", gvr, apierrors.NewNotFound(gvr.GroupResource(), "ctrl"))

	obj := &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "ctrl", Namespace: "ns"},
	}
	err := Apply(ctx, f, obj)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("err = %v, want NotFound", err)
	}
}

func TestFromUnstructured_IgnoresUndeclaredSpecFields(t *testing.T) {
	// A stored object keeps a field that the CRD no longer declares until the next write. The typed read must still decode it.
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "varroa.dev/v1alpha1",
		"kind":       "ProvisioningDefaults",
		"metadata":   map[string]any{"name": "varroa-defaults"},
		"spec": map[string]any{
			"rootDomain":    "example.com",
			"storageSizeGB": int64(100),
			"defaultPlugins": []any{
				map[string]any{"artifactId": "git", "version": "5.0.0"},
			},
		},
	}}
	got, err := fromUnstructured[v1alpha1.ProvisioningDefaults](u)
	if err != nil {
		t.Fatalf("fromUnstructured: %v", err)
	}
	if got.Spec.RootDomain != "example.com" {
		t.Fatalf("RootDomain = %q, want example.com", got.Spec.RootDomain)
	}
}

func TestApplyAt_StaleResourceVersionConflictsAndKeepsTheConcurrentWrite(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	MustSeed(f, &v1alpha1.ProvisioningDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "varroa-defaults"},
		Spec:       v1alpha1.ProvisioningDefaultsSpec{RootDomain: "old.example"},
	})

	stale, err := Get[v1alpha1.ProvisioningDefaults](ctx, f, "varroa-defaults", "")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	other, err := Get[v1alpha1.ProvisioningDefaults](ctx, f, "varroa-defaults", "")
	if err != nil {
		t.Fatalf("Get second writer: %v", err)
	}
	other.Spec.StorageClass = "concurrent"
	if err := Update(ctx, f, other); err != nil {
		t.Fatalf("concurrent Update: %v", err)
	}

	stale.Spec.RootDomain = "stale.example"
	err = ApplyAt(ctx, f, stale)
	if !apierrors.IsConflict(err) {
		t.Fatalf("ApplyAt with a stale resourceVersion = %v, want Conflict", err)
	}
	got, err := Get[v1alpha1.ProvisioningDefaults](ctx, f, "varroa-defaults", "")
	if err != nil {
		t.Fatalf("Get after conflict: %v", err)
	}
	if got.Spec.StorageClass != "concurrent" {
		t.Errorf("concurrent storageClass = %q, want %q", got.Spec.StorageClass, "concurrent")
	}
	if got.Spec.RootDomain == "stale.example" {
		t.Errorf("stale write reached the store")
	}
}

func TestApplyAt_MatchingResourceVersionUpdates(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	MustSeed(f, &v1alpha1.ProvisioningDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "varroa-defaults"},
		Spec:       v1alpha1.ProvisioningDefaultsSpec{RootDomain: "old.example"},
	})

	read, err := Get[v1alpha1.ProvisioningDefaults](ctx, f, "varroa-defaults", "")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	read.Spec.RootDomain = "new.example"
	if err := ApplyAt(ctx, f, read); err != nil {
		t.Fatalf("ApplyAt with the read version: %v", err)
	}
	got, err := Get[v1alpha1.ProvisioningDefaults](ctx, f, "varroa-defaults", "")
	if err != nil {
		t.Fatalf("Get after apply: %v", err)
	}
	if got.Spec.RootDomain != "new.example" {
		t.Errorf("rootDomain = %q, want %q", got.Spec.RootDomain, "new.example")
	}
}

func TestApplyAt_DeletedAfterReadIsConflictAndCreatesNothing(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	MustSeed(f, &v1alpha1.ProvisioningDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "varroa-defaults"},
	})

	read, err := Get[v1alpha1.ProvisioningDefaults](ctx, f, "varroa-defaults", "")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if err := Delete[v1alpha1.ProvisioningDefaults](ctx, f, "varroa-defaults", ""); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	err = ApplyAt(ctx, f, read)
	if !apierrors.IsConflict(err) {
		t.Fatalf("ApplyAt after a delete = %v, want Conflict", err)
	}
	if _, err := Get[v1alpha1.ProvisioningDefaults](ctx, f, "varroa-defaults", ""); !apierrors.IsNotFound(err) {
		t.Errorf("Get after conflict = %v, want NotFound", err)
	}
}

func TestApplyAt_WithoutResourceVersionCreates(t *testing.T) {
	ctx := context.Background()
	f := NewFake()

	obj := &v1alpha1.ProvisioningDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "varroa-defaults"},
		Spec:       v1alpha1.ProvisioningDefaultsSpec{RootDomain: "first.example"},
	}
	if err := ApplyAt(ctx, f, obj); err != nil {
		t.Fatalf("ApplyAt when absent: %v", err)
	}
	if obj.ResourceVersion == "" {
		t.Errorf("created object resourceVersion was not written back")
	}
	got, err := Get[v1alpha1.ProvisioningDefaults](ctx, f, "varroa-defaults", "")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Spec.RootDomain != "first.example" {
		t.Errorf("rootDomain = %q, want %q", got.Spec.RootDomain, "first.example")
	}
}

func TestApplyAt_WithoutResourceVersionConflictsWhenTheObjectExists(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	MustSeed(f, &v1alpha1.ProvisioningDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "varroa-defaults"},
		Spec:       v1alpha1.ProvisioningDefaultsSpec{RootDomain: "stored.example"},
	})

	obj := &v1alpha1.ProvisioningDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "varroa-defaults"},
		Spec:       v1alpha1.ProvisioningDefaultsSpec{RootDomain: "mine.example"},
	}
	err := ApplyAt(ctx, f, obj)
	if !apierrors.IsConflict(err) {
		t.Fatalf("ApplyAt without a version when present = %v, want Conflict", err)
	}
	if !strings.Contains(err.Error(), "created after it was read") {
		t.Errorf("error = %q, want the create-after-read message", err)
	}
	got, err := Get[v1alpha1.ProvisioningDefaults](ctx, f, "varroa-defaults", "")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Spec.RootDomain != "stored.example" {
		t.Errorf("rootDomain = %q, want the stored %q", got.Spec.RootDomain, "stored.example")
	}
}

func TestApplyAtConflictMessage(t *testing.T) {
	created := ApplyAtConflictMessage("role", "viewer", true)
	if !strings.Contains(created, "exists") || !strings.Contains(created, "metadata.resourceVersion") {
		t.Errorf("create-only message = %q, want the exists text", created)
	}
	read := ApplyAtConflictMessage("role", "viewer", false)
	if !strings.Contains(read, "changed or was deleted after it was read") {
		t.Errorf("read message = %q, want the changed-or-deleted text", read)
	}
}

func TestUpdateRequiresResourceVersion(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	MustSeed(f, &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "cat", Namespace: "ns"},
		Spec:       v1alpha1.CatalogSourceSpec{RepoURL: "https://example.test/a"},
	})
	obj := &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "cat", Namespace: "ns"},
		Spec:       v1alpha1.CatalogSourceSpec{RepoURL: "https://example.test/b"},
	}
	if err := Update(ctx, f, obj); err == nil {
		t.Fatal("Update without a resourceVersion succeeded, want an error")
	}
	got, err := Get[v1alpha1.CatalogSource](ctx, f, "cat", "ns")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Spec.RepoURL != "https://example.test/a" {
		t.Errorf("repoURL = %q, want the stored value", got.Spec.RepoURL)
	}
}

func TestDeleteExisting_MissingIsNotFound(t *testing.T) {
	f := NewFake()
	err := DeleteExisting[v1alpha1.Group](context.Background(), f, "g1", "")
	if !apierrors.IsNotFound(err) {
		t.Fatalf("DeleteExisting on a missing name: err = %v, want NotFound", err)
	}
}

func TestDeleteExisting_DeletesExisting(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	MustSeed(f, &v1alpha1.Group{ObjectMeta: metav1.ObjectMeta{Name: "g1"}})
	if err := DeleteExisting[v1alpha1.Group](ctx, f, "g1", ""); err != nil {
		t.Fatalf("DeleteExisting: %v", err)
	}
	gvr, err := GVRFor[v1alpha1.Group]()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.GetObject(ctx, gvr, "", "g1"); !apierrors.IsNotFound(err) {
		t.Fatalf("after delete: Get err = %v, want NotFound", err)
	}
}

func TestDeleteExisting_DeletedAfterReadIsSuccess(t *testing.T) {
	f := NewFake()
	MustSeed(f, &v1alpha1.Group{ObjectMeta: metav1.ObjectMeta{Name: "g1"}})
	gvr, err := GVRFor[v1alpha1.Group]()
	if err != nil {
		t.Fatal(err)
	}
	deleteOnceAfterGet(f, gvr)
	if err := DeleteExisting[v1alpha1.Group](context.Background(), f, "g1", ""); err != nil {
		t.Fatalf("DeleteExisting when a writer deletes after the read: err = %v, want nil", err)
	}
}

func TestDeleteExisting_ReadFailureKeepsObject(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	MustSeed(f, &v1alpha1.Group{ObjectMeta: metav1.ObjectMeta{Name: "g1"}})
	gvr, err := GVRFor[v1alpha1.Group]()
	if err != nil {
		t.Fatal(err)
	}
	f.FailNext("get", gvr, errors.New("boom"))
	err = DeleteExisting[v1alpha1.Group](ctx, f, "g1", "")
	if err == nil || apierrors.IsNotFound(err) {
		t.Fatalf("DeleteExisting with a failing read: err = %v, want a non-NotFound error", err)
	}
	if _, err := f.GetObject(ctx, gvr, "", "g1"); err != nil {
		t.Fatalf("object after a failed read: Get err = %v, want it kept", err)
	}
}

func TestDelete_MissingIsNotAnError(t *testing.T) {
	if err := Delete[v1alpha1.Group](context.Background(), NewFake(), "g1", ""); err != nil {
		t.Fatalf("Delete on a missing name: err = %v, want nil", err)
	}
}
