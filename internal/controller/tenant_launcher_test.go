package controller

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// errServiceUnavailable is the refused delete of the drain tests.
var errServiceUnavailable = errors.New("apiserver unavailable")

// launcherClient is the test client of the cloud identity. The cloud identity
// objects are written through a real ClientsetClient on the fake clientset cs,
// and every other call goes to testClient. The pod list and the pod delete
// also go to cs, so the reaper sees the same pods as the identity.
type launcherClient struct {
	*testClient
	cs   *fake.Clientset
	real *ClientsetClient
	// saReadErr, when set, is the error of every ServiceAccount read.
	saReadErr error
}

func (c *launcherClient) GetServiceAccount(ctx context.Context, name, namespace string) (*corev1.ServiceAccount, error) {
	if c.saReadErr != nil {
		return nil, c.saReadErr
	}
	return c.real.GetServiceAccount(ctx, name, namespace)
}

func newLauncherClient() *launcherClient {
	cs := fake.NewSimpleClientset()
	return &launcherClient{testClient: newTenantTestClient(), cs: cs, real: &ClientsetClient{clientset: cs}}
}

func (c *launcherClient) ApplyTenantLauncher(ctx context.Context, tenant *v1alpha1.Tenant, releaseNamespace, agentNamespace string, use []string) error {
	return c.real.ApplyTenantLauncher(ctx, tenant, releaseNamespace, agentNamespace, use)
}

func (c *launcherClient) ApplyTenantLauncherRole(ctx context.Context, tenant *v1alpha1.Tenant, agentNamespace string, use []string) error {
	return c.real.ApplyTenantLauncherRole(ctx, tenant, agentNamespace, use)
}

func (c *launcherClient) DeleteTenantLauncherObject(ctx context.Context, tenant *v1alpha1.Tenant, kind, name, namespace string) error {
	return c.real.DeleteTenantLauncherObject(ctx, tenant, kind, name, namespace)
}

func (c *launcherClient) ListTenantAgentPods(ctx context.Context, namespace string) ([]corev1.Pod, error) {
	return c.real.ListTenantAgentPods(ctx, namespace)
}

func (c *launcherClient) DeletePodWithUID(ctx context.Context, namespace, name string, uid types.UID) error {
	return c.real.DeletePodWithUID(ctx, namespace, name, uid)
}

// newLauncherReconciler builds the reconciler of the cloud identity tests with
// every pipelines setter wired, as newPipelinesTenantReconciler does.
func newLauncherReconciler(c *launcherClient) *TenantReconciler {
	rec := NewTenantReconciler(c, c.store, tenantTestNS, slog.Default())
	rec.SetCellsConfig(CellsConfig{MaxTenantsPerCell: 10})
	rec.SetPipelinesGates("1", "s3://bucket/prefix")
	rec.SetClusterIdentity("core")
	rec.SetPurgeRequester(succeedingPurgeFunc)
	rec.SetSyncAnnouncer(succeedingAnnounceFunc)
	return rec
}

// seedPlacedPayments seeds the Tenant payments on a cell, with its agent
// namespace payments-ns, which the test client knows.
func seedPlacedPayments(c *launcherClient) {
	c.namespaces["payments-ns"] = true
	seedJenkinsVersionProfile(c.testClient)
	seedCellController(c.testClient, nil)
	tenantWith(c.testClient, "payments", v1alpha1.TenantSpec{
		Namespaces: []string{"payments-ns"},
		Pipelines: &v1alpha1.TenantPipelinesSpec{
			Profile:        "jenkins-lts",
			AgentNamespace: "payments-ns",
		},
	}, types.UID("10000000-0000-0000-0000-00000000000a"))
}

// fillPayments fills the token of the cloud identity of payments.
func fillPayments(t *testing.T, c *launcherClient) {
	t.Helper()
	fillToken(t, c.cs, "value")
}

// tenantTickReq is the request of one tick of the Tenant payments.
var tenantTickReq = reconcile.Request{NamespacedName: types.NamespacedName{Name: "payments"}}

// crdstoreTenantGVR returns the resource of the Tenant kind.
func crdstoreTenantGVR() (schema.GroupVersionResource, error) {
	return crdstore.GVRFor[v1alpha1.Tenant]()
}

// conditionOf returns the Tenant condition of condType, or nil.
func conditionOf(status *v1alpha1.TenantStatus, condType string) *v1alpha1.TenantCondition {
	if status == nil {
		return nil
	}
	for i := range status.Conditions {
		if status.Conditions[i].Type == condType {
			return &status.Conditions[i]
		}
	}
	return nil
}

// refuseCreate makes every create of resource answer Forbidden.
func refuseCreate(cs *fake.Clientset, resource string) {
	cs.PrependReactor("create", resource, func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(corev1.Resource(resource), "", nil)
	})
}

// launcherObjectExists reports whether one object of the cloud identity exists.
func launcherObjectExists(cs *fake.Clientset, kind, name, namespace string) bool {
	ctx := context.Background()
	var err error
	switch kind {
	case "ServiceAccount":
		_, err = cs.CoreV1().ServiceAccounts(namespace).Get(ctx, name, metav1.GetOptions{})
	case "Secret":
		_, err = cs.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
	case "Role":
		_, err = cs.RbacV1().Roles(namespace).Get(ctx, name, metav1.GetOptions{})
	case "RoleBinding":
		_, err = cs.RbacV1().RoleBindings(namespace).Get(ctx, name, metav1.GetOptions{})
	}
	return err == nil
}

// TestPermittedServiceAccounts pins the names a tenant cloud may use. The
// default account and the tenant's own agent account are always permitted.
func TestPermittedServiceAccounts(t *testing.T) {
	t.Run("A Tenant with no list has two permitted names", func(t *testing.T) {
		got := permittedServiceAccounts("payments", nil)
		want := []string{"default", "varroa-agent-payments"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("permittedServiceAccounts(nil) = %v, want %v", got, want)
		}
	})
	t.Run("A listed name is added once, sorted, after the two fixed names", func(t *testing.T) {
		got := permittedServiceAccounts("payments", []string{"reporter", "deployer", "default"})
		want := []string{"default", "varroa-agent-payments", "deployer", "reporter"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("permittedServiceAccounts(list) = %v, want %v", got, want)
		}
	})
	t.Run("An empty name is dropped", func(t *testing.T) {
		got := permittedServiceAccounts("payments", []string{"", "deployer"})
		want := []string{"default", "varroa-agent-payments", "deployer"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("permittedServiceAccounts(empty name) = %v, want %v", got, want)
		}
	})
}

