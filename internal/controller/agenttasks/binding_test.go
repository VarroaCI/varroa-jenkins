package agenttasks

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

func task(ns, name, tenant string, age int) *v1alpha1.AgentTask {
	return &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, CreationTimestamp: metav1.Unix(int64(age)*3600, 0)},
		Spec:       v1alpha1.AgentTaskSpec{TenantRef: v1alpha1.AgentTaskTenantRef{Name: tenant}},
	}
}

// paymentsTenant is the pipelines Tenant that owns ns-a.
func paymentsTenant() *v1alpha1.Tenant {
	return &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec:       v1alpha1.TenantSpec{Namespaces: []string{"ns-a"}, Pipelines: &v1alpha1.TenantPipelinesSpec{}},
	}
}

func tick(t *testing.T, f *crdstore.Fake) map[string]*v1alpha1.VarroaRoleBinding {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := (&Reconciler{Backend: f, MaxPerTenant: 2}).Tick(ctx); err != nil {
		t.Fatal(err)
	}
	return bindings(t, f)
}

func bindings(t *testing.T, f *crdstore.Fake) map[string]*v1alpha1.VarroaRoleBinding {
	t.Helper()
	list, err := crdstore.List[v1alpha1.VarroaRoleBinding](context.Background(), f, "", "")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*v1alpha1.VarroaRoleBinding{}
	for _, b := range list {
		out[b.Name] = b
	}
	return out
}

// TestTickAppliesBinding checks the shape of the binding of an accepted task,
// and that a disabled task keeps its binding.
func TestTickAppliesBinding(t *testing.T) {
	off := false
	disabled := task("ns-a", "off", "payments", 1)
	disabled.Spec.Enabled = &off
	f := crdstore.NewFake()
	crdstore.MustSeed(f, paymentsTenant(), task("ns-a", "review", "payments", 0), disabled)
	got := tick(t, f)
	if len(got) != 2 {
		t.Fatalf("bindings = %d, want 2", len(got))
	}
	b := got[v1alpha1.AgentTaskBindingName("ns-a", "review")]
	if b == nil {
		t.Fatal("the binding of ns-a/review is missing")
	}
	wantLabels := map[string]string{
		"varroa.dev/agent-task": "true", "varroa.dev/agent-task-namespace": "ns-a", "varroa.dev/agent-task-name": "review",
	}
	if !maps.Equal(b.Labels, wantLabels) {
		t.Errorf("labels = %v, want %v", b.Labels, wantLabels)
	}
	if len(b.Spec.Subjects) != 1 || b.Spec.Subjects[0].Kind != "User" || b.Spec.Subjects[0].Name != "agent:ns-a/payments/tasks/review" {
		t.Errorf("subjects = %+v", b.Spec.Subjects)
	}
	if b.Spec.RoleRef != "developer" {
		t.Errorf("roleRef = %q", b.Spec.RoleRef)
	}
	if s := b.Spec.Scope; s == nil || len(s.Tenants) != 1 || s.Tenants[0].Name != "payments" || len(s.Namespaces) != 0 {
		t.Errorf("scope = %+v", s)
	}
}

// TestTickFollowsAcceptance writes no binding for a refused task, and removes a
// binding when its task is deleted or is no longer accepted.
func TestTickFollowsAcceptance(t *testing.T) {
	ctx := context.Background()
	f := crdstore.NewFake()
	crdstore.MustSeed(f, paymentsTenant(),
		task("ns-a", "one", "payments", 0), task("ns-a", "two", "payments", 1), task("ns-a", "three", "payments", 2),
		task("ns-x", "foreign", "payments", 0), task("ns-a", "lost", "gone", 0))
	one, two, three := v1alpha1.AgentTaskBindingName("ns-a", "one"), v1alpha1.AgentTaskBindingName("ns-a", "two"), v1alpha1.AgentTaskBindingName("ns-a", "three")
	got := tick(t, f)
	if len(got) != 2 || got[one] == nil || got[two] == nil {
		t.Fatalf("bindings = %v, want one and two", got)
	}
	if err := crdstore.Delete[v1alpha1.AgentTask](ctx, f, "one", "ns-a"); err != nil {
		t.Fatal(err)
	}
	got = tick(t, f)
	if len(got) != 2 || got[two] == nil || got[three] == nil {
		t.Fatalf("bindings = %v, want two and three", got)
	}
	if err := crdstore.Delete[v1alpha1.Tenant](ctx, f, "payments", ""); err != nil {
		t.Fatal(err)
	}
	if got = tick(t, f); len(got) != 0 {
		t.Fatalf("bindings = %v without the tenant, want none", got)
	}
}

