package controller

import (
	"context"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

const (
	launcherReleaseNS = "varroa-system"
	launcherAgentNS   = "payments-ns"
)

// launcherTenant returns a placed pipelines Tenant with a fixed UID.
func launcherTenant(name string) *v1alpha1.Tenant {
	return &v1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name)}}
}

// fillToken sets the token of the Secret, as the token controller does.
func fillToken(t *testing.T, cs *fake.Clientset, value string) {
	t.Helper()
	secrets := cs.CoreV1().Secrets(launcherReleaseNS)
	s, err := secrets.Get(context.Background(), tenantLauncherTokenSecretName("payments"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get token secret: %v", err)
	}
	s.Data = map[string][]byte{corev1.ServiceAccountTokenKey: []byte(value)}
	if _, err := secrets.Update(context.Background(), s, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("fill token: %v", err)
	}
}

// writeActions counts the write calls the fake client recorded.
func writeActions(cs *fake.Clientset) int {
	n := 0
	for _, a := range cs.Actions() {
		switch a.GetVerb() {
		case "create", "update", "delete", "patch":
			n++
		}
	}
	return n
}

// TestApplyTenantLauncher_CreatesTheFourObjects proves the four objects of a
// placed Tenant: the names, the namespaces, the labels, the owner reference,
// the subject, and the two rules. The Secret stays in the release namespace.
func TestApplyTenantLauncher_CreatesTheFourObjects(t *testing.T) {
	cs := fake.NewSimpleClientset()
	c := &ClientsetClient{clientset: cs}
	tenant := launcherTenant("payments")
	ctx := context.Background()

	if err := c.ApplyTenantLauncher(ctx, tenant, launcherReleaseNS, launcherAgentNS,
		permittedServiceAccounts(tenant.Name, nil)); err != nil {
		t.Fatalf("ApplyTenantLauncher: %v", err)
	}

	sa, err := cs.CoreV1().ServiceAccounts(launcherReleaseNS).Get(ctx, "varroa-cloud-payments", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get ServiceAccount: %v", err)
	}
	assertLauncherMeta(t, "ServiceAccount", sa.ObjectMeta, tenant)

	role, err := cs.RbacV1().Roles(launcherAgentNS).Get(ctx, "varroa-cloud-payments", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get Role: %v", err)
	}
	assertLauncherMeta(t, "Role", role.ObjectMeta, tenant)
	if len(role.Rules) != 2 {
		t.Errorf("Role rules = %d, want 2: %+v", len(role.Rules), role.Rules)
	}

	rb, err := cs.RbacV1().RoleBindings(launcherAgentNS).Get(ctx, "varroa-cloud-payments", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get RoleBinding: %v", err)
	}
	assertLauncherMeta(t, "RoleBinding", rb.ObjectMeta, tenant)
	wantSubjects := []rbacv1.Subject{{Kind: "ServiceAccount", Name: "varroa-cloud-payments", Namespace: launcherReleaseNS}}
	if !reflect.DeepEqual(rb.Subjects, wantSubjects) {
		t.Errorf("RoleBinding subjects = %+v, want %+v", rb.Subjects, wantSubjects)
	}
	if rb.RoleRef.Name != "varroa-cloud-payments" || rb.RoleRef.Kind != "Role" {
		t.Errorf("RoleBinding roleRef = %+v", rb.RoleRef)
	}

	secret, err := cs.CoreV1().Secrets(launcherReleaseNS).Get(ctx, "varroa-cloud-payments-token", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get token Secret: %v", err)
	}
	assertLauncherMeta(t, "Secret", secret.ObjectMeta, tenant)
	if secret.Type != corev1.SecretTypeServiceAccountToken ||
		secret.Annotations[corev1.ServiceAccountNameKey] != "varroa-cloud-payments" {
		t.Errorf("token Secret type %q annotations %v", secret.Type, secret.Annotations)
	}

	if _, err := cs.CoreV1().Secrets(launcherAgentNS).Get(ctx, "varroa-cloud-payments-token", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("a token Secret exists in the agent namespace: err=%v", err)
	}
}

// assertLauncherMeta checks the labels and the one owner reference of a cloud
// identity object. The owner reference is not a controller reference.
func assertLauncherMeta(t *testing.T, kind string, meta metav1.ObjectMeta, tenant *v1alpha1.Tenant) {
	t.Helper()
	if !tenantOwnsObject(&meta, tenant) {
		t.Errorf("%s is not owned by the Tenant: labels %v owners %v", kind, meta.Labels, meta.OwnerReferences)
	}
	if meta.Labels[v1alpha1.LabelTenantName] != tenant.Name {
		t.Errorf("%s label %s = %q, want %q", kind, v1alpha1.LabelTenantName, meta.Labels[v1alpha1.LabelTenantName], tenant.Name)
	}
	if len(meta.OwnerReferences) != 1 {
		t.Fatalf("%s owner references = %d, want 1", kind, len(meta.OwnerReferences))
	}
	ref := meta.OwnerReferences[0]
	if ref.Controller != nil || ref.BlockOwnerDeletion != nil {
		t.Errorf("%s owner reference sets controller or blockOwnerDeletion: %+v", kind, ref)
	}
	if ref.UID != tenant.UID || ref.Name != tenant.Name {
		t.Errorf("%s owner reference = %+v", kind, ref)
	}
}

// TestApplyTenantLauncher_TwoTenantsOneNamespace proves that two Tenants in one
// agent namespace keep separate identities. Each Role names only its own
// ServiceAccounts.
func TestApplyTenantLauncher_TwoTenantsOneNamespace(t *testing.T) {
	cs := fake.NewSimpleClientset()
	c := &ClientsetClient{clientset: cs}
	ctx := context.Background()
	for _, name := range []string{"payments", "billing"} {
		tenant := launcherTenant(name)
		if err := c.ApplyTenantLauncher(ctx, tenant, launcherReleaseNS, launcherAgentNS,
			permittedServiceAccounts(name, []string{"deployer"})); err != nil {
			t.Fatalf("ApplyTenantLauncher(%s): %v", name, err)
		}
	}
	for _, name := range []string{"payments", "billing"} {
		role, err := cs.RbacV1().Roles(launcherAgentNS).Get(ctx, "varroa-cloud-"+name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get Role of %s: %v", name, err)
		}
		use := role.Rules[1].ResourceNames
		want := []string{"default", "varroa-agent-" + name, "deployer"}
		if !reflect.DeepEqual(use, want) {
			t.Errorf("Role of %s names %v, want %v", name, use, want)
		}
	}
}

// TestApplyTenantLauncher_ForeignObject proves that a foreign object is not
// adopted, for each of the four kinds. The message ends with the owner text.
func TestApplyTenantLauncher_ForeignObject(t *testing.T) {
	foreign := metav1.ObjectMeta{Name: "varroa-cloud-payments", Namespace: launcherReleaseNS}
	cases := map[string]runtime.Object{
		"ServiceAccount": &corev1.ServiceAccount{ObjectMeta: foreign},
		"Role":           &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "varroa-cloud-payments", Namespace: launcherAgentNS}},
		"RoleBinding":    &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "varroa-cloud-payments", Namespace: launcherAgentNS}},
		"Secret":         &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "varroa-cloud-payments-token", Namespace: launcherReleaseNS}},
	}
	for kind, obj := range cases {
		t.Run(kind, func(t *testing.T) {
			cs := fake.NewSimpleClientset(obj)
			c := &ClientsetClient{clientset: cs}
			tenant := launcherTenant("payments")
			err := c.ApplyTenantLauncher(context.Background(), tenant, launcherReleaseNS, launcherAgentNS,
				permittedServiceAccounts(tenant.Name, nil))
			if err == nil || !strings.HasSuffix(err.Error(), "is not owned by this Tenant") {
				t.Fatalf("err = %v, want the not-owned error", err)
			}
			if !strings.Contains(err.Error(), kind) {
				t.Errorf("err %q does not name the kind %s", err, kind)
			}
			// The foreign object keeps its resource: no write reaches its kind.
			resources := map[string]string{
				"ServiceAccount": "serviceaccounts",
				"Role":           "roles",
				"RoleBinding":    "rolebindings",
				"Secret":         "secrets",
			}
			for _, a := range cs.Actions() {
				switch a.GetVerb() {
				case "create", "update", "patch", "delete":
					if a.GetResource().Resource == resources[kind] {
						t.Errorf("a foreign %s was written: %s", kind, a.GetVerb())
					}
				}
			}
		})
	}
}

