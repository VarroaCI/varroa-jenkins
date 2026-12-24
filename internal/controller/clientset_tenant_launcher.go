package controller

import (
	"context"
	"fmt"
	"log/slog"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// tenantLauncherMeta returns the metadata of one object of the cloud identity.
func tenantLauncherMeta(tenant *v1alpha1.Tenant, name, namespace string) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name:            name,
		Namespace:       namespace,
		Labels:          tenantChildLabels(tenant),
		OwnerReferences: []metav1.OwnerReference{tenantLauncherOwnerRef(tenant)},
	}
}

// ApplyTenantLauncher writes the four objects of the cloud identity of tenant.
// The ServiceAccount and the token Secret live in releaseNamespace. The Role
// and the RoleBinding live in agentNamespace, and the RoleBinding names the
// ServiceAccount of releaseNamespace as its subject. It stops at the first
// error.
func (c *ClientsetClient) ApplyTenantLauncher(ctx context.Context, tenant *v1alpha1.Tenant, releaseNamespace, agentNamespace string, use []string) error {
	if err := c.applyTenantLauncherServiceAccount(ctx, tenant, releaseNamespace); err != nil {
		return err
	}
	if err := c.ApplyTenantLauncherRole(ctx, tenant, agentNamespace, use); err != nil {
		return err
	}
	if err := c.applyTenantLauncherRoleBinding(ctx, tenant, releaseNamespace, agentNamespace); err != nil {
		return err
	}
	return c.applyTenantLauncherToken(ctx, tenant, releaseNamespace)
}

// launcherOwnerTest reads the object of kind and name. It returns nil when the
// object is absent or owned by tenant. It returns the not-owned error when
// another owner holds the object, and an error when the read fails.
func (c *ClientsetClient) launcherOwnerTest(ctx context.Context, kind string, tenant *v1alpha1.Tenant, name, namespace string) error {
	existing, err := c.getLauncherObject(ctx, kind, name, namespace)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return objectError(kind, name, namespace, err)
	}
	if !tenantOwnsObject(existing, tenant) {
		return notOwnedError(kind, name, namespace)
	}
	return nil
}

// getLauncherObject reads one object of the cloud identity by its kind.
func (c *ClientsetClient) getLauncherObject(ctx context.Context, kind, name, namespace string) (metav1.Object, error) {
	switch kind {
	case "ServiceAccount":
		return c.clientset.CoreV1().ServiceAccounts(namespace).Get(ctx, name, metav1.GetOptions{})
	case "Secret":
		return c.clientset.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
	case "Role":
		return c.clientset.RbacV1().Roles(namespace).Get(ctx, name, metav1.GetOptions{})
	case "RoleBinding":
		return c.clientset.RbacV1().RoleBindings(namespace).Get(ctx, name, metav1.GetOptions{})
	default:
		return nil, fmt.Errorf("unknown cloud identity kind %q", kind)
	}
}

// applyTenantLauncherServiceAccount creates the ServiceAccount, or updates its
// owner reference when that reference differs. No other case writes.
func (c *ClientsetClient) applyTenantLauncherServiceAccount(ctx context.Context, tenant *v1alpha1.Tenant, namespace string) error {
	name := tenantLauncherName(tenant.Name)
	if err := c.launcherOwnerTest(ctx, "ServiceAccount", tenant, name, namespace); err != nil {
		return err
	}
	sas := c.clientset.CoreV1().ServiceAccounts(namespace)
	want := tenantLauncherMeta(tenant, name, namespace)
	existing, err := sas.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if _, err := sas.Create(ctx, &corev1.ServiceAccount{ObjectMeta: want}, metav1.CreateOptions{}); err != nil {
			return objectError("ServiceAccount", name, namespace, err)
		}
		return nil
	}
	if err != nil {
		return objectError("ServiceAccount", name, namespace, err)
	}
	if equality.Semantic.DeepEqual(existing.OwnerReferences, want.OwnerReferences) {
		return nil
	}
	updated := existing.DeepCopy()
	updated.OwnerReferences = want.OwnerReferences
	if _, err := sas.Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
		return objectError("ServiceAccount", name, namespace, err)
	}
	return nil
}

// ApplyTenantLauncherRole converges the Role of the cloud identity in
// agentNamespace. A nil list gives the pod rule alone, which cleanup uses for
// a namespace the Tenant left.
func (c *ClientsetClient) ApplyTenantLauncherRole(ctx context.Context, tenant *v1alpha1.Tenant, agentNamespace string, use []string) error {
	name := tenantLauncherName(tenant.Name)
	if err := c.launcherOwnerTest(ctx, "Role", tenant, name, agentNamespace); err != nil {
		return err
	}
	role := &rbacv1.Role{
		ObjectMeta: tenantLauncherMeta(tenant, name, agentNamespace),
		Rules:      tenantLauncherRules(use),
	}
	if err := c.applyRole(ctx, role); err != nil {
		return objectError("Role", name, agentNamespace, err)
	}
	return nil
}