// TestTickKeepsBindingsOnAFailedRead proves that a failed list deletes nothing.
func TestTickKeepsBindingsOnAFailedRead(t *testing.T) {
	f := crdstore.NewFake()
	crdstore.MustSeed(f, paymentsTenant(), task("ns-a", "review", "payments", 0))
	tick(t, f)
	gvr, err := crdstore.GVRFor[v1alpha1.Tenant]()
	if err != nil {
		t.Fatal(err)
	}
	f.FailNext("list", gvr, errors.New("no answer"))
	if err := (&Reconciler{Backend: f, MaxPerTenant: 2}).Tick(context.Background()); err == nil {
		t.Error("Tick gave no error")
	}
	if n := len(bindings(t, f)); n != 1 {
		t.Errorf("bindings = %d, want 1", n)
	}
}

func taskLabels(ns, name string) map[string]string {
	return map[string]string{
		v1alpha1.LabelAgentTask: "true", v1alpha1.LabelAgentTaskNamespace: ns, v1alpha1.LabelAgentTaskName: name,
	}
}

// TestTickPrunesOnlyOwnedBindings deletes a labelled binding only when
// v1alpha1.VarroaRoleBindingOwner names an AgentTask that is not accepted.
func TestTickPrunesOnlyOwnedBindings(t *testing.T) {
	agentLabels := map[string]string{
		v1alpha1.LabelTenantAgent: "true", v1alpha1.LabelTenantAgentNamespace: "ns-old", v1alpha1.LabelTenantAgentName: "gone",
	}
	both := maps.Clone(agentLabels)
	both[v1alpha1.LabelAgentTask] = "true"
	cases := []struct {
		name   string
		object string
		labels map[string]string
		kept   bool
	}{
		{"stale owned binding", v1alpha1.AgentTaskBindingName("ns-old", "gone"), taskLabels("ns-old", "gone"), false},
		{"copy under another name", "gone-copy", taskLabels("ns-old", "gone"), true},
		{"derived name with the labels of another task", v1alpha1.AgentTaskBindingName("ns-old", "gone"), taskLabels("ns-old", "other"), true},
		{"label without the owner labels", "bare-label", map[string]string{v1alpha1.LabelAgentTask: "true"}, true},
		{"binding of a tenant agent", v1alpha1.TenantAgentBindingName("ns-old", "gone"), agentLabels, true},
		{"binding of a tenant agent with the task label", v1alpha1.TenantAgentBindingName("ns-old", "gone"), both, true},
		{"hand-written binding", "hand-written", nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := crdstore.NewFake()
			crdstore.MustSeed(f, paymentsTenant(), task("ns-a", "review", "payments", 0),
				&v1alpha1.VarroaRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: tc.object, Labels: tc.labels}})
			got := tick(t, f)
			if (got[tc.object] != nil) != tc.kept {
				t.Errorf("binding %s kept = %v, want %v", tc.object, got[tc.object] != nil, tc.kept)
			}
			if got[v1alpha1.AgentTaskBindingName("ns-a", "review")] == nil {
				t.Error("the binding of the accepted task is missing")
			}
		})
	}
}
