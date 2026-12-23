package mcp

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/rbac"
)

// TestUnplacedTenantToolsUseTheTenantGrant proves that a binding on a namespace
// of a pipelines Tenant with no cell reaches no tool of that Tenant, and that
// no forge request, webhook, note, or agent task write goes out. A binding on
// the Tenant passes the same check.
func TestUnplacedTenantToolsUseTheTenantGrant(t *testing.T) {
	task := map[string]any{"tenant": "team-a", "task": "triage"}
	job := map[string]any{"tenant": "team-a", "job": "build"}
	cases := []struct {
		tool string
		args map[string]any
		// member is an error text that a caller with the tenant grant gets. It
		// is empty for a call that succeeds.
		member string
	}{
		{"list_agent_tasks", map[string]any{"tenant": "team-a"}, ""},
		{"get_agent_task", task, ""},
		{"list_agent_task_runs", task, ""},
		{"get_agent_task_run", map[string]any{"tenant": "team-a", "task": "triage", "run": "none"}, "run not found"},
		{"run_agent_task", task, ""},
		{"list_runs", job, ""},
		{"list_fleet_locks", map[string]any{"tenant": "team-a"}, ""},
		{"run_pipeline", job, "has no cell yet"},
		{"scan_multibranch", job, "has no cell yet"},
		{"lint_jenkinsfile", map[string]any{"tenant": "team-a", "jenkinsfile": "pipeline {}"}, "has no cell yet"},
		{"read_repo_file", map[string]any{"tenant": "team-a", "path": "x.md"}, ""},
		{"open_issue", map[string]any{"tenant": "team-a", "title": "t", "body": "b"}, ""},
		{"send_webhook", map[string]any{"tenant": "team-a", "body": map[string]any{"a": "b"}}, ""},
		{"post_note", map[string]any{"tenant": "team-a", "job": "build", "body": "b"}, ""},
	}
	for _, c := range cases {
		t.Run(c.tool, func(t *testing.T) {
			deps, fakes := unplacedTenantDeps(t)
			text, failed := callTenantTool(t, deps, &auth.Claims{Subject: "outsider"}, c.tool, c.args)
			if !failed || strings.Contains(text, "has no cell yet") {
				t.Errorf("namespace binding = %s, want a refusal", text)
			}
			if n := len(fakes.readReqs) + len(fakes.issueReqs) + len(fakes.hooks) + len(fakes.notes); n != 0 {
				t.Errorf("a namespace binding sent %d requests, want none", n)
			}
			text, failed = callTenantTool(t, deps, &auth.Claims{Subject: "member"}, c.tool, c.args)
			if failed != (c.member != "") || !strings.Contains(text, c.member) {
				t.Errorf("tenant binding = %s, want error text %q", text, c.member)
			}
		})
	}
}

// oneControllerBrood holds the Controller svc-a in the namespace ns-a.
type oneControllerBrood struct{ api.Brood }

func (oneControllerBrood) LocalCluster() string { return "core" }

func (oneControllerBrood) ListAll(context.Context, string, string) ([]api.ClusterController, []api.ClusterFanoutStatus, error) {
	return []api.ClusterController{{Cluster: "core", CR: &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "svc-a"},
	}}}, nil, nil
}

// unplacedTenantDeps wires the tools over the real resolver. The Tenant team-a
// has no cell, and its namespace ns-a holds one Controller. The user outsider
// has only a binding on ns-a. The user member has a binding on team-a.
func unplacedTenantDeps(t *testing.T) (*api.Dependencies, *tenantAgentFakes) {
	t.Helper()
	store := crdstore.NewFake()
	gvr, err := crdstore.GVRFor[v1alpha1.Tenant]()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SeedObject(gvr, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "varroa.dev/v1alpha1", "kind": "Tenant",
		"metadata": map[string]any{"name": "team-a"},
		"spec":     map[string]any{"namespaces": []any{"ns-a", "ns-b"}, "pipelines": map[string]any{}},
	}}); err != nil {
		t.Fatal(err)
	}
	brood := oneControllerBrood{}

	bind := func(subject string, scope v1alpha1.VarroaRoleBindingScope) *v1alpha1.VarroaRoleBinding {
		return &v1alpha1.VarroaRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: subject},
			Spec: v1alpha1.VarroaRoleBindingSpec{
				Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: subject}}, RoleRef: "dev", Scope: &scope,
			},
		}
	}
	authz := api.NewAuthorizer(rbac.NewTestResolverWithRoles([]*v1alpha1.VarroaRole{{
		ObjectMeta: metav1.ObjectMeta{Name: "dev"},
		Spec:       v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{{Resources: []string{"pipelines"}, Verbs: []string{"read", "write"}}}},
	}}, []*v1alpha1.VarroaRoleBinding{
		bind("outsider", v1alpha1.VarroaRoleBindingScope{Namespaces: []string{"ns-a"}}),
		bind("member", v1alpha1.VarroaRoleBindingScope{Tenants: []v1alpha1.TenantScope{{Name: "team-a"}}}),
	}), false)

	fakes := newTenantAgentFakes()
	fakes.readReply.ReadFile = &forgeapi.ReadFile{Content: "text"}
	fakes.ta.Namespace = "ns-a"
	fakes.ta.Spec.TenantRef.Name = "team-a"

	deps, _, _ := agentTaskWriteDeps()
	deps.Store, deps.Brood, deps.Authorizer = store, brood, authz
	deps.TenantResolver = api.NewTenantTenantResolver(store, brood, authz)
	deps.TenantAgents, deps.ForgeRelay, deps.WebhookEnqueuer, deps.RunNotePoster = fakes, fakes, fakes, fakes
	deps.AgentTaskStart = func(context.Context, startreq.StartRequest) error { return nil }
	deps.MiteRegistry = &fakePipelineTransport{}
	return deps, fakes
}
