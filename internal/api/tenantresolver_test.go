package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

var resolverClaims = &auth.Claims{Subject: "u"}

// pipelineBinding grants pipelinesRoles()'s "dev" role (pipelines
// read+write) on each named tenant, to subject "u".
func pipelineBinding(name string, tenants ...string) *v1alpha1.VarroaRoleBinding {
	scope := make([]v1alpha1.TenantScope, len(tenants))
	for i, tn := range tenants {
		scope[i] = v1alpha1.TenantScope{Name: tn}
	}
	return &v1alpha1.VarroaRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "u"}},
			RoleRef:  "dev",
			Scope:    &v1alpha1.VarroaRoleBindingScope{Tenants: scope},
		},
	}
}

// resolverAuthorizer builds an Authorizer granting pipelines read+write on
// the named placed-Tenant tenants (rbac.TenantTenant kind).
func resolverAuthorizer(tenants ...string) *Authorizer {
	bindings := []*v1alpha1.VarroaRoleBinding{pipelineBinding("b", tenants...)}
	return NewAuthorizer(testResolver(pipelinesRoles(), bindings), false)
}

// namespaceAuthorizer builds an Authorizer granting pipelines read+write on
// every synthetic controller tenant (rbac.TenantController kind) in the
// named namespaces. A controller tenant's grant path is the binding
// scope's namespace allowlist, not its tenants list.
func namespaceAuthorizer(namespaces ...string) *Authorizer {
	binding := &v1alpha1.VarroaRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "b"},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "u"}},
			RoleRef:  "dev",
			Scope:    &v1alpha1.VarroaRoleBindingScope{Namespaces: namespaces},
		},
	}
	return NewAuthorizer(testResolver(pipelinesRoles(), []*v1alpha1.VarroaRoleBinding{binding}), false)
}

// placedTenantObject builds the unstructured Tenant object design D1 step 1
// reads: spec.pipelines present, and status.placement naming the cell.
func placedTenantObject(name, cluster, cellNamespace, cell string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "varroa.dev/v1alpha1",
		"kind":       "Tenant",
		"metadata":   map[string]any{"name": name},
		"spec": map[string]any{
			"namespaces": []any{cellNamespace},
			"pipelines":  map[string]any{},
		},
		"status": map[string]any{
			"placement": map[string]any{
				"cluster":       cluster,
				"cellNamespace": cellNamespace,
				"cell":          cell,
			},
		},
	}}
}

// placedTenantObjectWithBundle extends placedTenantObject with
// spec.pipelines.composedBundleRef, for a placed Tenant whose own tenant
// bundle, not the cell's, delivers its pipeline templates (design D13).
func placedTenantObjectWithBundle(name, cluster, cellNamespace, cell, bundleNamespace string) *unstructured.Unstructured {
	obj := placedTenantObject(name, cluster, cellNamespace, cell)
	_ = unstructured.SetNestedMap(obj.Object, map[string]any{
		"name":      "bundle-tenant",
		"namespace": bundleNamespace,
	}, "spec", "pipelines", "composedBundleRef")
	return obj
}

// unplacedTenantObject builds a Tenant object carrying neither spec.pipelines
// nor status.placement.cell, so step 2 fans out over spec.namespaces.
func unplacedTenantObject(name string, namespaces ...string) *unstructured.Unstructured {
	nsIface := make([]any, len(namespaces))
	for i, ns := range namespaces {
		nsIface[i] = ns
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "varroa.dev/v1alpha1",
		"kind":       "Tenant",
		"metadata":   map[string]any{"name": name},
		"spec":       map[string]any{"namespaces": nsIface},
	}}
}

// seedTenant stores a Tenant object as given, status included, through the
// unstructured seam. The typed Seed helper is not used, because it cannot
// carry the raw spec.pipelines and status.placement fixtures these tests need.
func seedTenant(t *testing.T, store *crdstore.Fake, obj *unstructured.Unstructured) {
	t.Helper()
	gvr, err := crdstore.GVRFor[v1alpha1.Tenant]()
	if err != nil {
		t.Fatalf("GVRFor[Tenant]: %v", err)
	}
	if err := store.SeedObject(gvr, obj); err != nil {
		t.Fatalf("seed tenant %q: %v", obj.GetName(), err)
	}
}

func clusterController(cluster, namespace, name string) ClusterController {
	return ClusterController{Cluster: cluster, CR: &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
	}}
}

// fakeResolverBrood returns a fixed controller set from ListAll,
// regardless of the namespace and cluster filter arguments — the resolver
// filters client-side.
type fakeResolverBrood struct {
	Brood
	controllers []ClusterController
}

func (f fakeResolverBrood) ListAll(context.Context, string, string) ([]ClusterController, []ClusterFanoutStatus, error) {
	return f.controllers, nil, nil
}

// failListAllBrood fails the test if ListAll is called. Step 1 (a placed
// Tenant) SHALL run no brood-index lookup.
type failListAllBrood struct {
	Brood
	t *testing.T
}

