package activity

import (
	"reflect"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/rbac"
)

// TestScopeFromPermissions_Shapes covers the real binding shapes
// VarroaRoleBindingScope can produce: a nil scope (cluster-wide), a
// Namespaces list, a ControllerSelector, a Tenants list, and no binding at
// all, plus a Tenant membership. There is no binding that names one
// controller directly, so that shape is not covered.
func TestScopeFromPermissions_Shapes(t *testing.T) {
	tests := []struct {
		name          string
		perms         rbac.PermissionScopes
		canReadGlobal bool
		want          Scope
	}{
		{
			name:          "nil scope (cluster-wide binding)",
			perms:         rbac.PermissionScopes{Global: rbac.APICapabilitySet{"controllers": {"read": true}}},
			canReadGlobal: true,
			want:          Scope{All: true, Global: true},
		},
		{
			name: "Namespaces list binding",
			perms: rbac.PermissionScopes{Scopes: []rbac.ScopedCapabilities{
				{Namespaces: []string{"ns-a"}, Capabilities: rbac.APICapabilitySet{"controllers": {"read": true}}},
			}},
			canReadGlobal: false,
			want:          Scope{Namespaces: []string{"ns-a"}},
		},
		{
			name: "ControllerSelector binding falls back to All",
			perms: rbac.PermissionScopes{Scopes: []rbac.ScopedCapabilities{
				{HasControllerSelector: true, Capabilities: rbac.APICapabilitySet{"controllers": {"read": true}}},
			}},
			canReadGlobal: false,
			want:          Scope{All: true},
		},
		{
			name:          "no binding at all",
			perms:         rbac.PermissionScopes{},
			canReadGlobal: false,
			want:          Scope{},
		},
		{
			name: "Tenants list binding with pipelines read",
			perms: rbac.PermissionScopes{Scopes: []rbac.ScopedCapabilities{
				{Tenants: []v1alpha1.TenantScope{{Name: "payments"}, {Name: "billing", Jobs: []string{"app"}}}, Capabilities: rbac.APICapabilitySet{"pipelines": {"read": true}}},
			}},
			want: Scope{Tenants: []string{"billing", "payments"}},
		},
		{
			name: "Tenants list binding without pipelines read",
			perms: rbac.PermissionScopes{Scopes: []rbac.ScopedCapabilities{
				{Tenants: []v1alpha1.TenantScope{{Name: "payments"}}, Capabilities: rbac.APICapabilitySet{"pipelines": {"write": true}}},
			}},
			want: Scope{},
		},
		{
			name: "Tenant membership, deduped with a binding, synthetic tenant dropped",
			perms: rbac.PermissionScopes{
				Scopes: []rbac.ScopedCapabilities{
					{Tenants: []v1alpha1.TenantScope{{Name: "payments"}}, Capabilities: rbac.APICapabilitySet{"*": {"*": true}}},
				},
				Tenants: []rbac.TenantCapabilities{
					{Tenant: "payments", Capabilities: rbac.APICapabilitySet{"pipelines": {"read": true}}},
					{Tenant: "ns-a/ctrl-a", Capabilities: rbac.APICapabilitySet{"pipelines": {"read": true}}},
					{Tenant: "billing", Capabilities: rbac.APICapabilitySet{"pipelines": {"write": true}}},
				},
			},
			want: Scope{Tenants: []string{"payments"}},
		},
		{
			name: "cluster-wide pipelines read without controllers read",
			perms: rbac.PermissionScopes{
				Global:  rbac.APICapabilitySet{"pipelines": {"read": true}},
				Tenants: []rbac.TenantCapabilities{{Tenant: "payments", Capabilities: rbac.APICapabilitySet{"pipelines": {"read": true}}}},
			},
			want: Scope{AllTenants: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ScopeFromPermissions(tt.perms, tt.canReadGlobal)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ScopeFromPermissions() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestScope_Admits exercises the Go-side mirror of the SQL clause a reader
// pushes down, so a divergence between the two shows up here first.
func TestScope_Admits(t *testing.T) {
	all := Scope{All: true}
	if !all.Admits(Event{Namespace: "anything", Controller: "anything"}) {
		t.Error("All scope must admit every row")
	}

	nsScoped := Scope{Namespaces: []string{"ns-a"}}
	if !nsScoped.Admits(Event{Namespace: "ns-a", Controller: "ctrl"}) {
		t.Error("namespace-scoped Scope must admit its own namespace")
	}
	if nsScoped.Admits(Event{Namespace: "ns-b", Controller: "ctrl"}) {
		t.Error("namespace-scoped Scope must deny a different namespace")
	}
	if nsScoped.Admits(Event{Namespace: "", Controller: ""}) {
		t.Error("namespace-scoped Scope with Global=false must deny a global event")
	}

	globalOnly := Scope{Global: true}
	if !globalOnly.Admits(Event{Namespace: "", Controller: ""}) {
		t.Error("Global scope must admit a global event")
	}
	if globalOnly.Admits(Event{Namespace: "ns-a", Controller: "ctrl"}) {
		t.Error("Global-only scope must deny a controller-scoped event")
	}

	if (Scope{}).Admits(Event{Namespace: "ns-a", Controller: "ctrl"}) {
		t.Error("the zero-value Scope must deny by default")
	}
}

// TestScope_AdmitsTenantRows checks the tenant part of Admits: a listed
// tenant admits its rows, AllTenants admits every row that names a tenant,
// and neither admits a row that names no tenant.
func TestScope_AdmitsTenantRows(t *testing.T) {
	own := Event{Namespace: "cells", Controller: "cell-1", Tenant: "payments", ItemPath: "payments/app"}
	other := Event{Namespace: "cells", Controller: "cell-1", Tenant: "billing", ItemPath: "billing/app"}
	cell := Event{Namespace: "cells", Controller: "cell-1"}

	listed := Scope{Tenants: []string{"payments"}}
	if !listed.Admits(own) {
		t.Error("a listed tenant must admit its own row")
	}
	if listed.Admits(other) {
		t.Error("a listed tenant must deny the row of another tenant")
	}
	if listed.Admits(cell) {
		t.Error("a listed tenant must deny a cell row that names no tenant")
	}

	all := Scope{AllTenants: true}
	if !all.Admits(own) || !all.Admits(other) {
		t.Error("AllTenants must admit every row that names a tenant")
	}
	if all.Admits(cell) {
		t.Error("AllTenants must deny a row that names no tenant")
	}
}

// TestPipelinesTenant keeps a pipelines tenant name and drops every other
// tenant value.
func TestPipelinesTenant(t *testing.T) {
	for in, want := range map[string]string{
		"payments":    "payments",
		"":            "",
		"ns-a/ctrl-a": "",
		"a/b/c":       "",
	} {
		if got := PipelinesTenant(in); got != want {
			t.Errorf("PipelinesTenant(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestScope_AdmitsTenantJobs checks the TenantJobs arm of Admits: a row of
// the named tenant whose item path matches a pattern is admitted, and a row
// of another job, of another tenant, or with no tenant is not.
func TestScope_AdmitsTenantJobs(t *testing.T) {
	s := Scope{TenantJobs: []TenantJobs{{Tenant: "payments", Patterns: []string{"^payments/(?:app)$"}}}}
	for _, tt := range []struct {
		e    Event
		want bool
	}{
		{Event{Tenant: "payments", ItemPath: "payments/app"}, true},
		{Event{Tenant: "payments", ItemPath: "payments/deploy"}, false},
		{Event{Tenant: "billing", ItemPath: "payments/app"}, false},
		{Event{ItemPath: "payments/app"}, false},
	} {
		if got := s.Admits(tt.e); got != tt.want {
			t.Errorf("Admits(%+v) = %v, want %v", tt.e, got, tt.want)
		}
	}
}

// TestScope_AdmitsTheSharedTenantRowRules checks the rules that every tenant
// arm applies before its own test: a TenantJobs pattern never admits the
// tenant folder, no arm admits a row older than the Since time of its
// tenant, and no arm admits a row with no item path, with an item path
// outside the tenant folder, or with a controller tenant value.
func TestScope_AdmitsTheSharedTenantRowRules(t *testing.T) {
	since := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	after, before := since.Add(time.Minute), since.Add(-time.Minute)
	narrowed := Scope{TenantJobs: []TenantJobs{{Tenant: "payments", Patterns: []string{"^payments/(?:[^/]*)$", "^payments$"}}}}
	whole := Scope{Tenants: []string{"payments"}, Since: []TenantSince{{Tenant: "payments", At: since}}}
	all := Scope{AllTenants: true, Since: []TenantSince{{Tenant: "payments", At: since}}}
	for _, tt := range []struct {
		name  string
		scope Scope
		e     Event
		want  bool
	}{
		{"a glob job row", narrowed, Event{Tenant: "payments", ItemPath: "payments/app"}, true},
		{"the folder row of a glob", narrowed, Event{Tenant: "payments", ItemPath: "payments"}, false},
		{"the folder row of a whole tenant", whole, Event{Tenant: "payments", ItemPath: "payments", Timestamp: after}, true},
		{"a row after Since", whole, Event{Tenant: "payments", ItemPath: "payments/app", Timestamp: after}, true},
		{"a row before Since", whole, Event{Tenant: "payments", ItemPath: "payments/app", Timestamp: before}, false},
		{"a row before Since under AllTenants", all, Event{Tenant: "payments", ItemPath: "payments/app", Timestamp: before}, false},
		{"a row of another tenant under AllTenants", all, Event{Tenant: "billing", ItemPath: "billing/app", Timestamp: before}, true},
		{"a row with no item path", whole, Event{Tenant: "payments", Timestamp: after}, false},
		{"an item path outside the folder", whole, Event{Tenant: "payments", ItemPath: "billing/app", Timestamp: after}, false},
		{"a controller tenant value", Scope{AllTenants: true}, Event{Tenant: "ns-a/ctrl-a", ItemPath: "ns-a/ctrl-a/app"}, false},
	} {
		if got := tt.scope.Admits(tt.e); got != tt.want {
			t.Errorf("%s: Admits = %v, want %v", tt.name, got, tt.want)
		}
	}
}
