package controller

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"

	"github.com/varroaci/varroa-jenkins/internal/rbac"
)

// RoleReconciler seeds and reconciles built-in VarroaRoles and JenkinsRoles.
type RoleReconciler struct {
	client ResourceClient
	store  crdstore.Backend
	Logger *slog.Logger
}

// NewRoleReconciler creates a RoleReconciler.
func NewRoleReconciler(client ResourceClient, store crdstore.Backend) *RoleReconciler {
	return &RoleReconciler{client: client, store: store}
}

// Reconcile ensures the built-in VarroaRoles and JenkinsRoles exist with correct specs.
// Built-in roles are labeled varroa.dev/builtin: "true" and are recreated
// if deleted or restored to spec if tampered with.
func (r *RoleReconciler) Reconcile(ctx context.Context) error {
	if err := r.reconcileVarroaRoles(ctx); err != nil {
		return err
	}
	if err := r.reconcileJenkinsRoles(ctx); err != nil {
		return err
	}
	return r.migrateCustomRoles(ctx)
}

func (r *RoleReconciler) reconcileVarroaRoles(ctx context.Context) error {
	for _, want := range builtinRoles() {
		existing, err := crdstore.Get[v1alpha1.VarroaRole](ctx, r.store, want.Name, "")
		if err != nil {
			if !apierrors.IsNotFound(err) {
				return fmt.Errorf("get varroarole %s: %w", want.Name, err)
			}
			if err := crdstore.Apply[v1alpha1.VarroaRole](ctx, r.store, want); err != nil {
				return fmt.Errorf("create varroarole %s: %w", want.Name, err)
			}
			r.Logger.Info("created built-in VarroaRole", "role", want.Name)
			continue
		}

		needsUpdate := false
		if existing.Labels == nil || existing.Labels[v1alpha1.LabelBuiltin] != "true" {
			needsUpdate = true
		}
		if !needsUpdate {
			if !apiRulesEqual(existing.Spec.APIRules, want.Spec.APIRules) ||
				!stringSlicesEqual(existing.Spec.JenkinsPermissions, want.Spec.JenkinsPermissions) ||
				existing.Spec.JenkinsRoleRef != want.Spec.JenkinsRoleRef {
				needsUpdate = true
			}
		}

		if needsUpdate {
			if existing.Labels == nil {
				existing.Labels = make(map[string]string)
			}
			existing.Labels[v1alpha1.LabelBuiltin] = "true"
			existing.Spec = want.Spec
			if err := crdstore.Apply[v1alpha1.VarroaRole](ctx, r.store, existing); err != nil {
				return fmt.Errorf("reconcile varroarole %s: %w", want.Name, err)
			}
			r.Logger.Info("reconciled built-in VarroaRole", "role", want.Name)
		}
	}
	return nil
}

func (r *RoleReconciler) reconcileJenkinsRoles(ctx context.Context) error {
	for _, want := range builtinJenkinsRoles() {
		// Defensive validation: built-in roles must be valid.
		if err := v1alpha1.ValidateJenkinsRole(want); err != nil {
			r.Logger.Error("built-in JenkinsRole validation failed (BUG)", "role", want.Name, "error", err)
			continue
		}

		existing, err := crdstore.Get[v1alpha1.JenkinsRole](ctx, r.store, want.Name, "")
		if err != nil {
			if !apierrors.IsNotFound(err) {
				return fmt.Errorf("get jenkinsrole %s: %w", want.Name, err)
			}
			if err := crdstore.Apply[v1alpha1.JenkinsRole](ctx, r.store, want); err != nil {
				return fmt.Errorf("create jenkinsrole %s: %w", want.Name, err)
			}
			r.Logger.Info("created built-in JenkinsRole", "role", want.Name)
			continue
		}

		needsUpdate := false
		if existing.Labels == nil || existing.Labels[v1alpha1.LabelBuiltin] != "true" {
			needsUpdate = true
		}
		if !needsUpdate {
			if existing.Spec.RoleType != want.Spec.RoleType ||
				!stringSlicesEqual(existing.Spec.Permissions, want.Spec.Permissions) {
				needsUpdate = true
			}
		}

		if needsUpdate {
			if existing.Labels == nil {
				existing.Labels = make(map[string]string)
			}
			existing.Labels[v1alpha1.LabelBuiltin] = "true"
			existing.Spec = want.Spec
			if err := crdstore.Apply[v1alpha1.JenkinsRole](ctx, r.store, existing); err != nil {
				return fmt.Errorf("reconcile jenkinsrole %s: %w", want.Name, err)
			}
			r.Logger.Info("reconciled built-in JenkinsRole", "role", want.Name)
		}
	}
	return nil
}