// TestApplyTenantLauncher_EmptyToken proves that a token that stays empty is
// reported on each tick, and that a filled token writes nothing.
func TestApplyTenantLauncher_EmptyToken(t *testing.T) {
	cs := fake.NewSimpleClientset()
	c := &ClientsetClient{clientset: cs}
	tenant := launcherTenant("payments")
	ctx := context.Background()
	use := permittedServiceAccounts(tenant.Name, nil)

	if err := c.ApplyTenantLauncher(ctx, tenant, launcherReleaseNS, launcherAgentNS, use); err != nil {
		t.Fatalf("first call: %v", err)
	}
	err := c.ApplyTenantLauncher(ctx, tenant, launcherReleaseNS, launcherAgentNS, use)
	if err == nil || !strings.HasSuffix(err.Error(), "the token is still empty") {
		t.Fatalf("second call err = %v, want the empty-token error", err)
	}
	fillToken(t, cs, "value")
	before := writeActions(cs)
	if err := c.ApplyTenantLauncher(ctx, tenant, launcherReleaseNS, launcherAgentNS, use); err != nil {
		t.Fatalf("third call: %v", err)
	}
	// The fill itself is one write, so the third call may add none.
	if after := writeActions(cs); after != before {
		t.Errorf("third call wrote %d objects, want none", after-before)
	}
}