// TestTenantLauncherRules pins the rules of the Role of a tenant cloud. A nil
// list gives the pod rule alone, and a list adds the "use" rule.
func TestTenantLauncherRules(t *testing.T) {
	t.Run("nil gives one rule", func(t *testing.T) {
		rules := tenantLauncherRules(nil)
		if len(rules) != 1 {
			t.Fatalf("rules = %d, want 1: %+v", len(rules), rules)
		}
		if !reflect.DeepEqual(rules[0].Resources, []string{"pods", "pods/log", "pods/exec"}) {
			t.Errorf("pod rule resources = %v", rules[0].Resources)
		}
		want := []string{"get", "list", "watch", "create", "delete", "patch", "update"}
		if !reflect.DeepEqual(rules[0].Verbs, want) {
			t.Errorf("pod rule verbs = %v, want %v", rules[0].Verbs, want)
		}
	})
	t.Run("a list gives two rules", func(t *testing.T) {
		rules := tenantLauncherRules([]string{"varroa-agent-payments"})
		if len(rules) != 2 {
			t.Fatalf("rules = %d, want 2: %+v", len(rules), rules)
		}
		use := rules[1]
		if !reflect.DeepEqual(use.Resources, []string{"serviceaccounts"}) ||
			!reflect.DeepEqual(use.Verbs, []string{"use"}) ||
			!reflect.DeepEqual(use.ResourceNames, []string{"varroa-agent-payments"}) {
			t.Errorf("use rule = %+v", use)
		}
	})
}

// TestTenantIdentity_FirstTick proves that the first tick of a placed tenant
// reports a complete cloud identity.
func TestTenantIdentity_FirstTick(t *testing.T) {
	c := newLauncherClient()
	seedPlacedPayments(c)
	rec := newLauncherReconciler(c)
	if _, err := rec.Reconcile(context.Background(), tenantTickReq); err != nil {
		t.Fatalf("tick: %v", err)
	}
	status := lastTenantStatus(c.testClient)
	cond := conditionOf(status, v1alpha1.TenantConditionCloudIdentityReady)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != v1alpha1.TenantReasonCloudIdentityCreated {
		t.Fatalf("CloudIdentityReady = %+v, want True CloudIdentityCreated", cond)
	}
	if cond.LastTransitionTime.IsZero() {
		t.Error("CloudIdentityReady has no transition time")
	}
}

// TestTenantIdentity_SteadyTick proves that a steady tick writes no object and
// makes no second status patch.
func TestTenantIdentity_SteadyTick(t *testing.T) {
	c := newLauncherClient()
	seedPlacedPayments(c)
	rec := newLauncherReconciler(c)
	ctx := context.Background()
	if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	fillPayments(t, c)
	if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	gvr, err := crdstoreTenantGVR()
	if err != nil {
		t.Fatal(err)
	}
	patchesBefore := len(c.store.StatusPatches(gvr))
	actionsBefore := len(c.cs.Actions())
	if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
		t.Fatalf("tick 3: %v", err)
	}
	if got := len(c.store.StatusPatches(gvr)) - patchesBefore; got != 1 {
		t.Errorf("steady tick made %d status patches, want 1", got)
	}
	for _, a := range c.cs.Actions()[actionsBefore:] {
		if a.GetVerb() != "get" && a.GetVerb() != "list" {
			t.Errorf("steady tick wrote %s %s", a.GetVerb(), a.GetResource().Resource)
		}
	}
}

// TestTenantIdentity_RoleForbidden proves that a refused write names its
// object, and that the agent Services still exist.
func TestTenantIdentity_RoleForbidden(t *testing.T) {
	c := newLauncherClient()
	seedPlacedPayments(c)
	refuseCreate(c.cs, "roles")
	rec := newLauncherReconciler(c)
	if _, err := rec.Reconcile(context.Background(), tenantTickReq); err != nil {
		t.Fatalf("tick: %v", err)
	}
	status := lastTenantStatus(c.testClient)
	cond := conditionOf(status, v1alpha1.TenantConditionCloudIdentityReady)
	want := `Role "varroa-cloud-payments" in namespace "payments-ns": `
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != v1alpha1.TenantReasonCloudIdentityFailed ||
		len(cond.Message) < len(want) || cond.Message[:len(want)] != want {
		t.Fatalf("CloudIdentityReady = %+v, want False CloudIdentityFailed naming the Role", cond)
	}
	if _, err := c.cs.CoreV1().Secrets(launcherReleaseNS).Get(context.Background(), "varroa-cloud-payments-token", metav1.GetOptions{}); err == nil {
		t.Error("a token Secret exists after the Role write failed")
	}
	if got := placedReasonOf(status); got == v1alpha1.TenantReasonAgentServiceFailed {
		t.Errorf("Placed reason = %q, want no AgentServiceFailed", got)
	}
	if len(c.tenantServices) == 0 {
		t.Error("the agent Services were not written")
	}

	// The next tick folds the failed identity into the TenantWarnings condition.
	if _, err := rec.Reconcile(context.Background(), tenantTickReq); err != nil {
		t.Fatalf("second tick: %v", err)
	}
	warn := conditionOf(lastTenantStatus(c.testClient), v1alpha1.TenantConditionTenantWarnings)
	if warn == nil || warn.Status != metav1.ConditionTrue || warn.Reason != v1alpha1.TenantReasonCloudIdentityFailed {
		t.Errorf("TenantWarnings = %+v, want True CloudIdentityFailed on the second tick", warn)
	}
}

// TestTenantIdentity_DeletedRoleComesBack proves that a deleted Role is written
// again on the next tick.
func TestTenantIdentity_DeletedRoleComesBack(t *testing.T) {
	c := newLauncherClient()
	seedPlacedPayments(c)
	rec := newLauncherReconciler(c)
	ctx := context.Background()
	if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	if err := c.cs.RbacV1().Roles("payments-ns").Delete(ctx, "varroa-cloud-payments", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete the Role: %v", err)
	}
	if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	if _, err := c.cs.RbacV1().Roles("payments-ns").Get(ctx, "varroa-cloud-payments", metav1.GetOptions{}); err != nil {
		t.Errorf("the Role did not come back: %v", err)
	}
}

// TestTenantIdentity_FailedServiceDrain proves that a failed Service drain does
// not stop the cloud identity. The drain runs after the identity.
func TestTenantIdentity_FailedServiceDrain(t *testing.T) {
	c := newLauncherClient()
	seedEvacuatingMove(c.testClient)
	c.deleteResourceErr = errServiceUnavailable
	c.deleteResourceErrKind = "Service"
	rec := newLauncherReconciler(c)
	// The tick fails on the refused Service delete. The identity is written first.
	_, _ = rec.Reconcile(context.Background(), tenantTickReq)
	for _, check := range []struct{ kind, name, namespace string }{
		{"ServiceAccount", "varroa-cloud-payments", launcherReleaseNS},
		{"Secret", "varroa-cloud-payments-token", launcherReleaseNS},
		{"Role", "varroa-cloud-payments", "payments-ns"},
		{"RoleBinding", "varroa-cloud-payments", "payments-ns"},
	} {
		if !launcherObjectExists(c.cs, check.kind, check.name, check.namespace) {
			t.Errorf("%s %s in %s is missing after a failed drain", check.kind, check.name, check.namespace)
		}
	}
}

