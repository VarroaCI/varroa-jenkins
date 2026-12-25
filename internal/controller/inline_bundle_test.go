package controller

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

func inlineTestController(name, namespace, uid string, ref *v1alpha1.ComposedBundleRef) *v1alpha1.Controller {
	return &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: types.UID(uid)},
		Spec:       v1alpha1.ControllerSpec{ComposedBundleRef: ref},
	}
}

func inlineTestTenant(ref *v1alpha1.ComposedBundleRef) *v1alpha1.Tenant {
	return &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec:       v1alpha1.TenantSpec{Pipelines: &v1alpha1.TenantPipelinesSpec{ComposedBundleRef: ref}},
	}
}

func prodBundleExists(t *testing.T, store crdstore.Backend) bool {
	t.Helper()
	_, err := crdstore.Get[v1alpha1.ComposedBundle](context.Background(), store, "prod-bundle", "ns1")
	if err != nil && !k8serrors.IsNotFound(err) {
		t.Fatalf("get bundle: %v", err)
	}
	return err == nil
}

func TestFinalizeInlineBundle(t *testing.T) {
	local := &v1alpha1.ComposedBundleRef{Name: "prod-bundle"}
	full := &v1alpha1.ComposedBundleRef{Name: "prod-bundle", Namespace: "ns1"}
	terminating := inlineTestController("prod-2", "ns1", "uid-2", local)
	now := metav1.NewTime(time.Now())
	terminating.DeletionTimestamp = &now
	terminating.Finalizers = []string{finalizerName}

	cases := []struct {
		name   string
		mark   string
		ref    *v1alpha1.ComposedBundleRef
		others []any
		kept   bool
	}{
		{name: "made for this controller", mark: "uid-1", ref: local},
		{name: "reference names the namespace", mark: "uid-1", ref: full},
		{name: "written by a person", ref: local, kept: true},
		{name: "made for an earlier controller of the same name", mark: "uid-0", ref: local, kept: true},
		{name: "controller moved to another bundle", mark: "uid-1", ref: &v1alpha1.ComposedBundleRef{Name: "shared"}, kept: true},
		{name: "controller uses the same name in another namespace", mark: "uid-1", ref: &v1alpha1.ComposedBundleRef{Name: "prod-bundle", Namespace: "ns2"}, kept: true},
		{name: "controller moved to the starter bundle", mark: "uid-1", kept: true},
		{name: "second controller", mark: "uid-1", ref: local, kept: true,
			others: []any{inlineTestController("prod-2", "ns1", "uid-2", local)}},
		{name: "second controller in another namespace", mark: "uid-1", ref: local, kept: true,
			others: []any{inlineTestController("prod", "ns2", "uid-2", full)}},
		{name: "same bundle name in another namespace", mark: "uid-1", ref: local,
			others: []any{inlineTestController("prod", "ns2", "uid-2", local)}},
		{name: "second controller in deletion", mark: "uid-1", ref: local, others: []any{terminating}},
		{name: "tenant", mark: "uid-1", ref: local, kept: true, others: []any{inlineTestTenant(full)}},
		{name: "tenant on another bundle", mark: "uid-1", ref: local,
			others: []any{inlineTestTenant(&v1alpha1.ComposedBundleRef{Name: "prod-bundle", Namespace: "ns2"})}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient()
			cr := inlineTestController("prod", "ns1", "uid-1", tc.ref)
			bundle := &v1alpha1.ComposedBundle{ObjectMeta: metav1.ObjectMeta{Name: "prod-bundle", Namespace: "ns1", UID: "uid-b"}}
			if tc.mark != "" {
				bundle.Annotations = map[string]string{v1alpha1.AnnotationInlineBundleControllerUID: tc.mark}
			}
			crdstore.MustSeed(client.store, append([]any{cr, bundle}, tc.others...)...)
			rec := newTestReconciler(client)

			if err := rec.Finalize(context.Background(), cr); err != nil {
				t.Fatalf("Finalize: %v", err)
			}
			if got := prodBundleExists(t, client.store); got != tc.kept {
				t.Errorf("bundle exists = %v, want %v", got, tc.kept)
			}
		})
	}
}

// A failed read is not the answer "no other user". Finalize keeps the bundle
// and returns the error, so the finalizer stays and the next pass decides.
func TestFinalizeInlineBundleReadFault(t *testing.T) {
	ref := &v1alpha1.ComposedBundleRef{Name: "prod-bundle"}
	cr := inlineTestController("prod", "ns1", "uid-1", ref)
	tenants, err := crdstore.GVRFor[v1alpha1.Tenant]()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, verb string
		gvr        schema.GroupVersionResource
	}{
		{"bundle", "get", composedBundleGVR},
		{"controllers", "list", controllerGVR},
		{"tenants", "list", tenants},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient()
			crdstore.MustSeed(client.store, cr.DeepCopy(), &v1alpha1.ComposedBundle{ObjectMeta: metav1.ObjectMeta{
				Name: "prod-bundle", Namespace: "ns1", UID: "uid-b",
				Annotations: map[string]string{v1alpha1.AnnotationInlineBundleControllerUID: "uid-1"},
			}})
			rec := newTestReconciler(client)
			client.store.FailNext(tc.verb, tc.gvr, errors.New("boom"))
			if err := rec.Finalize(context.Background(), cr); err == nil {
				t.Fatal("Finalize returned nil with a failing read")
			}
			if !prodBundleExists(t, client.store) {
				t.Fatal("Finalize deleted the bundle after a failed read")
			}
			if err := rec.Finalize(context.Background(), cr); err != nil {
				t.Fatalf("second Finalize: %v", err)
			}
			if prodBundleExists(t, client.store) {
				t.Fatal("the second pass kept the bundle")
			}
		})
	}
}