// TestDeleteTenantLauncherObject covers an own object, an absent object, a
// foreign object, and a refused delete.
func TestDeleteTenantLauncherObject(t *testing.T) {
	ctx := context.Background()
	tenant := launcherTenant("payments")

	t.Run("an own object is deleted", func(t *testing.T) {
		cs := fake.NewSimpleClientset()
		c := &ClientsetClient{clientset: cs}
		if err := c.ApplyTenantLauncher(ctx, tenant, launcherReleaseNS, launcherAgentNS, nil); err != nil {
			t.Fatalf("apply: %v", err)
		}
		if err := c.DeleteTenantLauncherObject(ctx, tenant, "Role", "varroa-cloud-payments", launcherAgentNS); err != nil {
			t.Fatalf("delete: %v", err)
		}
		if _, err := cs.RbacV1().Roles(launcherAgentNS).Get(ctx, "varroa-cloud-payments", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Errorf("the Role still exists: %v", err)
		}
	})

	t.Run("an absent object is nil", func(t *testing.T) {
		c := &ClientsetClient{clientset: fake.NewSimpleClientset()}
		if err := c.DeleteTenantLauncherObject(ctx, tenant, "Secret", "varroa-cloud-payments-token", launcherReleaseNS); err != nil {
			t.Errorf("absent object: %v", err)
		}
	})

	t.Run("a foreign object stays and the delete is nil", func(t *testing.T) {
		foreign := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "varroa-cloud-payments", Namespace: launcherAgentNS}}
		cs := fake.NewSimpleClientset(foreign)
		c := &ClientsetClient{clientset: cs}
		if err := c.DeleteTenantLauncherObject(ctx, tenant, "RoleBinding", "varroa-cloud-payments", launcherAgentNS); err != nil {
			t.Errorf("foreign object: %v", err)
		}
		if _, err := cs.RbacV1().RoleBindings(launcherAgentNS).Get(ctx, "varroa-cloud-payments", metav1.GetOptions{}); err != nil {
			t.Errorf("the foreign RoleBinding was deleted: %v", err)
		}
	})

	t.Run("a Forbidden answer is returned as it is", func(t *testing.T) {
		cs := fake.NewSimpleClientset()
		c := &ClientsetClient{clientset: cs}
		if err := c.ApplyTenantLauncher(ctx, tenant, launcherReleaseNS, launcherAgentNS, nil); err != nil {
			t.Fatalf("apply: %v", err)
		}
		cs.PrependReactor("delete", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(corev1.Resource("secrets"), "varroa-cloud-payments-token", nil)
		})
		err := c.DeleteTenantLauncherObject(ctx, tenant, "Secret", "varroa-cloud-payments-token", launcherReleaseNS)
		if !apierrors.IsForbidden(err) {
			t.Errorf("err = %v, want Forbidden", err)
		}
	})
}