// migrateCustomRoles finds custom VarroaRoles that have JenkinsPermissions but no
// JenkinsRoleRef, synthesizes a JenkinsRole for them, and sets JenkinsRoleRef.
func (r *RoleReconciler) migrateCustomRoles(ctx context.Context) error {
	roles, err := crdstore.List[v1alpha1.VarroaRole](ctx, r.store, "", "")
	if err != nil {
		return fmt.Errorf("list varroaroles for migration: %w", err)
	}
	for _, role := range roles {
		// Skip built-in roles. They always set JenkinsRoleRef.
		if role.Labels != nil && role.Labels[v1alpha1.LabelBuiltin] == "true" {
			continue
		}
		if len(role.Spec.JenkinsPermissions) == 0 || role.Spec.JenkinsRoleRef != "" {
			continue
		}
		// Synthesize a JenkinsRole from the inline permissions
		jrName := "varroa-custom-" + role.Name
		jr := &v1alpha1.JenkinsRole{
			TypeMeta:   metav1.TypeMeta{APIVersion: "varroa.dev/v1alpha1", Kind: "JenkinsRole"},
			ObjectMeta: metav1.ObjectMeta{Name: jrName},
			Spec: v1alpha1.JenkinsRoleSpec{
				RoleType:    "Global",
				Permissions: role.Spec.JenkinsPermissions,
				Description: "Migrated from VarroaRole " + role.Name,
			},
		}
		if err := v1alpha1.ValidateJenkinsRole(jr); err != nil {
			r.Logger.Warn("skipping migration of invalid custom VarroaRole",
				"varroaRole", role.Name, "error", err)
			continue
		}
		if err := crdstore.Apply[v1alpha1.JenkinsRole](ctx, r.store, jr); err != nil {
			return fmt.Errorf("migrate custom role %s: %w", role.Name, err)
		}
		// The read is fresh, so an edit made since the list survives the write.
		// A permission edit made since the list leaves the reference unset; the
		// next pass builds the JenkinsRole from the newer permissions.
		changed, err := crdstore.Mutate[v1alpha1.VarroaRole](ctx, r.store, role.Name, "", func(live *v1alpha1.VarroaRole) (bool, error) {
			if live.Spec.JenkinsRoleRef != "" || !slices.Equal(live.Spec.JenkinsPermissions, jr.Spec.Permissions) {
				return false, nil
			}
			live.Spec.JenkinsRoleRef = jrName
			return true, nil
		})
		if err != nil {
			return fmt.Errorf("set jenkinsRoleRef on custom role %s: %w", role.Name, err)
		}
		if !changed {
			continue
		}
		r.Logger.Info("migrated custom VarroaRole to JenkinsRole", "varroaRole", role.Name, "jenkinsRole", jrName)
	}
	return nil
}

