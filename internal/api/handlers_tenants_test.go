package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// tenantPipelinesTenantTestServer builds a Server whose Authorizer resolves
// role bindings, so a caller can hold a tenant-scoped pipelines grant on
// "payments" without holding full administrative access. subject names the
// bound user; roleRef names the VarroaRole the binding uses.
func tenantPipelinesTenantTestServer(t *testing.T, subject, roleRef string) (*Server, *crdstore.Fake, context.Context) {
	t.Helper()
	roles := []*v1alpha1.VarroaRole{
		{ObjectMeta: metav1.ObjectMeta{Name: "pipelines-reader"}, Spec: v1alpha1.VarroaRoleSpec{
			APIRules: []v1alpha1.APIRule{{Resources: []string{"pipelines"}, Verbs: []string{"read"}}},
		}},
		{ObjectMeta: metav1.ObjectMeta{Name: "pipelines-admin"}, Spec: v1alpha1.VarroaRoleSpec{
			APIRules: []v1alpha1.APIRule{{Resources: []string{"pipelines"}, Verbs: []string{"read", "admin"}}},
		}},
	}
	binding := &v1alpha1.VarroaRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: subject + "-binding"},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: subject}},
			RoleRef:  roleRef,
			Scope:    &v1alpha1.VarroaRoleBindingScope{Tenants: []v1alpha1.TenantScope{{Name: "payments"}}},
		},
	}
	resolver := testResolver(roles, []*v1alpha1.VarroaRoleBinding{binding})
	authz := NewAuthorizer(resolver, false)

	client := newFakeResourceClient()
	store := storeFromFake(client)
	srv := NewServer(&Dependencies{
		Client:     client,
		Store:      store,
		Logger:     slog.Default(),
		Authorizer: authz,
	})
	ctx := auth.ContextWithClaims(context.Background(), &auth.Claims{Subject: subject})
	return srv, store, ctx
}

// adminTenantTestServer builds a Server whose Authorizer admits the caller
// "test-admin" as a full admin, for the pipelines-mapping tests below.
func adminTenantTestServer(t *testing.T) (*Server, *crdstore.Fake, context.Context) {
	t.Helper()
	adminRole := &v1alpha1.VarroaRole{
		ObjectMeta: metav1.ObjectMeta{Name: "admin"},
		Spec: v1alpha1.VarroaRoleSpec{
			APIRules: []v1alpha1.APIRule{{Resources: []string{"*"}, Verbs: []string{"*"}}},
		},
	}
	adminBinding := &v1alpha1.VarroaRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "admin-binding"},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "test-admin"}},
			RoleRef:  "admin",
		},
	}
	resolver := testResolver([]*v1alpha1.VarroaRole{adminRole}, []*v1alpha1.VarroaRoleBinding{adminBinding})
	authz := NewAuthorizer(resolver, false)

	client := newFakeResourceClient()
	store := storeFromFake(client)
	srv := NewServer(&Dependencies{
		Client:     client,
		Store:      store,
		Logger:     slog.Default(),
		Authorizer: authz,
	})
	ctx := auth.ContextWithClaims(context.Background(), &auth.Claims{Subject: "test-admin"})
	return srv, store, ctx
}

func TestTenantHandlers_NonAdmin(t *testing.T) {
	// nil Authorizer → 403 on all endpoints.
	client := newFakeResourceClient()
	srv := NewServer(&Dependencies{
		Client: client,
		Store:  storeFromFake(client),
		Logger: slog.Default(),
	})

	tests := []struct {
		name    string
		method  string
		path    string
		body    io.Reader
		handler http.HandlerFunc
	}{
		{"list tenants", http.MethodGet, "/tenants", nil, srv.HandleTenants},
		{"create tenant", http.MethodPost, "/tenants", bytes.NewReader([]byte(`{"name":"t","members":["u"],"namespaces":["ns"]}`)), srv.HandleTenants},
		{"get tenant", http.MethodGet, "/tenants/my-tenant", nil, srv.HandleTenantDispatch},
		{"delete tenant", http.MethodDelete, "/tenants/my-tenant", nil, srv.HandleTenantDispatch},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, tt.body)
			req = req.WithContext(auth.ContextWithClaims(req.Context(), &auth.Claims{}))
			w := httptest.NewRecorder()
			tt.handler(w, req)
			resp := w.Result()
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("expected 403, got %d", resp.StatusCode)
			}
		})
	}
}

func TestTenantHandlers_AdminCreate(t *testing.T) {
	// With an Authorizer that uses an admin-capable resolver, admin can create.
	adminRole := &v1alpha1.VarroaRole{
		ObjectMeta: metav1.ObjectMeta{Name: "admin"},
		Spec: v1alpha1.VarroaRoleSpec{
			APIRules: []v1alpha1.APIRule{{Resources: []string{"*"}, Verbs: []string{"*"}}},
		},
	}
	adminBinding := &v1alpha1.VarroaRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "admin-binding"},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "test-admin"}},
			RoleRef:  "admin",
		},
	}

	resolver := testResolver([]*v1alpha1.VarroaRole{adminRole}, []*v1alpha1.VarroaRoleBinding{adminBinding})
	authz := NewAuthorizer(resolver, false)

	client := newFakeResourceClient()
	srv := NewServer(&Dependencies{
		Client:     client,
		Store:      storeFromFake(client),
		Logger:     slog.Default(),
		Authorizer: authz,
	})

	// Test create with valid request
	body := `{"name":"new-tenant","members":["alice"],"namespaces":["ns1"]}`
	req := httptest.NewRequest(http.MethodPost, "/tenants", bytes.NewReader([]byte(body)))
	req = req.WithContext(auth.ContextWithClaims(req.Context(), &auth.Claims{Subject: "test-admin"}))
	w := httptest.NewRecorder()
	srv.HandleTenants(w, req)
	resp := w.Result()
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("expected 201, got %d", resp.StatusCode)
	}
}