// A bundle write between the read and the delete starts the decision again.
func TestFinalizeInlineBundleDecidesAgainAfterConflict(t *testing.T) {
	client := newTestClient()
	cr := inlineTestController("prod", "ns1", "uid-1", &v1alpha1.ComposedBundleRef{Name: "prod-bundle"})
	crdstore.MustSeed(client.store, cr, &v1alpha1.ComposedBundle{ObjectMeta: metav1.ObjectMeta{
		Name: "prod-bundle", Namespace: "ns1", UID: "uid-b",
		Annotations: map[string]string{v1alpha1.AnnotationInlineBundleControllerUID: "uid-1"},
	}})
	rec := newTestReconciler(client)
	reads := 0
	client.store.SetAfterGet(composedBundleGVR, func(namespace, name string) {
		reads++
		if reads > 1 {
			return
		}
		if err := crdstore.PatchAnnotations[v1alpha1.ComposedBundle](context.Background(), client.store, name, namespace,
			map[string]*string{v1alpha1.AnnotationInlineBundleControllerUID: nil}); err != nil {
			t.Errorf("remove the mark: %v", err)
		}
	})
	if err := rec.Finalize(context.Background(), cr); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if reads != 2 {
		t.Errorf("bundle reads = %d, want 2", reads)
	}
	client.store.SetAfterGet(composedBundleGVR, nil)
	if !prodBundleExists(t, client.store) {
		t.Fatal("Finalize deleted a bundle whose mark a person removed")
	}
}

func TestCommandCRUD_CreateMarksOnlyItsOwnInlineBundle(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing bool
		claimErr error
		patchErr error
		want     string
	}{
		{name: "made by this create", want: "uid-prod"},
		{name: "spec claim failed", claimErr: errors.New("apply timed out"), want: "uid-prod"},
		{name: "equal bundle existed before", existing: true},
		{name: "mark failed", patchErr: errors.New("boom")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ct := newCommandCRUDTest(t)
			ct.client.claimErr = tc.claimErr
			if tc.existing {
				crdstore.MustSeed(ct.store, &v1alpha1.ComposedBundle{ObjectMeta: metav1.ObjectMeta{Name: "prod-bundle", Namespace: "ns1"}})
			}
			if tc.patchErr != nil {
				ct.store.FailAlways("patchmeta", composedBundleGVR, tc.patchErr)
			}
			data := ct.crud.HandleCreate(mustMarshal(t, bus.ControllersCreateRequest{
				Namespace:  "ns1",
				Controller: mustMarshal(t, &v1alpha1.Controller{ObjectMeta: metav1.ObjectMeta{Name: "prod"}}),
				Bundle:     mustMarshal(t, &v1alpha1.ComposedBundleSpec{}),
			}))
			var resp bus.ControllersCreateResponse
			if err := json.Unmarshal(data, &resp); err != nil {
				t.Fatal(err)
			}
			if resp.Code != "" || resp.Item == nil {
				t.Fatalf("create answered code %q, error %q", resp.Code, resp.Error)
			}
			cb, err := crdstore.Get[v1alpha1.ComposedBundle](context.Background(), ct.store, "prod-bundle", "ns1")
			if err != nil {
				t.Fatal(err)
			}
			if got := cb.Annotations[v1alpha1.AnnotationInlineBundleControllerUID]; got != tc.want {
				t.Errorf("mark = %q, want %q", got, tc.want)
			}
		})
	}
}

// hookedCreateClient runs before or after the create of the fake client. A
// lostAnswer replaces the answer of a create that the store kept.
type hookedCreateClient struct {
	*fakeCRUDClient
	before     func()
	lostAnswer error
}

func (h *hookedCreateClient) CreateControllerSpecSSA(ctx context.Context, ns, name string, spec map[string]any, manager string) (*v1alpha1.Controller, error) {
	if h.before != nil {
		h.before()
	}
	cr, err := h.fakeCRUDClient.CreateControllerSpecSSA(ctx, ns, name, spec, manager)
	if err == nil && h.lostAnswer != nil {
		return nil, h.lostAnswer
	}
	return cr, err
}