// addAgentPod creates a tenant agent pod in namespace. A pod with annotated
// set carries the plugin's last-refresh annotation, which is refreshed at the
// time refreshed.
func addAgentPod(t *testing.T, c *launcherClient, namespace, name string, phase corev1.PodPhase, refreshed time.Time, annotated bool) {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       types.UID("pod-" + namespace + "-" + name),
			Labels: map[string]string{
				v1alpha1.LabelTenantName: "payments",
				agentPodDefaultLabelKey:  agentPodDefaultLabelValue,
				agentPodControllerLabel:  "cloud",
			},
		},
		Status: corev1.PodStatus{Phase: phase},
	}
	if annotated {
		pod.Annotations = map[string]string{
			agentPodLastRefreshAnnot: strconv.FormatInt(refreshed.UnixMilli(), 10),
		}
	}
	if _, err := c.cs.CoreV1().Pods(namespace).Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create pod %s/%s: %v", namespace, name, err)
	}
}

// moveAgentNamespace sets the agent namespace of payments in its spec.
func moveAgentNamespace(t *testing.T, c *launcherClient, namespace string) {
	t.Helper()
	ctx := context.Background()
	tenant, err := crdstore.Get[v1alpha1.Tenant](ctx, c.store, "payments", "")
	if err != nil {
		t.Fatalf("get Tenant: %v", err)
	}
	tenant.Spec.Pipelines.AgentNamespace = namespace
	if err := crdstore.Update(ctx, c.store, tenant); err != nil {
		t.Fatalf("update Tenant: %v", err)
	}
}

// movedTenant places payments in ns-a with one fresh agent pod, and then changes
// the agent namespace to ns-b. The move tick runs, so ns-a is on the list.
func movedTenant(t *testing.T) (*launcherClient, *TenantReconciler) {
	t.Helper()
	c := newLauncherClient()
	for _, ns := range []string{"ns-a", "ns-b", "ns-c"} {
		c.namespaces[ns] = true
	}
	seedJenkinsVersionProfile(c.testClient)
	seedCellController(c.testClient, nil)
	tenantWith(c.testClient, "payments", v1alpha1.TenantSpec{
		Namespaces: []string{"ns-a"},
		Pipelines:  &v1alpha1.TenantPipelinesSpec{Profile: "jenkins-lts", AgentNamespace: "ns-a"},
	}, types.UID("10000000-0000-0000-0000-00000000000b"))
	rec := newLauncherReconciler(c)
	ctx := context.Background()
	if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
		t.Fatalf("placing tick: %v", err)
	}
	fillPayments(t, c)
	addAgentPod(t, c, "ns-a", "agent-1", corev1.PodRunning, time.Now(), true)
	moveAgentNamespace(t, c, "ns-b")
	if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
		t.Fatalf("move tick: %v", err)
	}
	return c, rec
}

// staleList returns the list of old agent namespaces of payments.
func staleList(t *testing.T, c *launcherClient) []string {
	t.Helper()
	return lastTenantStatus(c.testClient).StaleAgentNamespaces
}

// roleRuleCount returns the number of rules of the cloud identity Role in namespace.
func roleRuleCount(t *testing.T, c *launcherClient, namespace string) int {
	t.Helper()
	role, err := c.cs.RbacV1().Roles(namespace).Get(context.Background(), "varroa-cloud-payments", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get Role in %s: %v", namespace, err)
	}
	return len(role.Rules)
}

// TestStaleAgentNamespace_Listed proves that a moved tenant keeps the old
// namespace on the list, and that the Role there drops the use rules.
func TestStaleAgentNamespace_Listed(t *testing.T) {
	c, rec := movedTenant(t)
	if got := staleList(t, c); len(got) != 1 || got[0] != "ns-a" {
		t.Fatalf("stale list = %v, want [ns-a]", got)
	}
	status := lastTenantStatus(c.testClient)
	if status.Pipelines == nil || status.Pipelines.AgentNamespace != "ns-b" {
		t.Errorf("status.pipelines.agentNamespace = %+v, want ns-b", status.Pipelines)
	}
	if got := roleRuleCount(t, c, "ns-a"); got != 1 {
		t.Errorf("Role in ns-a has %d rules, want 1", got)
	}
	_ = rec
}

// TestStaleAgentNamespace_CleanedAfterTheLastPod proves that the old namespace
// leaves the list after its last agent pod ends. A pod with no refresh
// annotation does not keep the namespace on the list.
func TestStaleAgentNamespace_CleanedAfterTheLastPod(t *testing.T) {
	c, rec := movedTenant(t)
	addAgentPod(t, c, "ns-a", "agent-unannotated", corev1.PodRunning, time.Time{}, false)
	if err := c.cs.CoreV1().Pods("ns-a").Delete(context.Background(), "agent-1", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete the last annotated pod: %v", err)
	}
	rec.forgetAgentNamespaceReap("payments", "ns-a")
	if _, err := rec.Reconcile(context.Background(), tenantTickReq); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if got := staleList(t, c); len(got) != 0 {
		t.Errorf("stale list = %v, want none after the last pod", got)
	}
}

// TestStaleAgentNamespace_ChangeBack proves that a change back to the old
// namespace takes it off the list, and restores its two rules.
func TestStaleAgentNamespace_ChangeBack(t *testing.T) {
	c, rec := movedTenant(t)
	moveAgentNamespace(t, c, "ns-a")
	if _, err := rec.Reconcile(context.Background(), tenantTickReq); err != nil {
		t.Fatalf("change-back tick: %v", err)
	}
	for _, ns := range staleList(t, c) {
		if ns == "ns-a" {
			t.Errorf("stale list %v still names ns-a after the change back", staleList(t, c))
		}
	}
	if got := roleRuleCount(t, c, "ns-a"); got != 2 {
		t.Errorf("Role in ns-a has %d rules, want 2", got)
	}
}

// TestStaleAgentNamespace_ReapsAStalePod proves that a stale pod in a namespace
// the tenant left is deleted.
func TestStaleAgentNamespace_ReapsAStalePod(t *testing.T) {
	c, rec := movedTenant(t)
	addAgentPod(t, c, "ns-a", "agent-stale", corev1.PodRunning, time.Now().Add(-46*time.Minute), true)
	rec.forgetAgentNamespaceReap("payments", "ns-a")
	if _, err := rec.Reconcile(context.Background(), tenantTickReq); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if _, err := c.cs.CoreV1().Pods("ns-a").Get(context.Background(), "agent-stale", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the stale pod still exists: %v", err)
	}
}