// applyTenantLauncherRoleBinding converges the RoleBinding of the cloud identity
// in agentNamespace. It binds the Role to the ServiceAccount of releaseNamespace.
func (c *ClientsetClient) applyTenantLauncherRoleBinding(ctx context.Context, tenant *v1alpha1.Tenant, releaseNamespace, agentNamespace string) error {
	name := tenantLauncherName(tenant.Name)
	if err := c.launcherOwnerTest(ctx, "RoleBinding", tenant, name, agentNamespace); err != nil {
		return err
	}
	rb := &rbacv1.RoleBinding{
		ObjectMeta: tenantLauncherMeta(tenant, name, agentNamespace),
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: name},
		Subjects: []rbacv1.Subject{{
			Kind:      "ServiceAccount",
			Name:      name,
			Namespace: releaseNamespace,
		}},
	}
	if err := c.applyRoleBinding(ctx, rb); err != nil {
		return objectError("RoleBinding", name, agentNamespace, err)
	}
	return nil
}

// applyTenantLauncherToken writes the token Secret of the cloud identity. The
// token controller fills the token after the create, so a create answers nil
// and an empty token is reported on the next tick.
func (c *ClientsetClient) applyTenantLauncherToken(ctx context.Context, tenant *v1alpha1.Tenant, namespace string) error {
	name := tenantLauncherTokenSecretName(tenant.Name)
	saName := tenantLauncherName(tenant.Name)
	if err := c.launcherOwnerTest(ctx, "Secret", tenant, name, namespace); err != nil {
		return err
	}
	secrets := c.clientset.CoreV1().Secrets(namespace)
	want := tenantLauncherMeta(tenant, name, namespace)
	wantType := corev1.SecretTypeServiceAccountToken
	existing, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		secret := &corev1.Secret{
			ObjectMeta: want,
			Type:       wantType,
		}
		secret.Annotations = map[string]string{corev1.ServiceAccountNameKey: saName}
		if _, err := secrets.Create(ctx, secret, metav1.CreateOptions{}); err != nil {
			return objectError("Secret", name, namespace, err)
		}
		return nil
	}
	if err != nil {
		return objectError("Secret", name, namespace, err)
	}
	if existing.Type != wantType || existing.Annotations[corev1.ServiceAccountNameKey] != saName {
		// The type and the annotation are immutable, so the object is replaced.
		// The UID precondition keeps a replacement that another writer made
		// after the read.
		err := secrets.Delete(ctx, name, metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &existing.UID},
		})
		if err != nil && !apierrors.IsNotFound(err) {
			return objectError("Secret", name, namespace, err)
		}
		secret := &corev1.Secret{ObjectMeta: want, Type: wantType}
		secret.Annotations = map[string]string{corev1.ServiceAccountNameKey: saName}
		if _, err := secrets.Create(ctx, secret, metav1.CreateOptions{}); err != nil {
			return objectError("Secret", name, namespace, err)
		}
		return nil
	}
	if !equality.Semantic.DeepEqual(existing.OwnerReferences, want.OwnerReferences) {
		updated := existing.DeepCopy()
		updated.OwnerReferences = want.OwnerReferences
		if _, err := secrets.Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
			return objectError("Secret", name, namespace, err)
		}
		return nil
	}
	if len(existing.Data[corev1.ServiceAccountTokenKey]) == 0 {
		return fmt.Errorf("secret %q in namespace %q: the token is still empty", name, namespace)
	}
	return nil
}

// GetServiceAccount reads one ServiceAccount. It answers the API error as it
// is, so the caller can test for NotFound.
func (c *ClientsetClient) GetServiceAccount(ctx context.Context, name, namespace string) (*corev1.ServiceAccount, error) {
	return c.clientset.CoreV1().ServiceAccounts(namespace).Get(ctx, name, metav1.GetOptions{})
}

// DeleteTenantLauncherObject deletes one object of the cloud identity. An absent
// object is nil. An object of another owner stays, and the call logs a warning
// and answers nil. Every other error is returned as it is, so the caller can
// test for Forbidden.
func (c *ClientsetClient) DeleteTenantLauncherObject(ctx context.Context, tenant *v1alpha1.Tenant, kind, name, namespace string) error {
	existing, err := c.getLauncherObject(ctx, kind, name, namespace)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !tenantOwnsObject(existing, tenant) {
		slog.Warn("left an object of the cloud identity that another owner holds",
			"kind", kind, "name", name, "namespace", namespace, "tenant", tenant.Name)
		return nil
	}
	uid := existing.GetUID()
	preconditions := &metav1.Preconditions{UID: &uid}
	opts := metav1.DeleteOptions{Preconditions: preconditions}
	switch kind {
	case "ServiceAccount":
		err = c.clientset.CoreV1().ServiceAccounts(namespace).Delete(ctx, name, opts)
	case "Secret":
		err = c.clientset.CoreV1().Secrets(namespace).Delete(ctx, name, opts)
	case "Role":
		err = c.clientset.RbacV1().Roles(namespace).Delete(ctx, name, opts)
	case "RoleBinding":
		err = c.clientset.RbacV1().RoleBindings(namespace).Delete(ctx, name, opts)
	}
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