func (f failListAllBrood) ListAll(context.Context, string, string) ([]ClusterController, []ClusterFanoutStatus, error) {
	f.t.Helper()
	f.t.Fatal("ListAll must not be called resolving a placed Tenant")
	return nil, nil, nil
}

// --------------------------------------------------------------------------
// Step 1: a placed Tenant resolves to one tenant, with no brood-index lookup.
// --------------------------------------------------------------------------

func TestTenantResolver_Step1_PlacedTenantResolvesToOneTenant(t *testing.T) {
	store := crdstore.NewFake()
	seedTenant(t, store, placedTenantObject("payments", "core", "varroa-cells", "cell-a"))

	resolver := NewTenantTenantResolver(store, failListAllBrood{t: t}, resolverAuthorizer("payments"))

	refs, err := resolver.Resolve(context.Background(), resolverClaims, "payments")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(refs) != 1 {
		t.Fatalf("got %d refs, want 1", len(refs))
	}
	want := TenantRef{Cluster: "core", Namespace: "varroa-cells", Controller: "cell-a", Tenant: "payments", TenantName: "payments", Folder: "payments"}
	if refs[0] != want {
		t.Errorf("got %+v, want %+v", refs[0], want)
	}
}

// --------------------------------------------------------------------------
// Step 2: a Tenant with no placement fans out over its namespaces' controllers.
// This also covers "a Tenant object that carries neither placement path".
// --------------------------------------------------------------------------

func TestTenantResolver_Step2_UnplacedTenantFansOutOverNamespaces(t *testing.T) {
	store := crdstore.NewFake()
	seedTenant(t, store, unplacedTenantObject("payments", "team-pay"))

	brood := fakeResolverBrood{controllers: []ClusterController{
		clusterController("core", "team-pay", "svc-a"),
		clusterController("core", "team-pay", "svc-b"),
		clusterController("core", "other-ns", "svc-c"), // outside spec.namespaces
	}}
	resolver := NewTenantTenantResolver(store, brood, namespaceAuthorizer("team-pay"))

	refs, err := resolver.Resolve(context.Background(), resolverClaims, "payments")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(refs) != 2 {
		t.Fatalf("got %d refs, want 2: %+v", len(refs), refs)
	}
	tenants := map[string]bool{}
	for _, r := range refs {
		tenants[r.Tenant] = true
		if r.Folder != "" {
			t.Errorf("ref %+v: want empty Folder", r)
		}
	}
	if !tenants["team-pay/svc-a"] || !tenants["team-pay/svc-b"] {
		t.Errorf("got tenants %v, want team-pay/svc-a and team-pay/svc-b", tenants)
	}
}

// --------------------------------------------------------------------------
// Step 3: a controller with no Tenant is its own tenant.
// --------------------------------------------------------------------------

func TestTenantResolver_Step3_ControllerWithNoTenantIsItsOwnTenant(t *testing.T) {
	store := crdstore.NewFake()
	brood := fakeResolverBrood{controllers: []ClusterController{
		clusterController("core", "default", "ci"),
	}}
	resolver := NewTenantTenantResolver(store, brood, namespaceAuthorizer("default"))

	refs, err := resolver.Resolve(context.Background(), resolverClaims, "ci")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(refs) != 1 {
		t.Fatalf("got %d refs, want 1", len(refs))
	}
	want := TenantRef{Cluster: "core", Namespace: "default", Controller: "ci", Tenant: "default/ci", TenantName: "ci", Folder: ""}
	if refs[0] != want {
		t.Errorf("got %+v, want %+v", refs[0], want)
	}
}

// --------------------------------------------------------------------------
// Step 4: two controllers of one name on two clusters is ambiguous, 409.
// --------------------------------------------------------------------------

func TestTenantResolver_Step4_AmbiguousControllerNameIs409(t *testing.T) {
	store := crdstore.NewFake()
	brood := fakeResolverBrood{controllers: []ClusterController{
		clusterController("core", "default", "ci"),
		clusterController("hive-b", "default", "ci"),
	}}
	resolver := NewTenantTenantResolver(store, brood, namespaceAuthorizer("default"))

	_, err := resolver.Resolve(context.Background(), resolverClaims, "ci")
	var serr *ServiceError
	if !errors.As(err, &serr) {
		t.Fatalf("Resolve error = %v, want *ServiceError", err)
	}
	if serr.Status != http.StatusConflict {
		t.Errorf("Status = %d, want %d", serr.Status, http.StatusConflict)
	}
	if !strings.Contains(serr.Message, "core") || !strings.Contains(serr.Message, "hive-b") {
		t.Errorf("message %q does not name both clusters", serr.Message)
	}
}

// --------------------------------------------------------------------------
// Step 5: the merged 404, for an absent tenant and for an unreadable one.
// --------------------------------------------------------------------------

func TestTenantResolver_Step5_AbsentTenantIs404(t *testing.T) {
	store := crdstore.NewFake()
	brood := fakeResolverBrood{}
	resolver := NewTenantTenantResolver(store, brood, namespaceAuthorizer())

	_, err := resolver.Resolve(context.Background(), resolverClaims, "ghost")
	assertNotFound(t, err)
}