// TestStaleAgentNamespace_ForeignRole proves that a Role of another owner stays
// in a namespace that the tenant left, and that the namespace leaves the list.
func TestStaleAgentNamespace_ForeignRole(t *testing.T) {
	c, rec := movedTenant(t)
	ctx := context.Background()
	// The pod of ns-a ends, and the Role of the cloud identity is replaced by
	// a Role of another owner.
	if err := c.cs.CoreV1().Pods("ns-a").Delete(ctx, "agent-1", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete pod: %v", err)
	}
	if err := c.cs.RbacV1().Roles("ns-a").Delete(ctx, "varroa-cloud-payments", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete our Role: %v", err)
	}
	foreign := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "varroa-cloud-payments", Namespace: "ns-a"}}
	if _, err := c.cs.RbacV1().Roles("ns-a").Create(ctx, foreign, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create foreign Role: %v", err)
	}
	rec.forgetAgentNamespaceReap("payments", "ns-a")
	if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if _, err := c.cs.RbacV1().Roles("ns-a").Get(ctx, "varroa-cloud-payments", metav1.GetOptions{}); err != nil {
		t.Errorf("the foreign Role was deleted: %v", err)
	}
	if got := staleList(t, c); len(got) != 0 {
		t.Errorf("stale list = %v, want none", got)
	}
}

// TestStaleAgentNamespace_FailedDelete proves that a failed delete keeps the
// namespace on the list, and that a tick with no pod list repeats the result.
func TestStaleAgentNamespace_FailedDelete(t *testing.T) {
	c, rec := movedTenant(t)
	ctx := context.Background()
	if err := c.cs.CoreV1().Pods("ns-a").Delete(ctx, "agent-1", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete pod: %v", err)
	}
	c.cs.PrependReactor("delete", "rolebindings", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("internal error")
	})
	rec.forgetAgentNamespaceReap("payments", "ns-a")
	if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if got := staleList(t, c); len(got) != 1 || got[0] != "ns-a" {
		t.Fatalf("stale list = %v, want [ns-a]", got)
	}
	first := conditionOf(lastTenantStatus(c.testClient), v1alpha1.TenantConditionCloudIdentityReady)
	if first == nil || first.Status != metav1.ConditionFalse || !strings.Contains(first.Message, `RoleBinding "varroa-cloud-payments" in namespace "ns-a"`) {
		t.Fatalf("CloudIdentityReady = %+v, want False naming the RoleBinding", first)
	}

	// The next tick lists no pod, so it repeats the last result.
	if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	second := conditionOf(lastTenantStatus(c.testClient), v1alpha1.TenantConditionCloudIdentityReady)
	if second == nil || second.Message != first.Message {
		t.Errorf("message after the second tick = %+v, want %q", second, first.Message)
	}
	if second != nil && second.LastTransitionTime.Unix() != first.LastTransitionTime.Unix() {
		t.Errorf("transition time moved: %v -> %v", first.LastTransitionTime, second.LastTransitionTime)
	}
}

// TestStaleAgentNamespace_NamespaceGone proves that a namespace that no longer
// exists does not hold the list.
func TestStaleAgentNamespace_NamespaceGone(t *testing.T) {
	c, rec := movedTenant(t)
	ctx := context.Background()
	c.cs.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(corev1.Resource("pods"), "", nil)
	})
	delete(c.namespaces, "ns-a")
	rec.forgetAgentNamespaceReap("payments", "ns-a")
	if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if got := staleList(t, c); len(got) != 0 {
		t.Errorf("stale list = %v, want none for a deleted namespace", got)
	}
}

// TestStaleAgentNamespace_MissingRight proves that a namespace with a missing
// right stays on the list, and that the list clears once the right is back.
func TestStaleAgentNamespace_MissingRight(t *testing.T) {
	c, rec := movedTenant(t)
	ctx := context.Background()
	refuse := true
	c.cs.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		if !refuse {
			return false, nil, nil
		}
		return true, nil, apierrors.NewForbidden(corev1.Resource("pods"), "", nil)
	})
	rec.forgetAgentNamespaceReap("payments", "ns-a")
	if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if got := staleList(t, c); len(got) != 1 || got[0] != "ns-a" {
		t.Fatalf("stale list = %v, want [ns-a]", got)
	}
	cond := conditionOf(lastTenantStatus(c.testClient), v1alpha1.TenantConditionCloudIdentityReady)
	if cond == nil || !strings.HasPrefix(cond.Message, `agent pods in namespace "ns-a": `) {
		t.Fatalf("CloudIdentityReady = %+v, want the agent pods message", cond)
	}

	// The pod ends while the right is missing, so the namespace has no pod left.
	if err := c.cs.CoreV1().Pods("ns-a").Delete(ctx, "agent-1", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete pod: %v", err)
	}
	refuse = false
	rec.forgetAgentNamespaceReap("payments", "ns-a")
	if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
		t.Fatalf("tick after the right is back: %v", err)
	}
	if got := staleList(t, c); len(got) != 0 {
		t.Errorf("stale list = %v, want none after the right is back", got)
	}
}

// TestStaleAgentNamespace_OneFailureDoesNotStopTheOther proves that one failed
// namespace does not hold the other. A failure of the cloud identity comes first
// in the message.
func TestStaleAgentNamespace_OneFailureDoesNotStopTheOther(t *testing.T) {
	c, rec := movedTenant(t)
	ctx := context.Background()
	// ns-a moves to ns-c, and then ns-c moves to ns-b. The list then holds both.
	moveAgentNamespace(t, c, "ns-c")
	if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
		t.Fatalf("tick to ns-c: %v", err)
	}
	moveAgentNamespace(t, c, "ns-b")
	if err := c.cs.CoreV1().Pods("ns-a").Delete(ctx, "agent-1", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete pod: %v", err)
	}
	c.cs.PrependReactor("list", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() != "ns-a" {
			return false, nil, nil
		}
		return true, nil, apierrors.NewForbidden(corev1.Resource("pods"), "", nil)
	})
	refuseCreate(c.cs, "roles")
	rec.forgetAgentNamespaceReap("payments", "ns-a")
	rec.forgetAgentNamespaceReap("payments", "ns-c")
	if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
		t.Fatalf("tick: %v", err)
	}
	got := staleList(t, c)
	if len(got) != 1 || got[0] != "ns-a" {
		t.Fatalf("stale list = %v, want [ns-a] only", got)
	}
	cond := conditionOf(lastTenantStatus(c.testClient), v1alpha1.TenantConditionCloudIdentityReady)
	if cond == nil || !strings.HasPrefix(cond.Message, `Role "varroa-cloud-payments" in namespace "ns-b": `) ||
		!strings.Contains(cond.Message, `agent pods in namespace "ns-a": `) {
		t.Fatalf("CloudIdentityReady = %+v, want the Role message first, then the ns-a message", cond)
	}
}

