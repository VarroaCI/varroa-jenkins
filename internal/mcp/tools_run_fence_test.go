package mcp

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/rbac"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// fencedRequestDeps is paymentsRequestDeps with a present Tenant object
// payments, created at created, whose member is the caller "u". The run
// run-p of paymentsRequestDeps gets runCreatedAt.
func fencedRequestDeps(sink *recordingSink, created, runCreatedAt time.Time) *api.Dependencies {
	deps := paymentsRequestDeps(sink)
	reader := deps.RecordStore.(*fakePipelineReader)
	run := reader.runs["run-p"]
	run.CreatedAt = runCreatedAt
	reader.runs["run-p"] = run
	roles := []*v1alpha1.VarroaRole{{
		ObjectMeta: metav1.ObjectMeta{Name: "pipelines"},
		Spec:       v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{{Resources: []string{"pipelines"}, Verbs: []string{"read", "write"}}}},
	}}
	tenants := []*v1alpha1.Tenant{{
		ObjectMeta: metav1.ObjectMeta{Name: "payments", CreationTimestamp: metav1.NewTime(created)},
		Spec:       v1alpha1.TenantSpec{RoleRef: "pipelines", Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "u"}}},
	}}
	deps.Authorizer = api.NewAuthorizer(rbac.NewTestResolverWithTenants(roles, nil, tenants), false)
	return deps
}

// TestRunWriteToolsRefuseARunOfAnEarlierTenantObject asserts that a write
// tool through a run of an earlier Tenant object of the name answers not
// found and publishes no activity event, so no request event takes its tenant
// from a run that the run fence hides. A run of the present object still
// writes its one event.
func TestRunWriteToolsRefuseARunOfAnEarlierTenantObject(t *testing.T) {
	created := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	cases := []struct {
		tool string
		args map[string]interface{}
	}{
		{"cancel_run", map[string]interface{}{"run": "run-p"}},
		{"proceed_run_input", map[string]interface{}{"run": "run-p", "input": "in-1"}},
		{"abort_run_input", map[string]interface{}{"run": "run-p", "input": "in-1"}},
		{"restart_run", map[string]interface{}{"run": "run-p", "stage": "Build"}},
	}
	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			sink := &recordingSink{}
			tr := callPipelineTool(t, fencedRequestDeps(sink, created, created.Add(-time.Hour)), tc.tool, tc.args)
			if !tr.IsError || !strings.Contains(toolText(tr), "run not found") {
				t.Fatalf("%s on a run of the earlier object = %+v, want the run not found error", tc.tool, tr)
			}
			if len(sink.events) != 0 {
				t.Fatalf("%s published %+v, want no event", tc.tool, sink.events)
			}
		})
	}

	sink := &recordingSink{}
	tr := callPipelineTool(t, fencedRequestDeps(sink, created, created.Add(30*time.Second)), "cancel_run", map[string]interface{}{"run": "run-p"})
	if tr.IsError {
		t.Fatalf("cancel_run on a run of the present object returned error: %v", tr.Content)
	}
	if len(sink.events) != 1 || sink.events[0].Tenant != "payments" {
		t.Fatalf("cancel_run on a run of the present object published %+v, want one payments event", sink.events)
	}
}

// TestPostNoteRefusesARunOfAnEarlierTenantObject asserts that post_note on a
// run of an earlier Tenant object of the name answers not found, posts no
// note, and publishes no activity event. The tool reads the run through the
// run read check before it takes the tenant of its event from the run.
func TestPostNoteRefusesARunOfAnEarlierTenantObject(t *testing.T) {
	created := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	roles := []*v1alpha1.VarroaRole{{
		ObjectMeta: metav1.ObjectMeta{Name: "pipelines"},
		Spec:       v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{{Resources: []string{"pipelines"}, Verbs: []string{"read", "write"}}}},
	}}
	bindings := []*v1alpha1.VarroaRoleBinding{{
		ObjectMeta: metav1.ObjectMeta{Name: "agent-binding"},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "agent:team-a/obj/triage"}},
			RoleRef:  "pipelines",
			Scope:    &v1alpha1.VarroaRoleBindingScope{Tenants: []v1alpha1.TenantScope{{Name: "obj"}}},
		},
	}}
	tenants := []*v1alpha1.Tenant{{ObjectMeta: metav1.ObjectMeta{Name: "obj", CreationTimestamp: metav1.NewTime(created)}}}

	for _, tc := range []struct {
		name         string
		runCreatedAt time.Time
		wantRefused  bool
	}{
		{"run of the earlier object", created.Add(-time.Hour), true},
		{"run of the present object", created.Add(30 * time.Second), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTenantAgentFakes()
			sink := &recordingSink{}
			deps := tenantAgentDeps(t, f, sink)
			reader := newFakePipelineReader()
			reader.runs["run-o"] = recordstore.Run{
				RunID: "run-o", CreatedAt: tc.runCreatedAt, Cluster: "core", Namespace: "cells", Cell: "cell-1",
				Tenant: "obj", JobPath: "obj/build", Status: "COMPLETED",
			}
			deps.RecordStore = reader
			deps.TenantResolver = &fakePipelineTenantResolver{refs: []api.TenantRef{{
				Cluster: "core", Namespace: "cells", Controller: "cell-1", Tenant: "obj", TenantName: "obj", Folder: "obj",
			}}}
			deps.Authorizer = api.NewAuthorizer(rbac.NewTestResolverWithTenants(roles, bindings, tenants), false)

			text, failed := callTenantTool(t, deps, agentClaims(), "post_note", map[string]any{"run": "run-o", "body": "the build failed"})
			if !tc.wantRefused {
				if failed || len(f.notes) != 1 || len(sink.events) != 1 || sink.events[0].Tenant != "obj" {
					t.Fatalf("post_note = %s, notes %+v, events %+v; want one note and one obj event", text, f.notes, sink.events)
				}
				return
			}
			if !failed || !strings.Contains(text, "run not found") {
				t.Fatalf("post_note = %s, want the run not found error", text)
			}
			if len(f.notes) != 0 || len(sink.events) != 0 {
				t.Fatalf("post_note posted %+v and published %+v, want neither", f.notes, sink.events)
			}
		})
	}
}
