package mcp

import (
	"context"
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/rbac"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// tenantGrantAuthorizer grants verbs on pipelines to user subject through one
// binding scoped to tenant. The binding grants no controllers verb.
func tenantGrantAuthorizer(subject, tenant string, verbs ...string) *api.Authorizer {
	roles := []*v1alpha1.VarroaRole{{
		ObjectMeta: metav1.ObjectMeta{Name: "pipelines"},
		Spec:       v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{{Resources: []string{"pipelines"}, Verbs: verbs}}},
	}}
	bindings := []*v1alpha1.VarroaRoleBinding{{
		ObjectMeta: metav1.ObjectMeta{Name: "pipelines-binding"},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: subject}},
			RoleRef:  "pipelines",
			Scope:    &v1alpha1.VarroaRoleBindingScope{Tenants: []v1alpha1.TenantScope{{Name: tenant}}},
		},
	}}
	return api.NewAuthorizer(rbac.NewTestResolverWithRoles(roles, bindings), false)
}

// paymentsRequestDeps wires the pipeline tools over one running run of
// payments/app on the shared cell cells/cell-1. The caller "u" writes the
// tenant payments.
func paymentsRequestDeps(sink *recordingSink) *api.Dependencies {
	seven := int64(7)
	reader := newFakePipelineReader()
	reader.runs["run-p"] = recordstore.Run{
		RunID: "run-p", Cluster: "core", Namespace: "cells", Cell: "cell-1",
		Tenant: "payments", JobPath: "payments/app", Status: "RUNNING", BuildNumber: &seven,
	}
	return &api.Dependencies{
		Authorizer:  tenantGrantAuthorizer("u", "payments", "read", "write"),
		Brood:       coreBrood{},
		Store:       crdstore.NewFake(),
		RecordStore: reader,
		TenantResolver: &fakePipelineTenantResolver{refs: []api.TenantRef{{
			Cluster: "core", Namespace: "cells", Controller: "cell-1",
			Tenant: "payments", TenantName: "payments", Folder: "payments",
		}}},
		MiteRegistry:      &fakePipelineTransport{},
		ActivityPublisher: sink,
	}
}

// TestPipelineRequestEventsNameTheResolvedTenant asserts each pipeline
// request tool writes one event with the resolved tenant and job path. A
// reader whose only grant is a pipelines read on that tenant reads the
// event, and a reader of another tenant does not. The two tools that name a
// job by argument write the resolved job path into the message.
func TestPipelineRequestEventsNameTheResolvedTenant(t *testing.T) {
	cases := []struct {
		tool        string
		args        map[string]interface{}
		wantMessage string
	}{
		{"run_pipeline", map[string]interface{}{"tenant": "payments", "job": "app"}, "payments/app"},
		{"scan_multibranch", map[string]interface{}{"tenant": "payments", "job": "app"}, "payments/app"},
		{"cancel_run", map[string]interface{}{"run": "run-p"}, "run-p"},
		{"proceed_run_input", map[string]interface{}{"run": "run-p", "input": "in-1"}, "run-p"},
		{"abort_run_input", map[string]interface{}{"run": "run-p", "input": "in-1"}, "run-p"},
	}
	reader := &auth.Claims{Subject: "reader"}
	paymentsReader := tenantGrantAuthorizer("reader", "payments", "read")
	billingReader := tenantGrantAuthorizer("reader", "billing", "read")
	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			sink := &recordingSink{}
			tr := callPipelineTool(t, paymentsRequestDeps(sink), tc.tool, tc.args)
			if tr.IsError {
				t.Fatalf("%s returned error: %v", tc.tool, tr.Content)
			}
			if len(sink.events) != 1 {
				t.Fatalf("published %d events, want 1", len(sink.events))
			}
			e := sink.events[0]
			if e.Tenant != "payments" || e.ItemPath != "payments/app" || e.Cluster != "core" {
				t.Fatalf("event = %+v, want tenant payments, item path payments/app, cluster core", e)
			}
			if e.Namespace != "cells" || e.Controller != "cell-1" {
				t.Errorf("event controller = %s/%s, want the cell cells/cell-1", e.Namespace, e.Controller)
			}
			if !strings.Contains(e.Message, tc.wantMessage) {
				t.Errorf("message = %q, want it to name %q", e.Message, tc.wantMessage)
			}
			if !paymentsReader.CanReadActivityEvent(reader, e, "core") {
				t.Errorf("a reader of payments with no controller grant cannot read %+v", e)
			}
			if billingReader.CanReadActivityEvent(reader, e, "core") {
				t.Errorf("a reader of billing reads %+v", e)
			}
		})
	}
}

// TestPipelineRequestToolsPublishTheServiceEvent asserts that a request tool
// publishes the event that its service builds. The tool adds only the source,
// the actor, and the severity.
func TestPipelineRequestToolsPublishTheServiceEvent(t *testing.T) {
	cases := []struct {
		tool    string
		args    map[string]interface{}
		service func(*api.Server) (api.RequestTarget, *api.ServiceError)
	}{
		{"cancel_run", map[string]interface{}{"run": "run-p"}, func(s *api.Server) (api.RequestTarget, *api.ServiceError) {
			return s.CancelRun(context.Background(), pipelinesTestClaims, "run-p")
		}},
		{"proceed_run_input", map[string]interface{}{"run": "run-p", "input": "in-1"}, func(s *api.Server) (api.RequestTarget, *api.ServiceError) {
			return s.ProceedRunInput(context.Background(), pipelinesTestClaims, "run-p", "in-1", nil)
		}},
		{"abort_run_input", map[string]interface{}{"run": "run-p", "input": "in-1"}, func(s *api.Server) (api.RequestTarget, *api.ServiceError) {
			return s.AbortRunInput(context.Background(), pipelinesTestClaims, "run-p", "in-1")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			sink := &recordingSink{}
			deps := paymentsRequestDeps(sink)
			target, serr := tc.service(api.NewServer(deps))
			if serr != nil {
				t.Fatalf("service: %v", serr)
			}
			tr := callPipelineTool(t, deps, tc.tool, tc.args)
			if tr.IsError {
				t.Fatalf("%s returned error: %v", tc.tool, tr.Content)
			}
			if len(sink.events) != 1 {
				t.Fatalf("published %d events, want 1", len(sink.events))
			}
			got := sink.events[0]
			if got.Source != mcpSource || got.Actor == "" || got.Severity != "info" {
				t.Fatalf("caller fields = %q/%q/%q, want mcp, an actor, and info", got.Source, got.Actor, got.Severity)
			}
			got.Source, got.Actor, got.Severity = "", "", ""
			if want := target.Event(); !reflect.DeepEqual(got, want) {
				t.Fatalf("tool event = %+v, want the service event %+v", got, want)
			}
		})
	}
}