// startTeardown ends the pipelines spec of payments and deletes its cell, so
// the placement drain ends at once.
func startTeardown(t *testing.T, c *launcherClient) {
	t.Helper()
	ctx := context.Background()
	tenant, err := crdstore.Get[v1alpha1.Tenant](ctx, c.store, "payments", "")
	if err != nil {
		t.Fatalf("get Tenant: %v", err)
	}
	tenant.Spec.Pipelines = nil
	if err := crdstore.Update(ctx, c.store, tenant); err != nil {
		t.Fatalf("update Tenant: %v", err)
	}
	if err := crdstore.Delete[v1alpha1.Controller](ctx, c.store, "cell-a", "cells-ns"); err != nil {
		t.Fatalf("delete cell: %v", err)
	}
}

// tenantHoldsFinalizer reports whether the Tenant payments still holds its
// placement finalizer.
func tenantHoldsFinalizer(t *testing.T, c *launcherClient) bool {
	t.Helper()
	tenant, err := crdstore.Get[v1alpha1.Tenant](context.Background(), c.store, "payments", "")
	if err != nil {
		t.Fatalf("get Tenant: %v", err)
	}
	return containsString(tenant.Finalizers, v1alpha1.TenantFinalizerTenantPlacement)
}

// tickTeardown runs ticks until the finalizer is released, or until five ticks.
func tickTeardown(t *testing.T, c *launcherClient, rec *TenantReconciler) {
	t.Helper()
	for i := 0; i < 5 && tenantHoldsFinalizer(t, c); i++ {
		if _, err := rec.Reconcile(context.Background(), tenantTickReq); err != nil {
			t.Fatalf("teardown tick %d: %v", i+1, err)
		}
	}
}

// TestTeardownIdentity_CleansALeftNamespace proves that the teardown deletes the
// cloud identity in a namespace that the tenant left.
func TestTeardownIdentity_CleansALeftNamespace(t *testing.T) {
	c, rec := movedTenant(t)
	ctx := context.Background()
	if err := c.cs.CoreV1().Pods("ns-a").Delete(ctx, "agent-1", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete pod: %v", err)
	}
	startTeardown(t, c)
	tickTeardown(t, c, rec)
	if tenantHoldsFinalizer(t, c) {
		t.Fatal("the teardown did not release the finalizer")
	}
	if launcherObjectExists(c.cs, "Role", "varroa-cloud-payments", "ns-a") {
		t.Error("the cloud identity Role stays in ns-a")
	}
	if !hasDelete(c, "ServiceAccount", "varroa-agent-payments", "ns-a") ||
		!hasDelete(c, "RoleBinding", "varroa-agent-payments", "ns-a") ||
		!hasDelete(c, "Role", "varroa-agent-payments", "ns-a") {
		t.Errorf("the agent objects of ns-a were not deleted: %+v", c.deletedWithNamespace)
	}
	if !containsString(c.deletedSecrets, "varroa-agent-payments-token") {
		t.Errorf("the token Secret was not deleted: %v", c.deletedSecrets)
	}
}

// hasDelete reports whether DeleteResource was called for the object.
func hasDelete(c *launcherClient, kind, name, namespace string) bool {
	for _, d := range c.deletedWithNamespace {
		if d.kind == kind && d.name == name && d.namespace == namespace {
			return true
		}
	}
	return false
}

// TestTeardownIdentity_ForeignRoleStays proves that a foreign object stays after
// the teardown.
func TestTeardownIdentity_ForeignRoleStays(t *testing.T) {
	c, rec := movedTenant(t)
	ctx := context.Background()
	if err := c.cs.CoreV1().Pods("ns-a").Delete(ctx, "agent-1", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete pod: %v", err)
	}
	if err := c.cs.RbacV1().Roles("ns-a").Delete(ctx, "varroa-cloud-payments", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete our Role: %v", err)
	}
	foreign := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "varroa-cloud-payments", Namespace: "ns-a"}}
	if _, err := c.cs.RbacV1().Roles("ns-a").Create(ctx, foreign, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create foreign Role: %v", err)
	}
	startTeardown(t, c)
	tickTeardown(t, c, rec)
	if _, err := c.cs.RbacV1().Roles("ns-a").Get(ctx, "varroa-cloud-payments", metav1.GetOptions{}); err != nil {
		t.Errorf("the foreign Role was deleted: %v", err)
	}
}

// TestTeardownIdentity_FailedDeleteHoldsTheFinalizer proves that a failed delete
// of the cloud identity holds the finalizer, and that the condition names the
// object. The list keeps the namespace until the delete succeeds.
func TestTeardownIdentity_FailedDeleteHoldsTheFinalizer(t *testing.T) {
	for _, resource := range []string{"secrets", "roles"} {
		t.Run(resource, func(t *testing.T) {
			c := newLauncherClient()
			seedPlacedPayments(c)
			rec := newLauncherReconciler(c)
			ctx := context.Background()
			if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
				t.Fatalf("placing tick: %v", err)
			}
			fillPayments(t, c)

			c.cs.PrependReactor("delete", resource, func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("internal error")
			})
			startTeardown(t, c)
			for i := 0; i < 3; i++ {
				if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
					t.Fatalf("teardown tick %d: %v", i+1, err)
				}
			}
			if !tenantHoldsFinalizer(t, c) {
				t.Fatal("the finalizer was released over a failed delete")
			}
			status := lastTenantStatus(c.testClient)
			if status.Placement != nil || status.Pipelines != nil {
				t.Errorf("placement or pipelines still set: %+v %+v", status.Placement, status.Pipelines)
			}
			if got := staleList(t, c); len(got) != 1 || got[0] != "payments-ns" {
				t.Errorf("stale list = %v, want [payments-ns]", got)
			}
			cond := conditionOf(status, v1alpha1.TenantConditionCloudIdentityReady)
			want := `Secret "varroa-cloud-payments-token" in namespace "varroa-system": `
			if resource == "roles" {
				want = `Role "varroa-cloud-payments" in namespace "payments-ns": `
			}
			if cond == nil || cond.Status != metav1.ConditionFalse || !strings.HasPrefix(cond.Message, want) {
				t.Errorf("CloudIdentityReady = %+v, want False starting with %q", cond, want)
			}

			c.cs.ReactionChain = c.cs.ReactionChain[1:]
			tickTeardown(t, c, rec)
			if tenantHoldsFinalizer(t, c) {
				t.Fatal("the finalizer stays after the refusal ended")
			}
		})
	}
}

