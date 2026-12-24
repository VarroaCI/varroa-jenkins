package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/tenancy"
)

// tenantLauncherName names the cloud identity of a tenant: the ServiceAccount,
// the Role, the RoleBinding, and the token Secret of the release namespace.
func tenantLauncherName(tenant string) string { return "varroa-cloud-" + tenant }

// tenantLauncherTokenSecretName names the token Secret of a tenant cloud.
func tenantLauncherTokenSecretName(tenant string) string {
	return tenantLauncherName(tenant) + "-token"
}

// tenantLauncherOwnerRef is the owner reference of each object of the cloud
// identity. It is tenantOwnerRef without the controller flag, so the
// garbage collector deletes the objects with the Tenant and no object is
// marked as controlled by the Tenant.
func tenantLauncherOwnerRef(t *v1alpha1.Tenant) metav1.OwnerReference {
	ref := tenantOwnerRef(t)
	ref.Controller = nil
	ref.BlockOwnerDeletion = nil
	return ref
}

// permittedServiceAccounts returns the ServiceAccount names that a tenant cloud
// may use. The default account and the tenant's own agent account come first.
// The listed names follow in sorted order. A name appears once, and an empty
// name is dropped.
func permittedServiceAccounts(tenant string, listed []string) []string {
	out := []string{"default", tenantAgentServiceAccountName(tenant)}
	extra := slices.Clone(listed)
	slices.Sort(extra)
	for _, name := range extra {
		if name == "" || slices.Contains(out, name) {
			continue
		}
		out = append(out, name)
	}
	return out
}

// tenantLauncherRules returns the rules of the Role of a tenant cloud. The
// first rule grants the pod rights. The second rule grants "use" on the named
// ServiceAccounts, and it is present only when the list holds names.
func tenantLauncherRules(use []string) []rbacv1.PolicyRule {
	rules := make([]rbacv1.PolicyRule, 0, 2)
	rules = append(rules, rbacv1.PolicyRule{
		APIGroups: []string{""},
		Resources: []string{"pods", "pods/log", "pods/exec"},
		Verbs:     []string{"get", "list", "watch", "create", "delete", "patch", "update"},
	})
	if len(use) == 0 {
		return rules
	}
	return append(rules, rbacv1.PolicyRule{
		APIGroups:     []string{""},
		Resources:     []string{"serviceaccounts"},
		ResourceNames: use,
		Verbs:         []string{"use"},
	})
}

// tenantLauncherStore is implemented by ResourceClient backends that write the
// cloud identity. It is checked with a type assertion, the same as
// tenantServiceWriter, so the ResourceClient interface does not grow.
type tenantLauncherStore interface {
	ApplyTenantLauncher(ctx context.Context, tenant *v1alpha1.Tenant, releaseNamespace, agentNamespace string, use []string) error
	ApplyTenantLauncherRole(ctx context.Context, tenant *v1alpha1.Tenant, agentNamespace string, use []string) error
	DeleteTenantLauncherObject(ctx context.Context, tenant *v1alpha1.Tenant, kind, name, namespace string) error
}

// apiError returns the error of the API server inside err, so a message starts
// with its text. An error that holds no API status is returned as it is.
func apiError(err error) error {
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		if apiErr, ok := status.(error); ok {
			return apiErr
		}
	}
	return err
}

// objectError names the object of a failed write. The message starts with the
// kind, the name, and the namespace of the object.
func objectError(kind, name, namespace string, err error) error {
	return fmt.Errorf("%s %q in namespace %q: %w", kind, name, namespace, apiError(err))
}

// notOwnedError is the answer for an object of the same name that another
// owner holds. The caller changes nothing.
func notOwnedError(kind, name, namespace string) error {
	return fmt.Errorf("%s %q in namespace %q is not owned by this Tenant", kind, name, namespace)
}

// updateStaleAgentNamespaces changes the list of agent namespaces that the
// operator must still clean. It works on a copy, and the caller compares the
// result with the list from before the call.
//
// The prior namespace joins the list when the Tenant moved away from it and
// holds a placement. A teardown adds the present namespace when a placement
// exists, and then stops. A Tenant with no placement keeps the list as it is,
// so a retry keeps the namespaces that it still owes. Any other change removes
// the present namespace from the list.
func updateStaleAgentNamespaces(status *v1alpha1.TenantStatus, prior, present string, tearingDown bool) {
	list := slices.Clone(status.StaleAgentNamespaces)
	defer func() {
		if len(list) == 0 {
			list = nil
		}
		status.StaleAgentNamespaces = list
	}()
	if prior != "" && prior != present && status.Placement != nil && !slices.Contains(list, prior) {
		list = append(list, prior)
	}
	if tearingDown {
		if status.Placement != nil && present != "" && !slices.Contains(list, present) {
			list = append(list, present)
		}
		return
	}
	list = slices.DeleteFunc(list, func(ns string) bool { return ns == present })
}