func TestTenantResolver_Step5_UnreadableTenantIs404(t *testing.T) {
	store := crdstore.NewFake()
	brood := fakeResolverBrood{controllers: []ClusterController{
		clusterController("core", "default", "ci"),
	}}
	// No tenant read grant: the candidate resolves, but the read check
	// admits nothing, and this must read exactly like an absent tenant.
	resolver := NewTenantTenantResolver(store, brood, namespaceAuthorizer())

	_, err := resolver.Resolve(context.Background(), resolverClaims, "ci")
	assertNotFound(t, err)
}

func TestTenantResolver_FailedTenantReadIs503(t *testing.T) {
	store := crdstore.NewFake()
	gvr, err := crdstore.GVRFor[v1alpha1.Tenant]()
	if err != nil {
		t.Fatalf("GVRFor[Tenant]: %v", err)
	}
	// A GetObject error other than NotFound must not fall through to the
	// synthetic-controller path, and it must not read as an absent tenant.
	// The BFF reads with its own identity, so the error says nothing about
	// the tenant, and the resolver cannot decide.
	store.FailNext("get", gvr, errors.New("forbidden"))
	brood := fakeResolverBrood{controllers: []ClusterController{
		clusterController("core", "default", "payments"),
	}}
	resolver := NewTenantTenantResolver(store, brood, namespaceAuthorizer("default"))

	refs, rerr := resolver.Resolve(context.Background(), resolverClaims, "payments")
	var serr *ServiceError
	if !errors.As(rerr, &serr) || serr.Status != http.StatusServiceUnavailable {
		t.Fatalf("Resolve = %v, %v; want a 503 ServiceError", refs, rerr)
	}
}

// --------------------------------------------------------------------------
// The 20-tenant ceiling.
// --------------------------------------------------------------------------

func TestTenantResolver_TenantOverTheCeilingIs422(t *testing.T) {
	store := crdstore.NewFake()
	seedTenant(t, store, unplacedTenantObject("big", "tenant-big"))

	controllers := make([]ClusterController, 21)
	for i := range controllers {
		name := "svc" + string(rune('a'+i))
		controllers[i] = clusterController("core", "tenant-big", name)
	}
	brood := fakeResolverBrood{controllers: controllers}
	resolver := NewTenantTenantResolver(store, brood, namespaceAuthorizer("tenant-big"))

	_, err := resolver.Resolve(context.Background(), resolverClaims, "big")
	var serr *ServiceError
	if !errors.As(err, &serr) {
		t.Fatalf("Resolve error = %v, want *ServiceError", err)
	}
	if serr.Status != http.StatusUnprocessableEntity {
		t.Errorf("Status = %d, want %d", serr.Status, http.StatusUnprocessableEntity)
	}
	if !strings.Contains(serr.Message, "21") {
		t.Errorf("message %q does not name the count", serr.Message)
	}
}

// --------------------------------------------------------------------------
// ResolveRun's tenant-segment rule.
// --------------------------------------------------------------------------

func TestTenantResolver_ResolveRun_ControllerTenantYieldsControllerName(t *testing.T) {
	resolver := NewTenantTenantResolver(crdstore.NewFake(), fakeResolverBrood{}, resolverAuthorizer())
	run := recordstore.Run{Cluster: "core", Namespace: "team-pay", Cell: "ci", Tenant: "team-pay/ci"}

	ref, err := resolver.ResolveRun(context.Background(), resolverClaims, run)
	if err != nil {
		t.Fatalf("ResolveRun: %v", err)
	}
	want := TenantRef{Cluster: "core", Namespace: "team-pay", Controller: "ci", Tenant: "team-pay/ci", TenantName: "ci", Folder: ""}
	if ref != want {
		t.Errorf("got %+v, want %+v", ref, want)
	}
}

func TestTenantResolver_ResolveRun_PlacedTenantYieldsTenantName(t *testing.T) {
	resolver := NewTenantTenantResolver(crdstore.NewFake(), fakeResolverBrood{}, resolverAuthorizer())
	run := recordstore.Run{Cluster: "core", Namespace: "varroa-cells", Cell: "cell-a", Tenant: "payments"}

	ref, err := resolver.ResolveRun(context.Background(), resolverClaims, run)
	if err != nil {
		t.Fatalf("ResolveRun: %v", err)
	}
	want := TenantRef{Cluster: "core", Namespace: "varroa-cells", Controller: "cell-a", Tenant: "payments", TenantName: "payments", Folder: "payments"}
	if ref != want {
		t.Errorf("got %+v, want %+v", ref, want)
	}
}

// --------------------------------------------------------------------------
// helpers
// --------------------------------------------------------------------------

func assertNotFound(t *testing.T, err error) {
	t.Helper()
	var serr *ServiceError
	if !errors.As(err, &serr) {
		t.Fatalf("error = %v, want *ServiceError", err)
	}
	if serr.Status != http.StatusNotFound {
		t.Errorf("Status = %d, want %d", serr.Status, http.StatusNotFound)
	}
}