func TestCommandCRUD_CreateTouchesOnlyItsOwnInlineBundle(t *testing.T) {
	local := &v1alpha1.ComposedBundleRef{Name: "prod-bundle"}
	replace := func(t *testing.T, ct *commandCRUDTest) {
		if err := crdstore.Delete[v1alpha1.ComposedBundle](context.Background(), ct.store, "prod-bundle", "ns1"); err != nil {
			t.Fatal(err)
		}
		crdstore.MustSeed(ct.store, &v1alpha1.ComposedBundle{ObjectMeta: metav1.ObjectMeta{Name: "prod-bundle", Namespace: "ns1", UID: "uid-person"}})
	}
	for _, tc := range []struct {
		name       string
		before     func(t *testing.T, ct *commandCRUDTest)
		createErr  error
		lostAnswer error
		readErr    error
		wantCode   bool
		kept       bool
	}{
		{name: "replaced bundle gets no mark", before: replace, kept: true},
		{name: "rollback keeps a replaced bundle", before: replace, createErr: errors.New("boom"), wantCode: true, kept: true},
		{name: "rollback keeps the bundle of a stored controller", lostAnswer: errors.New("connection lost"), wantCode: true, kept: true},
		{name: "rollback keeps the bundle that an equal create uses", wantCode: true, kept: true,
			before: func(_ *testing.T, ct *commandCRUDTest) {
				ct.seedController(inlineTestController("prod", "ns1", "uid-other", local))
			}},
		{name: "rollback keeps the bundle after a failed read", createErr: errors.New("boom"), readErr: errors.New("read failed"), wantCode: true, kept: true},
		{name: "rollback deletes its own bundle", createErr: errors.New("boom"), wantCode: true},
		{name: "rollback deletes its own bundle after a status write", createErr: errors.New("boom"), wantCode: true,
			before: func(t *testing.T, ct *commandCRUDTest) {
				if err := crdstore.PatchStatus[v1alpha1.ComposedBundle](context.Background(), ct.store, "prod-bundle", "ns1",
					map[string]any{"phase": "Ready"}); err != nil {
					t.Fatal(err)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ct := newCommandCRUDTest(t)
			ct.client.applyErr = tc.createErr
			ct.crud.Client = &hookedCreateClient{fakeCRUDClient: ct.client, lostAnswer: tc.lostAnswer, before: func() {
				if tc.before != nil {
					tc.before(t, ct)
				}
				if tc.readErr != nil {
					ct.store.FailAlways("get", controllerGVR, tc.readErr)
				}
			}}
			data := ct.crud.HandleCreate(mustMarshal(t, bus.ControllersCreateRequest{
				Namespace:  "ns1",
				Controller: mustMarshal(t, &v1alpha1.Controller{ObjectMeta: metav1.ObjectMeta{Name: "prod"}}),
				Bundle:     mustMarshal(t, &v1alpha1.ComposedBundleSpec{}),
			}))
			var resp bus.ControllersCreateResponse
			if err := json.Unmarshal(data, &resp); err != nil {
				t.Fatal(err)
			}
			if (resp.Code != "") != tc.wantCode {
				t.Fatalf("create answered code %q, error %q", resp.Code, resp.Error)
			}
			if got := prodBundleExists(t, ct.store); got != tc.kept {
				t.Fatalf("bundle exists = %v, want %v", got, tc.kept)
			}
			if !tc.kept {
				return
			}
			cb, err := crdstore.Get[v1alpha1.ComposedBundle](context.Background(), ct.store, "prod-bundle", "ns1")
			if err != nil {
				t.Fatal(err)
			}
			if got := cb.Annotations[v1alpha1.AnnotationInlineBundleControllerUID]; got != "" {
				t.Errorf("mark = %q, want none", got)
			}
		})
	}
}

// Finalize decides on the stored reference, never on the copy of its pass.
func TestFinalizeInlineBundleReadsTheControllerAgain(t *testing.T) {
	local := &v1alpha1.ComposedBundleRef{Name: "prod-bundle"}
	for _, tc := range []struct {
		name   string
		stored *v1alpha1.Controller
	}{
		{"reference moved", inlineTestController("prod", "ns1", "uid-1", &v1alpha1.ComposedBundleRef{Name: "shared"})},
		{"controller gone", nil},
		{"controller replaced", inlineTestController("prod", "ns1", "uid-9", local)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient()
			crdstore.MustSeed(client.store, &v1alpha1.ComposedBundle{ObjectMeta: metav1.ObjectMeta{
				Name: "prod-bundle", Namespace: "ns1", UID: "uid-b",
				Annotations: map[string]string{v1alpha1.AnnotationInlineBundleControllerUID: "uid-1"},
			}})
			if tc.stored != nil {
				crdstore.MustSeed(client.store, tc.stored)
			}
			rec := newTestReconciler(client)
			if err := rec.Finalize(context.Background(), inlineTestController("prod", "ns1", "uid-1", local)); err != nil {
				t.Fatalf("Finalize: %v", err)
			}
			if !prodBundleExists(t, client.store) {
				t.Error("Finalize deleted the bundle")
			}
		})
	}
}