// tenantIdentityObject names one object that a cleanup or a teardown deletes.
// A launcher object of the cloud identity is deleted only when the Tenant
// owns it. Every other object is deleted by name.
type tenantIdentityObject struct {
	kind, name string
	launcher   bool
}

// deleteIdentityObject deletes one object in namespace. An absent object is
// nil. Every other error is wrapped with objectError.
func (r *TenantReconciler) deleteIdentityObject(ctx context.Context, tenant *v1alpha1.Tenant, obj tenantIdentityObject, namespace string) error {
	var err error
	switch {
	case obj.launcher:
		store, ok := r.client.(tenantLauncherStore)
		if !ok {
			return nil
		}
		err = store.DeleteTenantLauncherObject(ctx, tenant, obj.kind, obj.name, namespace)
	case obj.kind == "Secret":
		err = r.client.DeleteSecret(ctx, obj.name, namespace)
	default:
		err = r.client.DeleteResource(ctx, obj.kind, obj.name, namespace)
	}
	if err == nil || apierrors.IsNotFound(err) {
		return nil
	}
	return objectError(obj.kind, obj.name, namespace, err)
}

// namespaceGone reports whether the Namespace is absent. It answers false
// without an error when the client cannot read namespaces.
func (r *TenantReconciler) namespaceGone(ctx context.Context, namespace string) (bool, error) {
	reader, ok := r.client.(tenancy.NamespaceReader)
	if !ok {
		return false, nil
	}
	_, err := reader.GetNamespace(ctx, namespace)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, nil
}

// cleanStaleAgentNamespaces runs one cleanup step for each agent namespace on
// the list. A namespace that is done leaves the list. A failed namespace stays,
// and the other namespaces still run. The first error is returned.
func (r *TenantReconciler) cleanStaleAgentNamespaces(ctx context.Context, tenant *v1alpha1.Tenant, status *v1alpha1.TenantStatus) error {
	if len(status.StaleAgentNamespaces) == 0 {
		return nil
	}
	var kept []string
	var first error
	for _, namespace := range status.StaleAgentNamespaces {
		done, err := r.cleanStaleAgentNamespace(ctx, tenant, namespace)
		if err != nil && first == nil {
			first = err
		}
		if !done {
			kept = append(kept, namespace)
		}
	}
	status.StaleAgentNamespaces = kept
	if len(status.StaleAgentNamespaces) == 0 {
		status.StaleAgentNamespaces = nil
	}
	return first
}

// cleanStaleAgentNamespace runs the cleanup of one agent namespace that the
// tenant left. It answers done when the namespace needs no more work. When the
// list is not due, it answers the result of the last step.
//
// The step lists the pods of the namespace. A pod that still refreshes keeps
// the namespace, and its Role drops the use rules. With no pod left, the step
// deletes the RoleBinding and the Role of the cloud identity, and then the
// ServiceAccount of varroa-agent-<tenant>. It leaves the Role, the RoleBinding,
// and the token Secret of varroa-agent-<tenant>.
func (r *TenantReconciler) cleanStaleAgentNamespace(ctx context.Context, tenant *v1alpha1.Tenant, namespace string) (bool, error) {
	if !r.reapTenantAgentPodsDue(tenant.Name, namespace, time.Now()) {
		return false, r.staleNamespaceResult(tenant.Name, namespace)
	}
	done, err := r.runStaleAgentNamespaceStep(ctx, tenant, namespace)
	r.setStaleNamespaceResult(tenant.Name, namespace, err)
	return done, err
}

// runStaleAgentNamespaceStep runs one due step of the cleanup. See
// cleanStaleAgentNamespace.
func (r *TenantReconciler) runStaleAgentNamespaceStep(ctx context.Context, tenant *v1alpha1.Tenant, namespace string) (bool, error) {
	remaining, err := r.reapTenantAgentPods(ctx, tenant.Name, namespace, false)
	if err != nil {
		if apierrors.IsForbidden(err) {
			gone, goneErr := r.namespaceGone(ctx, namespace)
			if goneErr == nil && gone {
				return true, nil
			}
		}
		return false, fmt.Errorf("agent pods in namespace %q: %w", namespace, apiError(err))
	}
	if remaining > 0 {
		store, ok := r.client.(tenantLauncherStore)
		if ok {
			if err := store.ApplyTenantLauncherRole(ctx, tenant, namespace, nil); err != nil {
				return false, err
			}
		}
		return false, nil
	}
	launcher := tenantLauncherName(tenant.Name)
	for _, obj := range []tenantIdentityObject{
		{kind: "RoleBinding", name: launcher, launcher: true},
		{kind: "Role", name: launcher, launcher: true},
		{kind: "ServiceAccount", name: tenantAgentServiceAccountName(tenant.Name)},
	} {
		if err := r.deleteIdentityObject(ctx, tenant, obj, namespace); err != nil {
			return false, err
		}
	}
	return true, nil
}