func TestTenantHandlers_AdminCreate_Validation(t *testing.T) {
	adminRole := &v1alpha1.VarroaRole{
		ObjectMeta: metav1.ObjectMeta{Name: "admin"},
		Spec: v1alpha1.VarroaRoleSpec{
			APIRules: []v1alpha1.APIRule{{Resources: []string{"*"}, Verbs: []string{"*"}}},
		},
	}
	adminBinding := &v1alpha1.VarroaRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "admin-binding"},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "test-admin"}},
			RoleRef:  "admin",
		},
	}

	resolver := testResolver([]*v1alpha1.VarroaRole{adminRole}, []*v1alpha1.VarroaRoleBinding{adminBinding})
	authz := NewAuthorizer(resolver, false)

	client := newFakeResourceClient()
	srv := NewServer(&Dependencies{
		Client:     client,
		Store:      storeFromFake(client),
		Logger:     slog.Default(),
		Authorizer: authz,
	})

	tests := []struct {
		name       string
		body       string
		wantStatus int
	}{
		{
			name:       "admin roleRef",
			body:       `{"name":"t","members":["u"],"namespaces":["ns"],"roleRef":"admin"}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "empty namespaces",
			body:       `{"name":"t","members":["u"],"namespaces":[]}`,
			wantStatus: http.StatusBadRequest,
		},
	}

	ctx := auth.ContextWithClaims(context.Background(), &auth.Claims{Subject: "test-admin"})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/tenants", bytes.NewReader([]byte(tt.body)))
			req = req.WithContext(ctx)
			w := httptest.NewRecorder()
			srv.HandleTenants(w, req)
			resp := w.Result()
			if resp.StatusCode != tt.wantStatus {
				t.Errorf("expected %d, got %d", tt.wantStatus, resp.StatusCode)
			}
		})
	}
}

// --- 11.5: spec.pipelines and status.placement round trip ---

// TestTenantHandlers_PipelinesFieldsStoredOnPUT asserts task 11.5's write
// direction: a PUT carrying spec.pipelines stores every field.
func TestTenantHandlers_PipelinesFieldsStoredOnPUT(t *testing.T) {
	srv, store, ctx := adminTenantTestServer(t)

	crdstore.MustSeed(store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec:       v1alpha1.TenantSpec{Members: []string{"alice"}, Namespaces: []string{"ns1"}},
	})

	body := `{
		"name": "payments",
		"members": ["alice"],
		"namespaces": ["ns1"],
		"pipelines": {
			"profile": "lts",
			"cellPool": "solo",
			"agentNamespace": "ns1",
			"composedBundleRef": {"name": "payments-bundle", "namespace": "ns1"}
		}
	}`
	req := httptest.NewRequest(http.MethodPut, "/tenants/payments", bytes.NewReader([]byte(tenantBodyAt(t, body, storedPaymentsVersion(t, store)))))
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	srv.HandleTenantDispatch(w, req)
	if w.Result().StatusCode != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200; body=%s", w.Result().StatusCode, w.Body.String())
	}

	stored, err := crdstore.Get[v1alpha1.Tenant](context.Background(), store, "payments", "")
	if err != nil {
		t.Fatalf("get stored tenant: %v", err)
	}
	if stored.Spec.Pipelines == nil {
		t.Fatal("stored Tenant carries no spec.pipelines after PUT")
	}
	if stored.Spec.Pipelines.Profile != "lts" || stored.Spec.Pipelines.CellPool != "solo" ||
		stored.Spec.Pipelines.AgentNamespace != "ns1" ||
		stored.Spec.Pipelines.ComposedBundleRef == nil ||
		stored.Spec.Pipelines.ComposedBundleRef.Name != "payments-bundle" ||
		stored.Spec.Pipelines.ComposedBundleRef.Namespace != "ns1" {
		t.Fatalf("stored spec.pipelines = %+v, want every field carried", stored.Spec.Pipelines)
	}
}

// TestTenantHandlers_PipelinesAndPlacementReadOnGET asserts task 11.5's read
// direction: the detail response reports both spec.pipelines and
// status.placement for an already-placed pipelines tenant.
func TestTenantHandlers_PipelinesAndPlacementReadOnGET(t *testing.T) {
	srv, store, ctx := adminTenantTestServer(t)

	crdstore.MustSeed(store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: v1alpha1.TenantSpec{
			Members:    []string{"alice"},
			Namespaces: []string{"ns1"},
			Pipelines: &v1alpha1.TenantPipelinesSpec{
				Profile:        "lts",
				CellPool:       "solo",
				AgentNamespace: "ns1",
				ComposedBundleRef: &v1alpha1.ComposedBundleRef{
					Name: "payments-bundle", Namespace: "ns1",
				},
			},
		},
		Status: v1alpha1.TenantStatus{
			Placement: &v1alpha1.TenantPlacementStatus{
				Cluster: "core", Cell: "cell-a", CellNamespace: "ns1", Generation: 4,
			},
		},
	})

	getReq := httptest.NewRequest(http.MethodGet, "/tenants/payments", nil)
	getReq = getReq.WithContext(ctx)
	getW := httptest.NewRecorder()
	srv.HandleTenantDispatch(getW, getReq)
	if getW.Result().StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", getW.Result().StatusCode)
	}

	var got tenantEntry
	if err := json.Unmarshal(getW.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if got.Pipelines == nil || got.Pipelines.Profile != "lts" || got.Pipelines.CellPool != "solo" ||
		got.Pipelines.AgentNamespace != "ns1" || got.Pipelines.ComposedBundleRef == nil ||
		got.Pipelines.ComposedBundleRef.Name != "payments-bundle" || got.Pipelines.ComposedBundleRef.Namespace != "ns1" {
		t.Fatalf("response pipelines = %+v, want spec.pipelines reported in full", got.Pipelines)
	}
	if got.Placement == nil || got.Placement.Cluster != "core" || got.Placement.Cell != "cell-a" ||
		got.Placement.CellNamespace != "ns1" || got.Placement.Generation != 4 {
		t.Fatalf("response placement = %+v, want status.placement reported", got.Placement)
	}
}

// TestTenantHandlers_PipelinesLedgerSettingsRoundTrip asserts task 10.4: a PUT
// carrying the seven Tenant.spec.pipelines ledger and rehydration settings
// stores every one of them, and a GET reports status.rehydration in full.
func TestTenantHandlers_PipelinesLedgerSettingsRoundTrip(t *testing.T) {
	srv, store, ctx := adminTenantTestServer(t)

	crdstore.MustSeed(store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec:       v1alpha1.TenantSpec{Members: []string{"alice"}, Namespaces: []string{"ns1"}},
	})

	body := `{
		"name": "payments",
		"members": ["alice"],
		"namespaces": ["ns1"],
		"pipelines": {
			"profile": "lts",
			"agentNamespace": "ns1",
			"rehydrateBuilds": 5,
			"rehydrateDeadline": "45m0s",
			"interruptedRetry": "automatic",
			"concurrency": "cancelInProgress",
			"cronBackstop": false,
			"cronCatchUp": "none",
			"cronGrace": "10m0s"
		}
	}`
	req := httptest.NewRequest(http.MethodPut, "/tenants/payments", bytes.NewReader([]byte(tenantBodyAt(t, body, storedPaymentsVersion(t, store)))))
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	srv.HandleTenantDispatch(w, req)
	if w.Result().StatusCode != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200; body=%s", w.Result().StatusCode, w.Body.String())
	}

	stored, err := crdstore.Get[v1alpha1.Tenant](context.Background(), store, "payments", "")
	if err != nil {
		t.Fatalf("get stored tenant: %v", err)
	}
	p := stored.Spec.Pipelines
	if p == nil {
		t.Fatal("stored Tenant carries no spec.pipelines after PUT")
	}
	if p.RehydrateBuilds == nil || *p.RehydrateBuilds != 5 {
		t.Errorf("stored rehydrateBuilds = %v, want 5", p.RehydrateBuilds)
	}
	if p.RehydrateDeadline == nil || p.RehydrateDeadline.Duration != 45*time.Minute {
		t.Errorf("stored rehydrateDeadline = %v, want 45m", p.RehydrateDeadline)
	}
	if p.InterruptedRetry != "automatic" {
		t.Errorf("stored interruptedRetry = %q, want automatic", p.InterruptedRetry)
	}
	if p.Concurrency != "cancelInProgress" {
		t.Errorf("stored concurrency = %q, want cancelInProgress", p.Concurrency)
	}
	if p.CronBackstop == nil || *p.CronBackstop != false {
		t.Errorf("stored cronBackstop = %v, want false", p.CronBackstop)
	}
	if p.CronCatchUp != "none" {
		t.Errorf("stored cronCatchUp = %q, want none", p.CronCatchUp)
	}
	if p.CronGrace == nil || p.CronGrace.Duration != 10*time.Minute {
		t.Errorf("stored cronGrace = %v, want 10m", p.CronGrace)
	}

	// Seed status.rehydration directly (TenantReconciler's own write path;
	// this test only asserts the read projection) and confirm the GET
	// response carries every field.
	stored.Status.Rehydration = &v1alpha1.TenantRehydrationStatus{
		Generation:   3,
		CellInstance: "pod-uid-1",
		Records:      12,
		Truncated:    true,
		UnseededJobs: 2,
		Deferred:     []string{"payments/api/main"},
		Attempts:     4,
		LastAttempt:  &metav1.Time{Time: time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)},
	}
	if err := crdstore.UpdateStatus(context.Background(), store, stored); err != nil {
		t.Fatalf("seed status.rehydration: %v", err)
	}

	getReq := httptest.NewRequest(http.MethodGet, "/tenants/payments", nil)
	getReq = getReq.WithContext(ctx)
	getW := httptest.NewRecorder()
	srv.HandleTenantDispatch(getW, getReq)
	if getW.Result().StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", getW.Result().StatusCode)
	}

	var got tenantEntry
	if err := json.Unmarshal(getW.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if got.Pipelines == nil {
		t.Fatal("response carries no pipelines")
	}
	if got.Pipelines.RehydrateBuilds == nil || *got.Pipelines.RehydrateBuilds != 5 {
		t.Errorf("response rehydrateBuilds = %v, want 5", got.Pipelines.RehydrateBuilds)
	}
	if got.Pipelines.RehydrateDeadline == nil || got.Pipelines.RehydrateDeadline.Duration != 45*time.Minute {
		t.Errorf("response rehydrateDeadline = %v, want 45m", got.Pipelines.RehydrateDeadline)
	}
	if got.Pipelines.InterruptedRetry != "automatic" {
		t.Errorf("response interruptedRetry = %q, want automatic", got.Pipelines.InterruptedRetry)
	}
	if got.Pipelines.Concurrency != "cancelInProgress" {
		t.Errorf("response concurrency = %q, want cancelInProgress", got.Pipelines.Concurrency)
	}
	if got.Pipelines.CronBackstop == nil || *got.Pipelines.CronBackstop != false {
		t.Errorf("response cronBackstop = %v, want false", got.Pipelines.CronBackstop)
	}
	if got.Pipelines.CronCatchUp != "none" {
		t.Errorf("response cronCatchUp = %q, want none", got.Pipelines.CronCatchUp)
	}
	if got.Pipelines.CronGrace == nil || got.Pipelines.CronGrace.Duration != 10*time.Minute {
		t.Errorf("response cronGrace = %v, want 10m", got.Pipelines.CronGrace)
	}

	if got.Rehydration == nil {
		t.Fatal("response carries no status.rehydration")
	}
	r := got.Rehydration
	if r.Generation != 3 || r.CellInstance != "pod-uid-1" || r.Records != 12 || !r.Truncated ||
		r.UnseededJobs != 2 || len(r.Deferred) != 1 || r.Deferred[0] != "payments/api/main" ||
		r.Attempts != 4 || r.LastAttempt == nil {
		t.Fatalf("response rehydration = %+v, want status.rehydration reported in full", r)
	}
}

// TestTenantHandlers_DoorCredentialsNeverServed asserts task 11.5's other
// half: status.pipelines.webhookToken and .webhookSecret never appear in
// a Tenant read response, even though the CRD carries them.
func TestTenantHandlers_DoorCredentialsNeverServed(t *testing.T) {
	srv, store, ctx := adminTenantTestServer(t)

	crdstore.MustSeed(store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec:       v1alpha1.TenantSpec{Members: []string{"alice"}, Namespaces: []string{"ns1"}},
		Status: v1alpha1.TenantStatus{
			Pipelines: &v1alpha1.TenantPipelinesStatus{
				WebhookToken:  "super-secret-token",
				WebhookSecret: "super-secret-secret",
			},
		},
	})

	req := httptest.NewRequest(http.MethodGet, "/tenants/payments", nil)
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	srv.HandleTenantDispatch(w, req)
	if w.Result().StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", w.Result().StatusCode)
	}

	raw := w.Body.String()
	for _, secret := range []string{"super-secret-token", "super-secret-secret", "webhookToken", "webhookSecret"} {
		if bytes.Contains([]byte(raw), []byte(secret)) {
			t.Errorf("response body carries %q, want the door credentials never served: %s", secret, raw)
		}
	}

	// The same guarantee holds on the list endpoint.
	listReq := httptest.NewRequest(http.MethodGet, "/tenants", nil)
	listReq = listReq.WithContext(ctx)
	listW := httptest.NewRecorder()
	srv.HandleTenants(listW, listReq)
	listRaw := listW.Body.String()
	for _, secret := range []string{"super-secret-token", "super-secret-secret", "webhookToken", "webhookSecret"} {
		if bytes.Contains([]byte(listRaw), []byte(secret)) {
			t.Errorf("list response body carries %q, want the door credentials never served: %s", secret, listRaw)
		}
	}
}

// --- 8.3: spec.pipelines.exports round trip and authorization ---

// TestTenantHandlers_ExportsRoundTrip asserts task 8.1/8.3's data path: a PUT
// carrying two exports entries (one job grant, one locks grant) stores both
// in full, and the GET response reports them with no field dropped.
func TestTenantHandlers_ExportsRoundTrip(t *testing.T) {
	srv, store, ctx := adminTenantTestServer(t)

	crdstore.MustSeed(store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec:       v1alpha1.TenantSpec{Members: []string{"alice"}, Namespaces: []string{"ns1"}},
	})

	body := `{
		"name": "payments",
		"members": ["alice"],
		"namespaces": ["ns1"],
		"pipelines": {
			"profile": "lts",
			"agentNamespace": "ns1",
			"exports": [
				{"job": "release/*", "callers": ["payments", "search"]},
				{"locks": ["deploy-prod", "staging/*"], "callers": ["payments"]}
			]
		}
	}`
	req := httptest.NewRequest(http.MethodPut, "/tenants/payments", bytes.NewReader([]byte(tenantBodyAt(t, body, storedPaymentsVersion(t, store)))))
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	srv.HandleTenantDispatch(w, req)
	if w.Result().StatusCode != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200; body=%s", w.Result().StatusCode, w.Body.String())
	}

	stored, err := crdstore.Get[v1alpha1.Tenant](context.Background(), store, "payments", "")
	if err != nil {
		t.Fatalf("get stored tenant: %v", err)
	}
	if len(stored.Spec.Pipelines.Exports) != 2 {
		t.Fatalf("stored exports = %+v, want 2 entries", stored.Spec.Pipelines.Exports)
	}
	if stored.Spec.Pipelines.Exports[0].Job != "release/*" ||
		len(stored.Spec.Pipelines.Exports[0].Callers) != 2 ||
		stored.Spec.Pipelines.Exports[0].Callers[0] != "payments" ||
		stored.Spec.Pipelines.Exports[0].Callers[1] != "search" {
		t.Fatalf("stored exports[0] = %+v, want the job grant carried in full", stored.Spec.Pipelines.Exports[0])
	}
	if len(stored.Spec.Pipelines.Exports[1].Locks) != 2 ||
		stored.Spec.Pipelines.Exports[1].Locks[0] != "deploy-prod" ||
		stored.Spec.Pipelines.Exports[1].Locks[1] != "staging/*" ||
		len(stored.Spec.Pipelines.Exports[1].Callers) != 1 ||
		stored.Spec.Pipelines.Exports[1].Callers[0] != "payments" {
		t.Fatalf("stored exports[1] = %+v, want the locks grant carried in full", stored.Spec.Pipelines.Exports[1])
	}

	getReq := httptest.NewRequest(http.MethodGet, "/tenants/payments", nil)
	getReq = getReq.WithContext(ctx)
	getW := httptest.NewRecorder()
	srv.HandleTenantDispatch(getW, getReq)
	if getW.Result().StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", getW.Result().StatusCode)
	}

	var got tenantEntry
	if err := json.Unmarshal(getW.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if got.Pipelines == nil || len(got.Pipelines.Exports) != 2 {
		t.Fatalf("response exports = %+v, want 2 entries reported", got.Pipelines)
	}
	if got.Pipelines.Exports[0].Job != "release/*" ||
		len(got.Pipelines.Exports[0].Callers) != 2 {
		t.Fatalf("response exports[0] = %+v, want the job grant reported in full", got.Pipelines.Exports[0])
	}
	if len(got.Pipelines.Exports[1].Locks) != 2 || len(got.Pipelines.Exports[1].Callers) != 1 {
		t.Fatalf("response exports[1] = %+v, want the locks grant reported in full", got.Pipelines.Exports[1])
	}
}

// TestTenantHandlers_GetTenant_ReaderWithoutTenantRight_Forbidden asserts task
// 8.3's read gate: a caller holding no CanReadPipeline grant on the Tenant's
// own tenant, and no administrative access, is refused.
func TestTenantHandlers_GetTenant_ReaderWithoutTenantRight_Forbidden(t *testing.T) {
	// A claims with no role binding at all: neither IsAdmin nor
	// CanReadPipeline on "payments" holds.
	client := newFakeResourceClient()
	noGrantStore := storeFromFake(client)
	crdstore.MustSeed(noGrantStore, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec:       v1alpha1.TenantSpec{Members: []string{"alice"}, Namespaces: []string{"ns1"}},
	})
	authz := NewAuthorizer(testResolver(nil, nil), false)
	srv := NewServer(&Dependencies{
		Client:     client,
		Store:      noGrantStore,
		Logger:     slog.Default(),
		Authorizer: authz,
	})
	ctx := auth.ContextWithClaims(context.Background(), &auth.Claims{Subject: "outsider"})

	req := httptest.NewRequest(http.MethodGet, "/tenants/payments", nil)
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	srv.HandleTenantDispatch(w, req)
	if w.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("GET status = %d, want 403", w.Result().StatusCode)
	}
}

// TestTenantHandlers_GetTenant_TenantReaderAllowed asserts the read side of the
// same gate: a caller holding CanReadPipeline on the Tenant's own tenant, but
// no administrative access, is allowed.
func TestTenantHandlers_GetTenant_TenantReaderAllowed(t *testing.T) {
	srv, store, ctx := tenantPipelinesTenantTestServer(t, "reader", "pipelines-reader")
	crdstore.MustSeed(store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: v1alpha1.TenantSpec{
			Members: []string{"alice"}, Namespaces: []string{"ns1"},
			Pipelines: &v1alpha1.TenantPipelinesSpec{
				Profile: "lts", AgentNamespace: "ns1",
				Exports: []v1alpha1.TenantExport{{Job: "release/*", Callers: []string{"search"}}},
			},
		},
	})

	req := httptest.NewRequest(http.MethodGet, "/tenants/payments", nil)
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	srv.HandleTenantDispatch(w, req)
	if w.Result().StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d, want 200; body=%s", w.Result().StatusCode, w.Body.String())
	}
}

// TestTenantHandlers_UpdateExports_WriterWithoutPipelinesAdmin_Forbidden
// asserts task 8.3's write gate: a caller holding CanReadPipeline (read
// only, not admin) on the Tenant's own tenant is refused a write, and the
// stored Tenant is unchanged.
func TestTenantHandlers_UpdateExports_WriterWithoutPipelinesAdmin_Forbidden(t *testing.T) {
	srv, store, ctx := tenantPipelinesTenantTestServer(t, "reader", "pipelines-reader")
	crdstore.MustSeed(store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec:       v1alpha1.TenantSpec{Members: []string{"alice"}, Namespaces: []string{"ns1"}},
	})

	body := `{
		"name": "payments",
		"members": ["alice"],
		"namespaces": ["ns1"],
		"pipelines": {
			"profile": "lts",
			"agentNamespace": "ns1",
			"exports": [{"job": "release/*", "callers": ["search"]}]
		}
	}`
	req := httptest.NewRequest(http.MethodPut, "/tenants/payments", bytes.NewReader([]byte(body)))
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	srv.HandleTenantDispatch(w, req)
	if w.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("PUT status = %d, want 403; body=%s", w.Result().StatusCode, w.Body.String())
	}

	stored, err := crdstore.Get[v1alpha1.Tenant](context.Background(), store, "payments", "")
	if err != nil {
		t.Fatalf("get stored tenant: %v", err)
	}
	if stored.Spec.Pipelines != nil {
		t.Fatalf("stored Tenant gained spec.pipelines after a refused write: %+v", stored.Spec.Pipelines)
	}
}

// TestTenantHandlers_UpdateExports_TenantAdminAllowed asserts the write side
// of the same gate: a caller holding the tenant's pipelines:admin
// capability, but no administrative access, may write exports.
func TestTenantHandlers_UpdateExports_TenantAdminAllowed(t *testing.T) {
	srv, store, ctx := tenantPipelinesTenantTestServer(t, "tenant-admin", "pipelines-admin")
	crdstore.MustSeed(store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: v1alpha1.TenantSpec{
			Members:    []string{"alice"},
			Namespaces: []string{"ns1"},
			Pipelines:  &v1alpha1.TenantPipelinesSpec{Profile: "lts", AgentNamespace: "ns1"},
		},
	})

	body := `{
		"name": "payments",
		"members": ["alice"],
		"namespaces": ["ns1"],
		"pipelines": {
			"profile": "lts",
			"agentNamespace": "ns1",
			"exports": [{"job": "release/*", "callers": ["search"]}]
		}
	}`
	req := httptest.NewRequest(http.MethodPut, "/tenants/payments", bytes.NewReader([]byte(tenantBodyAt(t, body, storedPaymentsVersion(t, store)))))
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	srv.HandleTenantDispatch(w, req)
	if w.Result().StatusCode != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200; body=%s", w.Result().StatusCode, w.Body.String())
	}

	stored, err := crdstore.Get[v1alpha1.Tenant](context.Background(), store, "payments", "")
	if err != nil {
		t.Fatalf("get stored tenant: %v", err)
	}
	if stored.Spec.Pipelines == nil || len(stored.Spec.Pipelines.Exports) != 1 ||
		stored.Spec.Pipelines.Exports[0].Job != "release/*" {
		t.Fatalf("stored exports = %+v, want the grant carried", stored.Spec.Pipelines)
	}
}

// A tenant pipelines admin who changes any field beside exports is
// refused: the tenant right reaches exports only, never members, roleRef,
// or namespaces.
func TestTenantHandlers_UpdateExports_TenantAdminCannotChangeOtherFields(t *testing.T) {
	srv, store, ctx := tenantPipelinesTenantTestServer(t, "tenant-admin", "pipelines-admin")
	crdstore.MustSeed(store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: v1alpha1.TenantSpec{
			Members:    []string{"alice"},
			Namespaces: []string{"ns1"},
			Pipelines:  &v1alpha1.TenantPipelinesSpec{Profile: "lts", AgentNamespace: "ns1"},
		},
	})

	body := `{
		"name": "payments",
		"members": ["alice", "mallory"],
		"namespaces": ["ns1"],
		"roleRef": "operator",
		"pipelines": {
			"profile": "lts",
			"agentNamespace": "ns1",
			"exports": [{"job": "release/*", "callers": ["search"]}]
		}
	}`
	req := httptest.NewRequest(http.MethodPut, "/tenants/payments", bytes.NewReader([]byte(tenantBodyAt(t, body, storedPaymentsVersion(t, store)))))
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	srv.HandleTenantDispatch(w, req)
	if w.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("PUT status = %d, want 403; body=%s", w.Result().StatusCode, w.Body.String())
	}
	stored, err := crdstore.Get[v1alpha1.Tenant](context.Background(), store, "payments", "")
	if err != nil {
		t.Fatalf("get stored tenant: %v", err)
	}
	if len(stored.Spec.Members) != 1 || stored.Spec.RoleRef != "" {
		t.Fatalf("stored spec changed: %+v", stored.Spec)
	}
}

// TestTenantHandlers_PipelinesRequiredFields asserts that a pipelines block
// missing a required field is refused with a 400 that names the field, and
// that nothing is written.
func TestTenantHandlers_PipelinesRequiredFields(t *testing.T) {
	const complete = `"pipelines": {"profile": "lts", "agentNamespace": "ns1"%s}`
	cases := []struct {
		name     string
		pipeline string
		wantMsg  string
	}{
		{"no profile", `"pipelines": {"agentNamespace": "ns1"}`, "pipelines.profile"},
		{"no agentNamespace", `"pipelines": {"profile": "lts"}`, "pipelines.agentNamespace"},
		{"agentNamespace outside namespaces", `"pipelines": {"profile": "lts", "agentNamespace": "other"}`, "must be one of namespaces"},
		{"export without callers", `"pipelines": {"profile": "lts", "agentNamespace": "ns1", "exports": [{"job": "a/*"}]}`, "pipelines.exports[0].callers"},
	}
	for _, tc := range cases {
		t.Run("POST "+tc.name, func(t *testing.T) {
			srv, store, ctx := adminTenantTestServer(t)
			body := `{"name": "payments", "members": ["alice"], "namespaces": ["ns1"], ` + tc.pipeline + `}`
			req := httptest.NewRequest(http.MethodPost, "/tenants", bytes.NewReader([]byte(body))).WithContext(ctx)
			w := httptest.NewRecorder()
			srv.HandleTenants(w, req)
			if w.Result().StatusCode != http.StatusBadRequest {
				t.Fatalf("POST status = %d, want 400; body=%s", w.Result().StatusCode, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), tc.wantMsg) {
				t.Errorf("POST body = %s, want it to name %q", w.Body.String(), tc.wantMsg)
			}
			if _, err := crdstore.Get[v1alpha1.Tenant](context.Background(), store, "payments", ""); err == nil {
				t.Error("refused POST stored a Tenant")
			}
		})
		t.Run("PUT "+tc.name, func(t *testing.T) {
			srv, store, ctx := adminTenantTestServer(t)
			crdstore.MustSeed(store, &v1alpha1.Tenant{
				ObjectMeta: metav1.ObjectMeta{Name: "payments"},
				Spec:       v1alpha1.TenantSpec{Members: []string{"alice"}, Namespaces: []string{"ns1"}},
			})
			body := `{"name": "payments", "members": ["alice"], "namespaces": ["ns1"], ` + tc.pipeline + `}`
			req := httptest.NewRequest(http.MethodPut, "/tenants/payments", bytes.NewReader([]byte(body))).WithContext(ctx)
			w := httptest.NewRecorder()
			srv.HandleTenantDispatch(w, req)
			if w.Result().StatusCode != http.StatusBadRequest {
				t.Fatalf("PUT status = %d, want 400; body=%s", w.Result().StatusCode, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), tc.wantMsg) {
				t.Errorf("PUT body = %s, want it to name %q", w.Body.String(), tc.wantMsg)
			}
		})
	}

	t.Run("complete block is accepted", func(t *testing.T) {
		srv, _, ctx := adminTenantTestServer(t)
		body := `{"name": "payments", "members": ["alice"], "namespaces": ["ns1"], ` +
			strings.Replace(complete, "%s", `, "exports": [{"job": "a/*", "callers": ["ops"]}]`, 1) + `}`
		req := httptest.NewRequest(http.MethodPost, "/tenants", bytes.NewReader([]byte(body))).WithContext(ctx)
		w := httptest.NewRecorder()
		srv.HandleTenants(w, req)
		if w.Result().StatusCode != http.StatusCreated {
			t.Fatalf("POST status = %d, want 201; body=%s", w.Result().StatusCode, w.Body.String())
		}
	})
}

// TestTenantHandlers_ApiserverInvalidAnswers400 asserts that an apiserver
// validation refusal becomes a 400 with its message, and that any other
// store failure stays a 500.
func TestTenantHandlers_ApiserverInvalidAnswers400(t *testing.T) {
	gvr, err := crdstore.GVRFor[v1alpha1.Tenant]()
	if err != nil {
		t.Fatalf("GVRFor: %v", err)
	}
	body := `{"name": "payments", "members": ["alice"], "namespaces": ["ns1"], "pipelines": {"profile": "lts", "agentNamespace": "ns1"}}`

	t.Run("Invalid becomes 400", func(t *testing.T) {
		srv, store, ctx := adminTenantTestServer(t)
		store.FailNext("create", gvr, apierrors.NewInvalid(
			schema.GroupKind{Group: "varroa.dev", Kind: "Tenant"}, "payments",
			field.ErrorList{field.Required(field.NewPath("spec", "pipelines", "profile"), "")}))
		req := httptest.NewRequest(http.MethodPost, "/tenants", bytes.NewReader([]byte(body))).WithContext(ctx)
		w := httptest.NewRecorder()
		srv.HandleTenants(w, req)
		if w.Result().StatusCode != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%s", w.Result().StatusCode, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "spec.pipelines.profile") {
			t.Errorf("body = %s, want it to name spec.pipelines.profile", w.Body.String())
		}
	})

	t.Run("other store failure stays 500", func(t *testing.T) {
		srv, store, ctx := adminTenantTestServer(t)
		store.FailNext("create", gvr, errors.New("boom"))
		req := httptest.NewRequest(http.MethodPost, "/tenants", bytes.NewReader([]byte(body))).WithContext(ctx)
		w := httptest.NewRecorder()
		srv.HandleTenants(w, req)
		if w.Result().StatusCode != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500; body=%s", w.Result().StatusCode, w.Body.String())
		}
	})
}

func TestTenantPipelinesRetentionRoundTrip(t *testing.T) {
	spec := &v1alpha1.TenantPipelinesSpec{
		Profile:        "p",
		AgentNamespace: "ns",
		Retention: &v1alpha1.TenantPipelinesRetention{
			Runs: "30d",
			Jobs: []v1alpha1.TenantJobRetention{{Job: "release/**", Runs: "365d"}},
		},
	}
	raw, err := json.Marshal(tenantPipelinesEntryFromSpec(spec))
	if err != nil {
		t.Fatalf("marshal entry: %v", err)
	}
	var entry tenantPipelinesEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		t.Fatalf("unmarshal entry: %v", err)
	}
	back := tenantPipelinesSpecFromEntry(&entry)
	if !reflect.DeepEqual(back.Retention, spec.Retention) {
		t.Fatalf("retention after round trip = %+v, want %+v", back.Retention, spec.Retention)
	}
}

func TestValidateTenantPipelinesRejectsBadRetention(t *testing.T) {
	base := func(r *v1alpha1.TenantPipelinesRetention) *tenantPipelinesEntry {
		return &tenantPipelinesEntry{Profile: "p", AgentNamespace: "ns", Retention: r}
	}
	namespaces := []string{"ns"}
	tests := []struct {
		name string
		r    *v1alpha1.TenantPipelinesRetention
		want string
	}{
		{
			name: "valid windows pass",
			r: &v1alpha1.TenantPipelinesRetention{Runs: "30d",
				Jobs: []v1alpha1.TenantJobRetention{{Job: "pr-*", Runs: "7d"}}},
			want: "",
		},
		{name: "bad tenant window", r: &v1alpha1.TenantPipelinesRetention{Runs: "thirty"}, want: "pipelines.retention.runs is invalid"},
		{
			name: "bad job window",
			r:    &v1alpha1.TenantPipelinesRetention{Jobs: []v1alpha1.TenantJobRetention{{Job: "pr-*", Runs: "0d"}}},
			want: "pipelines.retention.jobs[0].runs is invalid",
		},
		{
			name: "empty job glob",
			r:    &v1alpha1.TenantPipelinesRetention{Jobs: []v1alpha1.TenantJobRetention{{Job: "", Runs: "7d"}}},
			want: "pipelines.retention.jobs[0].job is invalid",
		},
		{
			name: "job glob with a leading slash",
			r:    &v1alpha1.TenantPipelinesRetention{Jobs: []v1alpha1.TenantJobRetention{{Job: "/pr-*", Runs: "7d"}}},
			want: "pipelines.retention.jobs[0].job is invalid",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := validateTenantPipelines(base(tt.r), namespaces); got != tt.want {
				t.Fatalf("validateTenantPipelines() = %q, want %q", got, tt.want)
			}
		})
	}
}

// A tenant pipelines admin may change spec.pipelines.concurrencyLimits, the
// same as exports. The stored limit must match the body.
func TestUpdateTenant_TenantAdminMayChangeConcurrencyLimits(t *testing.T) {
	srv, store, ctx := tenantPipelinesTenantTestServer(t, "tenant-admin", "pipelines-admin")
	crdstore.MustSeed(store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: v1alpha1.TenantSpec{
			Members:    []string{"alice"},
			Namespaces: []string{"ns1"},
			Pipelines:  &v1alpha1.TenantPipelinesSpec{Profile: "lts", AgentNamespace: "ns1"},
		},
	})

	body := `{
		"name": "payments",
		"members": ["alice"],
		"namespaces": ["ns1"],
		"pipelines": {
			"profile": "lts",
			"agentNamespace": "ns1",
			"concurrencyLimits": [{"name": "deploys", "jobs": ["deploy/*"], "max": 1}]
		}
	}`
	req := httptest.NewRequest(http.MethodPut, "/tenants/payments", bytes.NewReader([]byte(tenantBodyAt(t, body, storedPaymentsVersion(t, store)))))
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	srv.HandleTenantDispatch(w, req)
	if w.Result().StatusCode != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200; body=%s", w.Result().StatusCode, w.Body.String())
	}

	stored, err := crdstore.Get[v1alpha1.Tenant](context.Background(), store, "payments", "")
	if err != nil {
		t.Fatalf("get stored tenant: %v", err)
	}
	if stored.Spec.Pipelines == nil || len(stored.Spec.Pipelines.ConcurrencyLimits) != 1 ||
		stored.Spec.Pipelines.ConcurrencyLimits[0].Name != "deploys" ||
		stored.Spec.Pipelines.ConcurrencyLimits[0].Max != 1 {
		t.Fatalf("stored concurrencyLimits = %+v, want the deploys limit", stored.Spec.Pipelines)
	}
}

// TestUpdateTenant_TenantAdminMayToggleBadge asserts that a pipelines admin
// turns the anonymous badge on, and that the value is stored.
func TestUpdateTenant_TenantAdminMayToggleBadge(t *testing.T) {
	srv, store, ctx := tenantPipelinesTenantTestServer(t, "tenant-admin", "pipelines-admin")
	crdstore.MustSeed(store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: v1alpha1.TenantSpec{
			Members:    []string{"alice"},
			Namespaces: []string{"ns1"},
			Pipelines:  &v1alpha1.TenantPipelinesSpec{Profile: "lts", AgentNamespace: "ns1"},
		},
	})

	body := `{
		"name": "payments",
		"members": ["alice"],
		"namespaces": ["ns1"],
		"pipelines": {
			"profile": "lts",
			"agentNamespace": "ns1",
			"badge": {"enabled": true}
		}
	}`
	req := httptest.NewRequest(http.MethodPut, "/tenants/payments", bytes.NewReader([]byte(tenantBodyAt(t, body, storedPaymentsVersion(t, store)))))
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	srv.HandleTenantDispatch(w, req)
	if w.Result().StatusCode != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200; body=%s", w.Result().StatusCode, w.Body.String())
	}

	stored, err := crdstore.Get[v1alpha1.Tenant](context.Background(), store, "payments", "")
	if err != nil {
		t.Fatalf("get stored tenant: %v", err)
	}
	if stored.Spec.Pipelines == nil || stored.Spec.Pipelines.Badge == nil || !stored.Spec.Pipelines.Badge.Enabled {
		t.Fatalf("stored badge = %+v, want enabled", stored.Spec.Pipelines)
	}
}

func i32(v int32) *int32 { return &v }

// TestTenantHandlers_PipelinesSlotCountsRoundTrip asserts that the slot counts
// survive a GET, a PUT that changes them, and a PUT that sets standby to 0.
func TestTenantHandlers_PipelinesSlotCountsRoundTrip(t *testing.T) {
	srv, store, ctx := adminTenantTestServer(t)
	crdstore.MustSeed(store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: v1alpha1.TenantSpec{
			Members:    []string{"alice"},
			Namespaces: []string{"ns1"},
			Pipelines: &v1alpha1.TenantPipelinesSpec{
				Profile:        "lts",
				AgentNamespace: "ns1",
				Members:        i32(3),
				Standby:        i32(2),
			},
		},
	})

	getReq := httptest.NewRequest(http.MethodGet, "/tenants/payments", nil)
	getReq = getReq.WithContext(ctx)
	getW := httptest.NewRecorder()
	srv.HandleTenantDispatch(getW, getReq)
	if getW.Result().StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d, want 200; body=%s", getW.Result().StatusCode, getW.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(getW.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	pipelines, ok := got["pipelines"].(map[string]any)
	if !ok {
		t.Fatalf("response pipelines = %v, want an object", got["pipelines"])
	}
	if pipelines["members"] != float64(3) || pipelines["standby"] != float64(2) {
		t.Fatalf("response members/standby = %v/%v, want 3/2", pipelines["members"], pipelines["standby"])
	}

	put := func(body string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/tenants/payments", bytes.NewReader([]byte(tenantBodyAt(t, body, storedPaymentsVersion(t, store)))))
		req = req.WithContext(ctx)
		w := httptest.NewRecorder()
		srv.HandleTenantDispatch(w, req)
		if w.Result().StatusCode != http.StatusOK {
			t.Fatalf("PUT status = %d, want 200; body=%s", w.Result().StatusCode, w.Body.String())
		}
	}
	stored := func() *v1alpha1.TenantPipelinesSpec {
		t.Helper()
		tenant, err := crdstore.Get[v1alpha1.Tenant](context.Background(), store, "payments", "")
		if err != nil {
			t.Fatalf("get stored tenant: %v", err)
		}
		return tenant.Spec.Pipelines
	}

	put(`{
		"name": "payments",
		"members": ["alice"],
		"namespaces": ["ns1"],
		"pipelines": {"profile": "lts", "agentNamespace": "ns1", "members": 4, "standby": 1}
	}`)
	if p := stored(); p.Members == nil || *p.Members != 4 || p.Standby == nil || *p.Standby != 1 {
		t.Fatalf("stored members/standby = %v/%v, want 4/1", p.Members, p.Standby)
	}

	put(`{
		"name": "payments",
		"members": ["alice"],
		"namespaces": ["ns1"],
		"pipelines": {"profile": "lts", "agentNamespace": "ns1", "members": 4, "standby": 0}
	}`)
	if p := stored(); p.Standby == nil || *p.Standby != 0 {
		t.Fatalf("stored standby = %v, want a non-nil 0", p.Standby)
	}
}

// TestTenantHandlers_UpdateExports_TenantAdminKeepsSlotCounts asserts that a
// tenant pipelines admin who saves exports keeps the stored slot counts.
func TestTenantHandlers_UpdateExports_TenantAdminKeepsSlotCounts(t *testing.T) {
	srv, store, ctx := tenantPipelinesTenantTestServer(t, "tenant-admin", "pipelines-admin")
	crdstore.MustSeed(store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: v1alpha1.TenantSpec{
			Members:    []string{"alice"},
			Namespaces: []string{"ns1"},
			Pipelines: &v1alpha1.TenantPipelinesSpec{
				Profile:        "lts",
				AgentNamespace: "ns1",
				Members:        i32(2),
				Standby:        i32(1),
			},
		},
	})

	body := `{
		"name": "payments",
		"members": ["alice"],
		"namespaces": ["ns1"],
		"pipelines": {
			"profile": "lts",
			"agentNamespace": "ns1",
			"members": 2,
			"standby": 1,
			"exports": [{"job": "release/*", "callers": ["search"]}]
		}
	}`
	req := httptest.NewRequest(http.MethodPut, "/tenants/payments", bytes.NewReader([]byte(tenantBodyAt(t, body, storedPaymentsVersion(t, store)))))
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	srv.HandleTenantDispatch(w, req)
	if w.Result().StatusCode != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200; body=%s", w.Result().StatusCode, w.Body.String())
	}

	stored, err := crdstore.Get[v1alpha1.Tenant](context.Background(), store, "payments", "")
	if err != nil {
		t.Fatalf("get stored tenant: %v", err)
	}
	p := stored.Spec.Pipelines
	if p == nil || p.Members == nil || *p.Members != 2 || p.Standby == nil || *p.Standby != 1 {
		t.Fatalf("stored members/standby = %+v, want 2/1 unchanged", p)
	}
	if len(p.Exports) != 1 {
		t.Fatalf("stored exports = %+v, want the grant carried", p.Exports)
	}
}

func TestValidateTenantPipelinesRejectsBadSlotCounts(t *testing.T) {
	namespaces := []string{"ns"}
	tests := []struct {
		name    string
		members *int32
		standby *int32
		want    string
	}{
		{name: "members zero", members: i32(0), want: "pipelines.members must be between 1 and 16"},
		{name: "members seventeen", members: i32(17), want: "pipelines.members must be between 1 and 16"},
		{name: "standby negative", standby: i32(-1), want: "pipelines.standby must be between 0 and 8"},
		{name: "standby nine", standby: i32(9), want: "pipelines.standby must be between 0 and 8"},
		{name: "bounds pass", members: i32(16), standby: i32(8), want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &tenantPipelinesEntry{Profile: "p", AgentNamespace: "ns", Members: tt.members, Standby: tt.standby}
			if got := validateTenantPipelines(p, namespaces); got != tt.want {
				t.Fatalf("validateTenantPipelines() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestTenantPlacementEntryCarriesTheStaleFlag asserts each member entry
// maps the stale flag from the stored status.
func TestTenantPlacementEntryCarriesTheStaleFlag(t *testing.T) {
	slot := int32(0)
	entry := tenantPlacementEntryFromStatus(&v1alpha1.TenantPlacementStatus{
		Cell: "cell-a", CellNamespace: "cells",
		Members: []v1alpha1.TenantMemberStatus{
			{Cell: "cell-a", CellNamespace: "cells", Role: v1alpha1.TenantMemberRoleActive, Slot: &slot, Applied: true},
			{Cell: "cell-c", CellNamespace: "cells", Role: v1alpha1.TenantMemberRoleStandby, Applied: true, Stale: true},
		},
	})
	if entry == nil || len(entry.Members) != 2 {
		t.Fatalf("entry = %+v, want two members", entry)
	}
	if entry.Members[0].Stale || !entry.Members[1].Stale {
		t.Errorf("stale flags = %t/%t, want false/true", entry.Members[0].Stale, entry.Members[1].Stale)
	}
}

// TestTenantPlacementEntryCarriesTheDrainingFlag asserts each member entry
// maps the draining flag from the stored status, and the wire shape names it.
func TestTenantPlacementEntryCarriesTheDrainingFlag(t *testing.T) {
	slot := int32(1)
	entry := tenantPlacementEntryFromStatus(&v1alpha1.TenantPlacementStatus{
		Cell: "cell-a", CellNamespace: "cells",
		Members: []v1alpha1.TenantMemberStatus{
			{Cell: "cell-a", CellNamespace: "cells", Role: v1alpha1.TenantMemberRoleActive, Slot: &slot, Applied: true, Stale: true, Draining: true},
		},
	})
	if entry == nil || len(entry.Members) != 1 {
		t.Fatalf("entry = %+v, want one member", entry)
	}
	if !entry.Members[0].Draining {
		t.Error("draining = false, want true")
	}
	raw, err := json.Marshal(entry.Members[0])
	if err != nil {
		t.Fatalf("marshal member: %v", err)
	}
	if !strings.Contains(string(raw), `"draining":true`) {
		t.Errorf("member JSON = %s, want draining:true", raw)
	}
}

// pipelinesServiceAccounts reads spec.pipelines.serviceAccounts from a
// Tenant response body.
func pipelinesServiceAccounts(t *testing.T, body string) []string {
	t.Helper()
	var doc struct {
		Pipelines struct {
			ServiceAccounts []string `json:"serviceAccounts"`
		} `json:"pipelines"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("decode Tenant body: %v; body=%s", err, body)
	}
	return doc.Pipelines.ServiceAccounts
}