func apiRulesEqual(a, b []v1alpha1.APIRule) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !stringSlicesEqual(a[i].Resources, b[i].Resources) ||
			!stringSlicesEqual(a[i].Verbs, b[i].Verbs) {
			return false
		}
	}
	return true
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func builtinRoles() []*v1alpha1.VarroaRole {
	return []*v1alpha1.VarroaRole{
		buildRole("admin",
			[]v1alpha1.APIRule{{Resources: []string{"*"}, Verbs: []string{"*"}}},
			"varroa-admin"),
		buildRole("operator",
			[]v1alpha1.APIRule{
				{Resources: []string{"controllers"}, Verbs: []string{"read", "create", "update", "delete", "approve-restart", "approve-deletion", "manage"}},
				{Resources: []string{"templates", "provisioningdefaults"}, Verbs: []string{"read", "update"}},
				{Resources: []string{"roles", "rolebindings", "jenkinsroles", "jenkinsrolebindings"}, Verbs: []string{"read"}},
				{Resources: []string{"catalogsources"}, Verbs: []string{"read", "create", "update", "delete"}},
				{Resources: []string{"catalogitems"}, Verbs: []string{"read"}},
				{Resources: []string{"composedbundles"}, Verbs: []string{"read", "create", "update", "delete"}},
				{Resources: []string{"runners"}, Verbs: []string{"read", "create", "update", "delete"}},
				// A cell pool is read and scale only. Create and delete stay
				// with kubectl and GitOps, so the role carries neither verb.
				{Resources: []string{"cellpools"}, Verbs: []string{"read", "update"}},
				// A fleet lock read, and the force release of a releasing
				// lock no live pod holds. The recorder refuses every other
				// release, so the role gains no other write.
				{Resources: []string{"fleetlocks"}, Verbs: []string{"read", "release"}},
				{Resources: []string{"version-profiles"}, Verbs: []string{"read", "create", "update", "delete"}},
				{Resources: []string{"updatecenter"}, Verbs: []string{"upload"}},
				{Resources: []string{"pipelines"}, Verbs: []string{"read", "write", "admin"}},
				// The assistant use verb is cluster-wide. A namespace-scoped
				// binding gains no assistant access.
				{Resources: []string{"assistant"}, Verbs: []string{"use"}},
				// The Tenant agent verbs are cluster-wide. A namespace-scoped
				// binding gains neither: the unattended grant and the session
				// read answer only for the cluster-wide partition.
				{Resources: []string{"tenantagents"}, Verbs: []string{"unattended"}},
				{Resources: []string{"agentsessions"}, Verbs: []string{"read"}},
				// The grant of an agent task is cluster-wide too. The rule is
				// in the role with the feature off, where no route reads it.
				{Resources: []string{"agenttasks"}, Verbs: []string{"unattended"}},
			},
			"varroa-operator"),
		buildRole("developer",
			[]v1alpha1.APIRule{
				{Resources: []string{"controllers"}, Verbs: []string{"read", "approve-restart"}},
				{Resources: []string{"templates", "provisioningdefaults", "roles", "rolebindings", "jenkinsroles", "jenkinsrolebindings", "runners"}, Verbs: []string{"read"}},
				{Resources: []string{"catalogsources"}, Verbs: []string{"read", "create", "update", "delete"}},
				{Resources: []string{"catalogitems"}, Verbs: []string{"read"}},
				{Resources: []string{"composedbundles"}, Verbs: []string{"read", "create", "update"}},
				{Resources: []string{"pipelines"}, Verbs: []string{"read", "write"}},
				// The assistant use verb is cluster-wide. A namespace-scoped
				// binding gains no assistant access.
				{Resources: []string{"assistant"}, Verbs: []string{"use"}},
			},
			"varroa-developer"),
		buildRole("viewer",
			[]v1alpha1.APIRule{
				{Resources: []string{"controllers", "templates", "provisioningdefaults", "roles", "rolebindings", "jenkinsroles", "jenkinsrolebindings", "runners"}, Verbs: []string{"read"}},
				{Resources: []string{"catalogsources", "catalogitems", "composedbundles"}, Verbs: []string{"read"}},
				{Resources: []string{"pipelines"}, Verbs: []string{"read"}},
				// The assistant use verb is cluster-wide. A namespace-scoped
				// binding gains no assistant access.
				{Resources: []string{"assistant"}, Verbs: []string{"use"}},
			},
			"varroa-viewer"),
	}
}

func buildRole(name string, apiRules []v1alpha1.APIRule, jenkinsRoleRef string) *v1alpha1.VarroaRole {
	return &v1alpha1.VarroaRole{
		TypeMeta:   metav1.TypeMeta{APIVersion: "varroa.dev/v1alpha1", Kind: "VarroaRole"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{v1alpha1.LabelBuiltin: "true"}},
		Spec:       v1alpha1.VarroaRoleSpec{APIRules: apiRules, JenkinsRoleRef: jenkinsRoleRef},
	}
}

func builtinJenkinsRoles() []*v1alpha1.JenkinsRole {
	return BuiltinJenkinsRoles()
}

// BuiltinJenkinsRoles returns deep copies of the canonical JenkinsRole definitions.
func BuiltinJenkinsRoles() []*v1alpha1.JenkinsRole {
	return rbac.BuiltinJenkinsRoles()
}