// TestTeardownIdentity_WarningStaysWhilePlacementIsNil proves that a failed delete
// keeps its warning on the Tenant while the placement is nil.
func TestTeardownIdentity_WarningStaysWhilePlacementIsNil(t *testing.T) {
	c := newLauncherClient()
	seedPlacedPayments(c)
	rec := newLauncherReconciler(c)
	ctx := context.Background()
	if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
		t.Fatalf("placing tick: %v", err)
	}
	fillPayments(t, c)
	c.cs.PrependReactor("delete", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("internal error")
	})
	startTeardown(t, c)
	for i := 0; i < 3; i++ {
		if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
			t.Fatalf("teardown tick %d: %v", i+1, err)
		}
	}
	status := lastTenantStatus(c.testClient)
	if status.Placement != nil {
		t.Fatalf("placement = %+v, want nil", status.Placement)
	}
	warn := conditionOf(status, v1alpha1.TenantConditionTenantWarnings)
	if warn == nil || warn.Reason != v1alpha1.TenantReasonCloudIdentityFailed {
		t.Errorf("TenantWarnings = %+v, want CloudIdentityFailed while the placement is nil", warn)
	}
}

// TestTeardownIdentity_NamespaceGone proves that a deleted agent namespace does
// not hold the teardown.
func TestTeardownIdentity_NamespaceGone(t *testing.T) {
	c, rec := movedTenant(t)
	for _, verb := range []string{"list", "delete", "get"} {
		for _, resource := range []string{"pods", "roles", "rolebindings"} {
			c.cs.PrependReactor(verb, resource, func(action clienttesting.Action) (bool, runtime.Object, error) {
				if action.GetNamespace() != "ns-a" {
					return false, nil, nil
				}
				return true, nil, apierrors.NewForbidden(corev1.Resource(resource), "", nil)
			})
		}
	}
	delete(c.namespaces, "ns-a")
	startTeardown(t, c)
	if _, err := rec.Reconcile(context.Background(), tenantTickReq); err != nil {
		t.Fatalf("teardown tick: %v", err)
	}
	if tenantHoldsFinalizer(t, c) {
		t.Error("a deleted agent namespace holds the teardown")
	}
}

// TestTeardownIdentity_MissingRight proves that a missing right in an agent
// namespace holds the finalizer until the placement wait ends, and that the log
// names the objects that were left.
func TestTeardownIdentity_MissingRight(t *testing.T) {
	c, _ := movedTenant(t)
	// The reconciler takes the default logger when it is built, so it is built
	// after the capture.
	logs := captureDefaultWarnings(t)
	rec := newLauncherReconciler(c)
	for _, verb := range []string{"list", "delete", "get"} {
		for _, resource := range []string{"pods", "roles", "rolebindings"} {
			c.cs.PrependReactor(verb, resource, func(action clienttesting.Action) (bool, runtime.Object, error) {
				if action.GetNamespace() != "ns-a" {
					return false, nil, nil
				}
				return true, nil, apierrors.NewForbidden(corev1.Resource(resource), "", nil)
			})
		}
	}
	startTeardown(t, c)
	if _, err := rec.Reconcile(context.Background(), tenantTickReq); err != nil {
		t.Fatalf("teardown tick: %v", err)
	}
	if !tenantHoldsFinalizer(t, c) {
		t.Fatal("the first tick released the finalizer over a missing right")
	}

	// The placement wait ends after ten minutes, and the placed condition is then old.
	ctx := context.Background()
	tenant, err := crdstore.Get[v1alpha1.Tenant](ctx, c.store, "payments", "")
	if err != nil {
		t.Fatalf("get Tenant: %v", err)
	}
	_ = tenant
	status := lastTenantStatus(c.testClient)
	for i := range status.Conditions {
		if status.Conditions[i].Type == v1alpha1.TenantConditionPlaced {
			status.Conditions[i].LastTransitionTime = metav1.NewTime(time.Now().Add(-11 * time.Minute))
		}
	}
	if err := crdstore.PatchStatus[v1alpha1.Tenant](ctx, c.store, "payments", "", status); err != nil {
		t.Fatalf("patch status: %v", err)
	}
	if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
		t.Fatalf("teardown tick after the wait: %v", err)
	}
	if tenantHoldsFinalizer(t, c) {
		t.Fatal("the finalizer stays after the placement wait")
	}
	out := logs.String()
	if !strings.Contains(out, "varroa-cloud-payments") || !strings.Contains(out, "ns-a") {
		t.Errorf("the log does not name the left objects: %s", out)
	}
}

// TestSetTenantWarningsCondition_CloudIdentityFailedOutranksItemsHeld proves
// that a failed cloud identity is the reason of the TenantWarnings condition
// over a held folder.
func TestSetTenantWarningsCondition_CloudIdentityFailedOutranksItemsHeld(t *testing.T) {
	cell := &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "cell-a", Namespace: "cells-ns"},
		Status: v1alpha1.ControllerStatus{Cell: &v1alpha1.CellStatus{TenantWarnings: []v1alpha1.TenantWarning{
			{Tenant: "payments", Reason: v1alpha1.TenantReasonItemsHeld, Message: "items held"},
		}}},
	}
	tenant := &v1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "payments"}}
	status := &v1alpha1.TenantStatus{Placement: &v1alpha1.TenantPlacementStatus{Cell: "cell-a", CellNamespace: "cells-ns"}}
	own := []v1alpha1.TenantWarning{{Tenant: "payments", Reason: v1alpha1.TenantReasonCloudIdentityFailed, Message: "the cloud identity is not up to date: x"}}
	rec := &TenantReconciler{}
	rec.setTenantWarningsCondition(status, tenant, map[string]*v1alpha1.Controller{tenantCellKey("cells-ns", "cell-a"): cell}, own)
	cond := conditionOf(status, v1alpha1.TenantConditionTenantWarnings)
	if cond == nil || cond.Reason != v1alpha1.TenantReasonCloudIdentityFailed {
		t.Fatalf("TenantWarnings = %+v, want reason CloudIdentityFailed", cond)
	}
}