// TestTenantHandlers_ServiceAccountsRoundTrip proves that the ServiceAccount
// list survives a create, a read, an update, and an update with no names.
func TestTenantHandlers_ServiceAccountsRoundTrip(t *testing.T) {
	srv, store, ctx := adminTenantTestServer(t)
	create := `{"name":"payments","members":["alice"],"namespaces":["ns1"],
		"pipelines":{"profile":"lts","agentNamespace":"ns1","serviceAccounts":["deployer","reporter"]}}`
	req := httptest.NewRequest(http.MethodPost, "/tenants", strings.NewReader(create)).WithContext(ctx)
	w := httptest.NewRecorder()
	srv.HandleTenants(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST status = %d, want 201; body=%s", w.Code, w.Body.String())
	}
	want := []string{"deployer", "reporter"}
	stored, err := crdstore.Get[v1alpha1.Tenant](context.Background(), store, "payments", "")
	if err != nil {
		t.Fatalf("get stored tenant: %v", err)
	}
	if !reflect.DeepEqual(stored.Spec.Pipelines.ServiceAccounts, want) {
		t.Fatalf("stored list = %v, want %v", stored.Spec.Pipelines.ServiceAccounts, want)
	}

	req = httptest.NewRequest(http.MethodGet, "/tenants/payments", nil).WithContext(ctx)
	w = httptest.NewRecorder()
	srv.HandleTenantDispatch(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if got := pipelinesServiceAccounts(t, w.Body.String()); !reflect.DeepEqual(got, want) {
		t.Fatalf("GET list = %v, want %v", got, want)
	}

	put := func(list string) {
		t.Helper()
		body := `{"name":"payments","members":["alice"],"namespaces":["ns1"],
			"pipelines":{"profile":"lts","agentNamespace":"ns1"` + list + `}}`
		req := httptest.NewRequest(http.MethodPut, "/tenants/payments", bytes.NewReader([]byte(tenantBodyAt(t, body, storedPaymentsVersion(t, store)))))
		req = req.WithContext(ctx)
		w := httptest.NewRecorder()
		srv.HandleTenantDispatch(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("PUT status = %d, want 200; body=%s", w.Code, w.Body.String())
		}
	}
	put(`,"serviceAccounts":["deployer","auditor"]`)
	stored, err = crdstore.Get[v1alpha1.Tenant](context.Background(), store, "payments", "")
	if err != nil {
		t.Fatalf("get stored tenant: %v", err)
	}
	if want := []string{"deployer", "auditor"}; !reflect.DeepEqual(stored.Spec.Pipelines.ServiceAccounts, want) {
		t.Fatalf("PUT stored list = %v, want %v", stored.Spec.Pipelines.ServiceAccounts, want)
	}

	put(``)
	stored, err = crdstore.Get[v1alpha1.Tenant](context.Background(), store, "payments", "")
	if err != nil {
		t.Fatalf("get stored tenant: %v", err)
	}
	if len(stored.Spec.Pipelines.ServiceAccounts) != 0 {
		t.Fatalf("PUT with no names stored %v, want none", stored.Spec.Pipelines.ServiceAccounts)
	}
}

// TestTenantHandlers_ServiceAccountsTenantAdminRefused proves that a tenant
// pipelines administrator cannot change the ServiceAccount list, and that the
// stored list stays.
func TestTenantHandlers_ServiceAccountsTenantAdminRefused(t *testing.T) {
	srv, store, ctx := tenantPipelinesTenantTestServer(t, "tenant-admin", "pipelines-admin")
	crdstore.MustSeed(store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: v1alpha1.TenantSpec{
			Members:    []string{"alice"},
			Namespaces: []string{"ns1"},
			Pipelines: &v1alpha1.TenantPipelinesSpec{
				Profile: "lts", AgentNamespace: "ns1", ServiceAccounts: []string{"deployer"},
			},
		},
	})
	body := `{"name":"payments","members":["alice"],"namespaces":["ns1"],
		"pipelines":{"profile":"lts","agentNamespace":"ns1","serviceAccounts":["reporter"]}}`
	req := httptest.NewRequest(http.MethodPut, "/tenants/payments", bytes.NewReader([]byte(tenantBodyAt(t, body, storedPaymentsVersion(t, store)))))
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	srv.HandleTenantDispatch(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("PUT status = %d, want 403; body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "a tenant pipelines admin may change only exports, concurrency limits, badge, triggers, and secrets") {
		t.Errorf("refusal text = %s", w.Body.String())
	}
	stored, err := crdstore.Get[v1alpha1.Tenant](context.Background(), store, "payments", "")
	if err != nil {
		t.Fatalf("get stored tenant: %v", err)
	}
	if want := []string{"deployer"}; !reflect.DeepEqual(stored.Spec.Pipelines.ServiceAccounts, want) {
		t.Fatalf("stored list = %v, want %v", stored.Spec.Pipelines.ServiceAccounts, want)
	}
}

// TestUpdateTenant_TenantAdminMayToggleBadgeWithEmptyServiceAccounts proves
// that a stored empty ServiceAccount list does not block a tenant pipelines
// administrator's badge change.
func TestUpdateTenant_TenantAdminMayToggleBadgeWithEmptyServiceAccounts(t *testing.T) {
	srv, store, ctx := tenantPipelinesTenantTestServer(t, "tenant-admin", "pipelines-admin")
	// The object holds an explicit empty list, as kubectl writes it. A typed
	// seed would drop the empty list, so the object is seeded unstructured.
	gvr, err := crdstore.GVRFor[v1alpha1.Tenant]()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SeedObject(gvr, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "varroa.dev/v1alpha1",
		"kind":       "Tenant",
		"metadata":   map[string]any{"name": "payments"},
		"spec": map[string]any{
			"members":    []any{"alice"},
			"namespaces": []any{"ns1"},
			"pipelines": map[string]any{
				"profile":         "lts",
				"agentNamespace":  "ns1",
				"serviceAccounts": []any{},
			},
		},
	}}); err != nil {
		t.Fatal(err)
	}

	body := `{
		"name": "payments",
		"members": ["alice"],
		"namespaces": ["ns1"],
		"pipelines": {
			"profile": "lts",
			"agentNamespace": "ns1",
			"badge": {"enabled": true}
		}
	}`
	req := httptest.NewRequest(http.MethodPut, "/tenants/payments", bytes.NewReader([]byte(tenantBodyAt(t, body, storedPaymentsVersion(t, store)))))
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	srv.HandleTenantDispatch(w, req)
	if w.Result().StatusCode != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200; body=%s", w.Result().StatusCode, w.Body.String())
	}
}

