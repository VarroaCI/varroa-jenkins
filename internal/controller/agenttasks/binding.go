// Package agenttasks keeps one VarroaRoleBinding per accepted AgentTask. The
// binding grants the principal of the task the developer role on its Tenant, and
// nothing else. The operator is the only writer of these bindings.
package agenttasks

import (
	"context"
	"fmt"
	"log/slog"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// developerRole is the built-in role that a task holds on its Tenant.
const developerRole = "developer"

// Reconciler applies and prunes the task bindings.
type Reconciler struct {
	Backend crdstore.Backend
	// MaxPerTenant is the limit of accepted tasks of one Tenant.
	MaxPerTenant int
	Logger       *slog.Logger
}

// DesiredBinding returns the binding that one accepted AgentTask needs.
func DesiredBinding(t *v1alpha1.AgentTask) *v1alpha1.VarroaRoleBinding {
	return &v1alpha1.VarroaRoleBinding{
		TypeMeta: metav1.TypeMeta{APIVersion: v1alpha1.SchemeGroupVersion.String(), Kind: "VarroaRoleBinding"},
		ObjectMeta: metav1.ObjectMeta{
			Name: v1alpha1.AgentTaskBindingName(t.Namespace, t.Name),
			Labels: map[string]string{
				v1alpha1.LabelAgentTask:          "true",
				v1alpha1.LabelAgentTaskNamespace: t.Namespace,
				v1alpha1.LabelAgentTaskName:      t.Name,
			},
		},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: accept.Principal(t)}},
			RoleRef:  developerRole,
			Scope: &v1alpha1.VarroaRoleBindingScope{
				Tenants: []v1alpha1.TenantScope{{Name: t.Spec.TenantRef.Name}},
			},
		},
	}
}

// Tick applies one binding per accepted task. It deletes a binding only when
// v1alpha1.VarroaRoleBindingOwner names an AgentTask as its owner and that task
// is not accepted. The label is not proof of an owner, because a copy of a
// generated binding keeps it. A failed read of the tasks or the Tenants deletes
// nothing.
func (r *Reconciler) Tick(ctx context.Context) error {
	in, err := r.input(ctx)
	if err != nil {
		return err
	}
	verdicts := accept.Decide(in)
	want := map[types.NamespacedName]bool{}
	for i := range in.Tasks {
		t := &in.Tasks[i]
		key := accept.KeyOf(t)
		if !verdicts[key].Accepted {
			continue
		}
		if err := crdstore.Apply(ctx, r.Backend, DesiredBinding(t)); err != nil {
			return fmt.Errorf("apply binding for %s: %w", key, err)
		}
		want[key] = true
	}
	bindings, err := crdstore.List[v1alpha1.VarroaRoleBinding](ctx, r.Backend, "", v1alpha1.LabelAgentTask+"=true")
	if err != nil {
		return err
	}
	for _, b := range bindings {
		owner, ok := v1alpha1.VarroaRoleBindingOwner(b)
		if !ok || owner.Kind != v1alpha1.BindingOwnerAgentTask || want[types.NamespacedName{Namespace: owner.Namespace, Name: owner.Name}] {
			continue
		}
		if err := crdstore.Delete[v1alpha1.VarroaRoleBinding](ctx, r.Backend, b.Name, ""); err != nil {
			return fmt.Errorf("delete stale binding %s: %w", b.Name, err)
		}
		if r.Logger != nil {
			r.Logger.Info("agent task binding removed", "binding", b.Name)
		}
	}
	return nil
}

// input reads the objects that accept.Decide needs.
func (r *Reconciler) input(ctx context.Context) (accept.Input, error) {
	in := accept.Input{MaxPerTenant: r.MaxPerTenant}
	tasks, err := crdstore.List[v1alpha1.AgentTask](ctx, r.Backend, "", "")
	if err != nil {
		return in, err
	}
	tenants, err := crdstore.List[v1alpha1.Tenant](ctx, r.Backend, "", "")
	if err != nil {
		return in, err
	}
	for _, t := range tasks {
		in.Tasks = append(in.Tasks, *t)
	}
	for _, t := range tenants {
		in.Tenants = append(in.Tenants, *t)
	}
	return in, nil
}