// TestSetTenantWarningsCondition_OwnWarningNamesNoCell proves that a warning of
// the Tenant reconciler names no cell, even when two member cells are placed.
func TestSetTenantWarningsCondition_OwnWarningNamesNoCell(t *testing.T) {
	cells := map[string]*v1alpha1.Controller{}
	for _, name := range []string{"cell-a", "cell-b"} {
		cells[tenantCellKey("cells-ns", name)] = &v1alpha1.Controller{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "cells-ns"},
			Status: v1alpha1.ControllerStatus{Cell: &v1alpha1.CellStatus{TenantWarnings: []v1alpha1.TenantWarning{
				{Tenant: "payments", Reason: v1alpha1.TenantReasonItemsHeld, Message: "items held"},
			}}},
		}
	}
	placement := &v1alpha1.TenantPlacementStatus{Cell: "cell-a", CellNamespace: "cells-ns",
		Members: []v1alpha1.TenantMemberStatus{{Cell: "cell-a", CellNamespace: "cells-ns"}, {Cell: "cell-b", CellNamespace: "cells-ns"}}}
	tenant := &v1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "payments"}}
	status := &v1alpha1.TenantStatus{Placement: placement}
	own := []v1alpha1.TenantWarning{{Tenant: "payments", Reason: v1alpha1.TenantReasonCloudIdentityFailed, Message: "the cloud identity is not up to date: x"}}
	rec := &TenantReconciler{}
	rec.setTenantWarningsCondition(status, tenant, cells, own)
	cond := conditionOf(status, v1alpha1.TenantConditionTenantWarnings)
	if cond == nil {
		t.Fatal("no TenantWarnings condition")
	}
	if !strings.HasPrefix(cond.Message, "CloudIdentityFailed: the cloud identity") {
		t.Errorf("message = %q, want the own line with no cell name", cond.Message)
	}
	for _, name := range []string{"cell-a", "cell-b"} {
		if strings.Contains(cond.Message, name) && strings.Index(cond.Message, name) < strings.Index(cond.Message, "CloudIdentityFailed") {
			t.Errorf("the own warning names the cell %s: %q", name, cond.Message)
		}
	}
}

// setListedServiceAccounts replaces the ServiceAccount list of payments.
func setListedServiceAccounts(t *testing.T, c *launcherClient, names ...string) {
	t.Helper()
	ctx := context.Background()
	tenant, err := crdstore.Get[v1alpha1.Tenant](ctx, c.store, "payments", "")
	if err != nil {
		t.Fatalf("get Tenant: %v", err)
	}
	tenant.Spec.Pipelines.ServiceAccounts = names
	if err := crdstore.Update(ctx, c.store, tenant); err != nil {
		t.Fatalf("update Tenant: %v", err)
	}
}

// listedWarnings returns the TenantWarnings condition of payments, or "".
func listedWarnings(t *testing.T, c *launcherClient) string {
	t.Helper()
	cond := conditionOf(lastTenantStatus(c.testClient), v1alpha1.TenantConditionTenantWarnings)
	if cond == nil {
		return ""
	}
	return cond.Message
}

// createsServiceAccount reports whether the client created a ServiceAccount of name.
func createsServiceAccount(c *launcherClient, name string) bool {
	for _, a := range c.cs.Actions() {
		if a.GetVerb() != "create" || a.GetResource().Resource != "serviceaccounts" {
			continue
		}
		if ca, ok := a.(clienttesting.CreateAction); ok {
			if m, ok := ca.GetObject().(metav1.Object); ok && m.GetName() == name {
				return true
			}
		}
	}
	return false
}

// TestTenantIdentity_ListedNames proves that the Role of the cloud identity
// names each permitted ServiceAccount, and that an added name reaches the Role.
func TestTenantIdentity_ListedNames(t *testing.T) {
	c := newLauncherClient()
	seedPlacedPayments(c)
	setListedServiceAccounts(t, c, "deployer")
	rec := newLauncherReconciler(c)
	if _, err := rec.Reconcile(context.Background(), tenantTickReq); err != nil {
		t.Fatalf("tick: %v", err)
	}
	roleNames := func() []string {
		role, err := c.cs.RbacV1().Roles("payments-ns").Get(context.Background(), "varroa-cloud-payments", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get Role: %v", err)
		}
		return role.Rules[1].ResourceNames
	}
	t.Run("The Role names each permitted ServiceAccount", func(t *testing.T) {
		want := []string{"default", "varroa-agent-payments", "deployer"}
		if got := roleNames(); !reflect.DeepEqual(got, want) {
			t.Fatalf("Role names = %v, want %v", got, want)
		}
	})
	t.Run("An administrator adds a name", func(t *testing.T) {
		setListedServiceAccounts(t, c, "deployer", "reporter")
		if _, err := rec.Reconcile(context.Background(), tenantTickReq); err != nil {
			t.Fatalf("tick: %v", err)
		}
		want := []string{"default", "varroa-agent-payments", "deployer", "reporter"}
		if got := roleNames(); !reflect.DeepEqual(got, want) {
			t.Fatalf("Role names = %v, want %v", got, want)
		}
	})
}

// TestListedServiceAccount_Missing proves that a listed ServiceAccount that
// does not exist is reported, that the operator never creates it, and that
// the warning ends when the object exists.
func TestListedServiceAccount_Missing(t *testing.T) {
	c := newLauncherClient()
	seedPlacedPayments(c)
	setListedServiceAccounts(t, c, "deployer")
	rec := newLauncherReconciler(c)
	if _, err := rec.Reconcile(context.Background(), tenantTickReq); err != nil {
		t.Fatalf("tick: %v", err)
	}
	want := `ServiceAccountMissing`
	if got := listedWarnings(t, c); !strings.Contains(got, want) ||
		!strings.Contains(got, `serviceAccount "deployer" does not exist in namespace "payments-ns"`) {
		t.Fatalf("TenantWarnings = %q, want a %s warning for deployer", got, want)
	}
	if createsServiceAccount(c, "deployer") {
		t.Error("the operator created the listed ServiceAccount deployer")
	}
	if _, err := c.cs.CoreV1().ServiceAccounts("payments-ns").Create(context.Background(),
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "deployer", Namespace: "payments-ns"}},
		metav1.CreateOptions{}); err != nil {
		t.Fatalf("create ServiceAccount: %v", err)
	}
	if _, err := rec.Reconcile(context.Background(), tenantTickReq); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if got := listedWarnings(t, c); strings.Contains(got, want) {
		t.Errorf("the warning stays after the object exists: %q", got)
	}
}

// TestListedServiceAccount_ReadError proves that a read error other than
// NotFound is not reported as a missing ServiceAccount.
func TestListedServiceAccount_ReadError(t *testing.T) {
	c := newLauncherClient()
	seedPlacedPayments(c)
	setListedServiceAccounts(t, c, "deployer")
	c.saReadErr = apierrors.NewForbidden(corev1.Resource("serviceaccounts"), "deployer", errServiceUnavailable)
	rec := newLauncherReconciler(c)
	if _, err := rec.Reconcile(context.Background(), tenantTickReq); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if got := listedWarnings(t, c); strings.Contains(got, "ServiceAccountMissing") ||
		strings.Contains(got, "does not exist") {
		t.Errorf("a read error was reported as a missing ServiceAccount: %q", got)
	}
}