// TestTenantHandlers_ReleaseNamespaceRefused proves that the BFF refuses the
// namespace of the Varroa release as an agent namespace, on create and update,
// for a full administrator and for a tenant pipelines administrator.
func TestTenantHandlers_ReleaseNamespaceRefused(t *testing.T) {
	const want = "pipelines.agentNamespace must not be the namespace of the Varroa release"
	const release = "varroa-system"

	t.Run("The release namespace is refused as an agent namespace", func(t *testing.T) {
		t.Run("POST", func(t *testing.T) {
			srv, _, ctx := adminTenantTestServer(t)
			srv.deps.OperatorNamespace = release
			body := `{"name":"payments","members":["alice"],"namespaces":["varroa-system"],
				"pipelines":{"profile":"lts","agentNamespace":"varroa-system"}}`
			req := httptest.NewRequest(http.MethodPost, "/tenants", bytes.NewReader([]byte(body)))
			req = req.WithContext(ctx)
			w := httptest.NewRecorder()
			srv.HandleTenants(w, req)
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), want) {
				t.Fatalf("POST status = %d, body = %s; want 400 with %q", w.Code, w.Body.String(), want)
			}
		})

		t.Run("PUT", func(t *testing.T) {
			srv, store, ctx := adminTenantTestServer(t)
			srv.deps.OperatorNamespace = release
			crdstore.MustSeed(store, &v1alpha1.Tenant{
				ObjectMeta: metav1.ObjectMeta{Name: "payments"},
				Spec: v1alpha1.TenantSpec{
					Members:    []string{"alice"},
					Namespaces: []string{"varroa-system"},
					Pipelines:  &v1alpha1.TenantPipelinesSpec{Profile: "lts", AgentNamespace: "varroa-system"},
				},
			})
			body := `{"name":"payments","members":["alice"],"namespaces":["varroa-system"],
				"pipelines":{"profile":"lts","agentNamespace":"varroa-system"}}`
			req := httptest.NewRequest(http.MethodPut, "/tenants/payments",
				bytes.NewReader([]byte(tenantBodyAt(t, body, storedPaymentsVersion(t, store)))))
			req = req.WithContext(ctx)
			w := httptest.NewRecorder()
			srv.HandleTenantDispatch(w, req)
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), want) {
				t.Fatalf("PUT status = %d, body = %s; want 400 with %q", w.Code, w.Body.String(), want)
			}
		})
	})

	t.Run("A tenant pipelines administrator gets the same 400", func(t *testing.T) {
		srv, store, ctx := tenantPipelinesTenantTestServer(t, "tenant-admin", "pipelines-admin")
		srv.deps.OperatorNamespace = release
		crdstore.MustSeed(store, &v1alpha1.Tenant{
			ObjectMeta: metav1.ObjectMeta{Name: "payments"},
			Spec: v1alpha1.TenantSpec{
				Members:    []string{"alice"},
				Namespaces: []string{"varroa-system"},
				Pipelines:  &v1alpha1.TenantPipelinesSpec{Profile: "lts", AgentNamespace: "varroa-system"},
			},
		})
		body := `{"name":"payments","members":["alice"],"namespaces":["varroa-system"],
			"pipelines":{"profile":"lts","agentNamespace":"varroa-system"}}`
		req := httptest.NewRequest(http.MethodPut, "/tenants/payments",
			bytes.NewReader([]byte(tenantBodyAt(t, body, storedPaymentsVersion(t, store)))))
		req = req.WithContext(ctx)
		w := httptest.NewRecorder()
		srv.HandleTenantDispatch(w, req)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("PUT status = %d, body = %s; want 400 with %q", w.Code, w.Body.String(), want)
		}
	})
}