// TestListedServiceAccount_IsNeverDeleted proves that a removed name keeps its
// ServiceAccount and its RoleBinding after a teardown.
func TestListedServiceAccount_IsNeverDeleted(t *testing.T) {
	c := newLauncherClient()
	seedPlacedPayments(c)
	setListedServiceAccounts(t, c, "deployer")
	ctx := context.Background()
	if _, err := c.cs.CoreV1().ServiceAccounts("payments-ns").Create(ctx,
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "deployer", Namespace: "payments-ns"}},
		metav1.CreateOptions{}); err != nil {
		t.Fatalf("create ServiceAccount: %v", err)
	}
	if _, err := c.cs.RbacV1().RoleBindings("payments-ns").Create(ctx,
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "deployer", Namespace: "payments-ns"}},
		metav1.CreateOptions{}); err != nil {
		t.Fatalf("create RoleBinding: %v", err)
	}
	rec := newLauncherReconciler(c)
	if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
		t.Fatalf("tick: %v", err)
	}
	setListedServiceAccounts(t, c)
	if _, err := rec.Reconcile(ctx, tenantTickReq); err != nil {
		t.Fatalf("tick: %v", err)
	}
	startTeardown(t, c)
	tickTeardown(t, c, rec)
	if !launcherObjectExists(c.cs, "ServiceAccount", "deployer", "payments-ns") {
		t.Error("the teardown deleted the listed ServiceAccount deployer")
	}
	if _, err := c.cs.RbacV1().RoleBindings("payments-ns").Get(ctx, "deployer", metav1.GetOptions{}); err != nil {
		t.Errorf("the teardown deleted the RoleBinding deployer: %v", err)
	}
}

// TestSetTenantWarningsCondition_ServiceAccountMissingRank proves the rank of
// ServiceAccountMissing: it ranks below a skipped pod template and above a
// skipped credential.
func TestSetTenantWarningsCondition_ServiceAccountMissingRank(t *testing.T) {
	tenant := &v1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "payments"}}
	missing := v1alpha1.TenantWarning{Tenant: "payments", Reason: v1alpha1.TenantReasonServiceAccountMissing, Message: "x"}
	t.Run("A missing ServiceAccount ranks below a skipped pod template", func(t *testing.T) {
		status := &v1alpha1.TenantStatus{Placement: &v1alpha1.TenantPlacementStatus{Cell: "cell-a", CellNamespace: "cells-ns"}}
		own := []v1alpha1.TenantWarning{missing,
			{Tenant: "payments", Reason: v1alpha1.TenantReasonPodTemplateSkipped, Message: "y"}}
		rec := &TenantReconciler{}
		rec.setTenantWarningsCondition(status, tenant, nil, own)
		if cond := conditionOf(status, v1alpha1.TenantConditionTenantWarnings); cond == nil || cond.Reason != v1alpha1.TenantReasonPodTemplateSkipped {
			t.Fatalf("TenantWarnings = %+v, want reason PodTemplateSkipped", cond)
		}
	})
	t.Run("A missing ServiceAccount ranks above a skipped credential", func(t *testing.T) {
		status := &v1alpha1.TenantStatus{Placement: &v1alpha1.TenantPlacementStatus{Cell: "cell-a", CellNamespace: "cells-ns"}}
		cell := &v1alpha1.Controller{
			ObjectMeta: metav1.ObjectMeta{Name: "cell-a", Namespace: "cells-ns"},
			Status: v1alpha1.ControllerStatus{Cell: &v1alpha1.CellStatus{TenantWarnings: []v1alpha1.TenantWarning{
				{Tenant: "payments", Reason: v1alpha1.TenantReasonCredentialSkipped, Message: "z"},
			}}},
		}
		rec := &TenantReconciler{}
		rec.setTenantWarningsCondition(status, tenant,
			map[string]*v1alpha1.Controller{tenantCellKey("cells-ns", "cell-a"): cell}, []v1alpha1.TenantWarning{missing})
		if cond := conditionOf(status, v1alpha1.TenantConditionTenantWarnings); cond == nil || cond.Reason != v1alpha1.TenantReasonServiceAccountMissing {
			t.Fatalf("TenantWarnings = %+v, want reason ServiceAccountMissing", cond)
		}
	})
}

// TestTenantIdentity_ReleaseNamespace proves that a tenant whose agent namespace
// is the release namespace gets no "use" rule there. The placement stays, and
// both the Placed condition and the TenantWarnings condition name the reason.
func TestTenantIdentity_ReleaseNamespace(t *testing.T) {
	c := newLauncherClient()
	seedPlacedPayments(c)
	c.namespaces[tenantTestNS] = true
	rec := newLauncherReconciler(c)
	if _, err := rec.Reconcile(context.Background(), tenantTickReq); err != nil {
		t.Fatalf("tick: %v", err)
	}
	role, err := c.cs.RbacV1().Roles("payments-ns").Get(context.Background(), "varroa-cloud-payments", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get Role: %v", err)
	}
	if len(role.Rules) != 2 {
		t.Fatalf("start: Role in payments-ns has %d rules, want 2", len(role.Rules))
	}

	t.Run("The release namespace has no use rule", func(t *testing.T) {
		// Keep the placed status of the first tick and change only the spec.
		cur := c.tenants["payments"]
		cur.Spec.Namespaces = []string{tenantTestNS}
		cur.Spec.Pipelines.AgentNamespace = tenantTestNS
		cur.Status = *lastTenantStatus(c.testClient)
		crdstore.MustSeed(c.store, cur)
		if _, err := rec.Reconcile(context.Background(), tenantTickReq); err != nil {
			t.Fatalf("tick: %v", err)
		}
		role, err := c.cs.RbacV1().Roles(tenantTestNS).Get(context.Background(), "varroa-cloud-payments", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get Role: %v", err)
		}
		if len(role.Rules) != 1 {
			t.Fatalf("Role in the release namespace has %d rules, want 1", len(role.Rules))
		}
		for _, r := range role.Rules {
			for _, verb := range r.Verbs {
				if verb == "use" {
					t.Fatal("Role in the release namespace grants use")
				}
			}
		}
		status := lastTenantStatus(c.testClient)
		placed := conditionOf(status, v1alpha1.TenantConditionPlaced)
		if placed == nil || placed.Reason != v1alpha1.TenantReasonAgentNamespaceReserved {
			t.Fatalf("Placed = %+v, want reason AgentNamespaceReserved", placed)
		}
		warnings := conditionOf(status, v1alpha1.TenantConditionTenantWarnings)
		if warnings == nil || warnings.Reason != v1alpha1.TenantReasonAgentNamespaceReserved {
			t.Fatalf("TenantWarnings = %+v, want reason AgentNamespaceReserved", warnings)
		}
		if status.Placement == nil {
			t.Fatal("the refusal removed the existing placement")
		}
	})
}