// TestTenantTaskExports covers spec.pipelines.exports[].tasks. With agent tasks off,
// no read shows a task export, and no write changes one.
func TestTenantTaskExports(t *testing.T) {
	jobs := v1alpha1.TenantExport{Job: "release/*", Callers: []string{"search"}}
	review := v1alpha1.TenantExport{Tasks: []string{"review"}, Callers: []string{"search"}}
	locks := v1alpha1.TenantExport{Locks: []string{"deploy-*"}, Callers: []string{"search"}}
	setup := func(t *testing.T, on bool, exports ...v1alpha1.TenantExport) (*Server, *crdstore.Fake, context.Context) {
		t.Helper()
		srv, store, ctx := adminTenantTestServer(t)
		srv.deps.AgentTasks = on
		crdstore.MustSeed(store, &v1alpha1.Tenant{
			ObjectMeta: metav1.ObjectMeta{Name: "payments"},
			Spec: v1alpha1.TenantSpec{Namespaces: []string{"ns1"}, Pipelines: &v1alpha1.TenantPipelinesSpec{
				Profile: "lts", AgentNamespace: "ns1", Exports: exports}},
		})
		return srv, store, ctx
	}
	put := func(t *testing.T, srv *Server, store *crdstore.Fake, ctx context.Context, exports string) *httptest.ResponseRecorder {
		t.Helper()
		return putTenant(ctx, t, srv, tenantBodyAt(t, `{"name":"payments","displayName":"Payments","namespaces":["ns1"],
			"pipelines":{"profile":"lts","agentNamespace":"ns1","exports":`+exports+`}}`, storedPaymentsVersion(t, store)))
	}
	wantStored := func(t *testing.T, store *crdstore.Fake, want ...v1alpha1.TenantExport) {
		t.Helper()
		got, err := crdstore.Get[v1alpha1.Tenant](context.Background(), store, "payments", "")
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Spec.Pipelines.Exports) != len(want) || len(want) > 0 && !reflect.DeepEqual(got.Spec.Pipelines.Exports, want) {
			t.Errorf("stored exports = %+v, want %+v", got.Spec.Pipelines.Exports, want)
		}
	}
	// read answers the raw text of the detail and of the list.
	read := func(t *testing.T, srv *Server, ctx context.Context) (detail, list string) {
		t.Helper()
		d, l := httptest.NewRecorder(), httptest.NewRecorder()
		srv.HandleTenantDispatch(d, httptest.NewRequest(http.MethodGet, "/tenants/payments", nil).WithContext(ctx))
		srv.HandleTenants(l, httptest.NewRequest(http.MethodGet, "/tenants", nil).WithContext(ctx))
		if d.Code != http.StatusOK || l.Code != http.StatusOK {
			t.Fatalf("reads = %d and %d, want 200", d.Code, l.Code)
		}
		return d.Body.String(), l.Body.String()
	}

	t.Run("on: read, add, change, and remove", func(t *testing.T) {
		srv, store, ctx := setup(t, true, jobs)
		for _, step := range []struct {
			body string
			want []v1alpha1.TenantExport
		}{
			{`[{"job":"release/*","callers":["search"]},{"tasks":["review"],"callers":["search"]}]`, []v1alpha1.TenantExport{jobs, review}},
			{`[{"job":"release/*","callers":["search"]},{"tasks":["review","fix"],"callers":["search"]}]`,
				[]v1alpha1.TenantExport{jobs, {Tasks: []string{"review", "fix"}, Callers: []string{"search"}}}},
			{`[{"job":"release/*","callers":["search"]}]`, []v1alpha1.TenantExport{jobs}},
		} {
			if w := put(t, srv, store, ctx, step.body); w.Code != http.StatusOK {
				t.Fatalf("PUT %s = %d %s, want 200", step.body, w.Code, w.Body)
			}
			wantStored(t, store, step.want...)
			detail, list := read(t, srv, ctx)
			if shown := strings.Contains(detail, `"tasks":["review"`) && strings.Contains(list, `"tasks":["review"`); shown != (len(step.want) == 2) {
				t.Errorf("the reads after %s are %s and %s", step.body, detail, list)
			}
		}
	})
	t.Run("off: a read has no field and no empty entry", func(t *testing.T) {
		srv, _, ctx := setup(t, false, jobs, review, locks)
		detail, list := read(t, srv, ctx)
		for _, text := range []string{detail, list} {
			if strings.Contains(text, "tasks") || strings.Contains(text, "review") || strings.Count(text, `"callers"`) != 2 {
				t.Errorf("read = %s, want the job export and the lock export alone", text)
			}
		}
	})
	t.Run("off: an unrelated save keeps the stored entry", func(t *testing.T) {
		srv, store, ctx := setup(t, false, jobs, review, locks)
		w := put(t, srv, store, ctx, `[{"job":"release/*","callers":["search"]},{"locks":["deploy-*"],"callers":["search"]}]`)
		if w.Code != http.StatusOK {
			t.Fatalf("PUT = %d %s, want 200", w.Code, w.Body)
		}
		wantStored(t, store, jobs, review, locks)
		if w := put(t, srv, store, ctx, `[]`); w.Code != http.StatusOK {
			t.Fatalf("PUT = %d %s, want 200", w.Code, w.Body)
		}
		wantStored(t, store, review)
	})
	t.Run("off: a body that repeats the stored entry passes", func(t *testing.T) {
		srv, store, ctx := setup(t, false, jobs, review)
		if w := put(t, srv, store, ctx, `[{"job":"release/*","callers":["search"]},{"tasks":["review"],"callers":["search"]}]`); w.Code != http.StatusOK {
			t.Fatalf("PUT = %d %s, want 200", w.Code, w.Body)
		}
		wantStored(t, store, jobs, review)
	})
	t.Run("off: an added or changed entry is refused", func(t *testing.T) {
		srv, store, ctx := setup(t, false, jobs, review)
		for _, body := range []string{
			`[{"job":"release/*","callers":["search"]},{"tasks":["review","fix"],"callers":["search"]}]`,
			`[{"tasks":["review"],"callers":["search","alpha"]}]`,
		} {
			if w := put(t, srv, store, ctx, body); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "agent tasks are off") {
				t.Errorf("PUT %s = %d %s, want 400 that names the feature", body, w.Code, w.Body)
			}
		}
		wantStored(t, store, jobs, review)
		w := httptest.NewRecorder()
		srv.HandleTenants(w, httptest.NewRequest(http.MethodPost, "/tenants", strings.NewReader(`{"name":"beta","namespaces":["ns2"],
			"pipelines":{"profile":"lts","agentNamespace":"ns2","exports":[{"tasks":["review"],"callers":["search"]}]}}`)).WithContext(ctx))
		if w.Code != http.StatusBadRequest {
			t.Errorf("POST = %d %s, want 400", w.Code, w.Body)
		}
	})
	t.Run("off: a tenant pipelines admin keeps the entry too", func(t *testing.T) {
		srv, store, ctx := tenantPipelinesTenantTestServer(t, "bob", "pipelines-admin")
		crdstore.MustSeed(store, &v1alpha1.Tenant{
			ObjectMeta: metav1.ObjectMeta{Name: "payments"},
			Spec: v1alpha1.TenantSpec{DisplayName: "Payments", Namespaces: []string{"ns1"}, Pipelines: &v1alpha1.TenantPipelinesSpec{
				Profile: "lts", AgentNamespace: "ns1", Exports: []v1alpha1.TenantExport{review}}},
		})
		if w := put(t, srv, store, ctx, `[{"job":"release/*","callers":["search"]}]`); w.Code != http.StatusOK {
			t.Fatalf("PUT = %d %s, want 200", w.Code, w.Body)
		}
		wantStored(t, store, review, jobs)
	})
	t.Run("a removal of the pipelines section", func(t *testing.T) {
		remove := func(srv *Server, store *crdstore.Fake, ctx context.Context) *httptest.ResponseRecorder {
			return putTenant(ctx, t, srv, tenantBodyAt(t, `{"name":"payments","displayName":"Payments","namespaces":["ns1"]}`, storedPaymentsVersion(t, store)))
		}
		srv, store, ctx := setup(t, false, jobs, review)
		if w := remove(srv, store, ctx); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "exports of agent tasks") || !strings.Contains(w.Body.String(), "agentTasks.enabled") {
			t.Errorf("off: PUT = %d %s, want 400 that names the reason", w.Code, w.Body)
		}
		wantStored(t, store, jobs, review)

		for on, exports := range map[bool][]v1alpha1.TenantExport{true: {jobs, review}, false: {jobs}} {
			srv, store, ctx = setup(t, on, exports...)
			if w := remove(srv, store, ctx); w.Code != http.StatusOK {
				t.Fatalf("tasks on = %v: PUT = %d %s, want 200", on, w.Code, w.Body)
			}
			got, err := crdstore.Get[v1alpha1.Tenant](ctx, store, "payments", "")
			if err != nil || got.Spec.Pipelines != nil {
				t.Errorf("tasks on = %v: pipelines = %+v, %v; want none", on, got.Spec.Pipelines, err)
			}
		}
	})
	t.Run("an empty list of tasks", func(t *testing.T) {
		for _, on := range []bool{true, false} {
			srv, store, ctx := setup(t, on, jobs, v1alpha1.TenantExport{Tasks: []string{}, Callers: []string{"search"}})
			detail, list := read(t, srv, ctx)
			if strings.Count(detail, `"callers"`) != 1 || strings.Count(list, `"callers"`) != 1 {
				t.Errorf("tasks on = %v: reads = %s and %s, want the job export alone", on, detail, list)
			}
			// The save of what the read shows passes, and it removes the empty entry.
			if w := put(t, srv, store, ctx, `[{"job":"release/*","callers":["search"]}]`); w.Code != http.StatusOK {
				t.Fatalf("tasks on = %v: PUT = %d %s, want 200", on, w.Code, w.Body)
			}
			wantStored(t, store, jobs)
			if w := put(t, srv, store, ctx, `[{"tasks":[],"callers":["search"]}]`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "exports[0].tasks") {
				t.Errorf("tasks on = %v: PUT of an empty list = %d %s, want 400", on, w.Code, w.Body)
			}
		}
	})
}
