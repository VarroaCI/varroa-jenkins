package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// seedRawPayments stores the Tenant payments as kubectl writes it. more adds
// fields to spec, and morePipelines adds fields to spec.pipelines. A typed seed
// drops each empty list, so the object is unstructured.
func seedRawPayments(t *testing.T, store *crdstore.Fake, more, morePipelines map[string]any) {
	t.Helper()
	gvr, err := crdstore.GVRFor[v1alpha1.Tenant]()
	if err != nil {
		t.Fatal(err)
	}
	pipelines := map[string]any{"profile": "lts", "agentNamespace": "ns1"}
	for k, v := range morePipelines {
		pipelines[k] = v
	}
	spec := map[string]any{"namespaces": []any{"ns1"}, "pipelines": pipelines}
	for k, v := range more {
		spec[k] = v
	}
	if err := store.SeedObject(gvr, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "varroa.dev/v1alpha1",
		"kind":       "Tenant",
		"metadata":   map[string]any{"name": "payments"},
		"spec":       spec,
	}}); err != nil {
		t.Fatal(err)
	}
}

// putChangedRead reads the Tenant payments, applies change to the answer, and
// sends the whole answer back.
func putChangedRead(ctx context.Context, t *testing.T, srv *Server, change func(body map[string]any)) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	srv.HandleTenantDispatch(w, httptest.NewRequest(http.MethodGet, "/tenants/payments", nil).WithContext(ctx))
	if w.Code != http.StatusOK {
		t.Fatalf("GET status %d: %s", w.Code, w.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	change(body)
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return putTenant(ctx, t, srv, string(raw))
}

func turnBadgeOn(body map[string]any) {
	body["pipelines"].(map[string]any)["badge"] = map[string]any{"enabled": true}
}

func storedPayments(t *testing.T, store *crdstore.Fake) v1alpha1.TenantSpec {
	t.Helper()
	tenant, err := crdstore.Get[v1alpha1.Tenant](context.Background(), store, "payments", "")
	if err != nil {
		t.Fatal(err)
	}
	return tenant.Spec
}

// TestUpdateTenant_AcceptsItsOwnRead sends the answer of a GET back with one
// changed tenant-owned field. Each stored Tenant is valid for the CRD, and the
// GET leaves its empty fields out.
func TestUpdateTenant_AcceptsItsOwnRead(t *testing.T) {
	callers := map[string]func(*testing.T) (*Server, *crdstore.Fake, context.Context){
		"tenant pipelines admin": func(t *testing.T) (*Server, *crdstore.Fake, context.Context) {
			return tenantPipelinesTenantTestServer(t, "tenant-admin", "pipelines-admin")
		},
		"administrator": adminTenantTestServer,
	}
	for name, tc := range map[string]struct{ spec, pipelines map[string]any }{
		"no members and no subjects":  {},
		"empty members and subjects":  {spec: map[string]any{"members": []any{}, "subjects": []any{}}},
		"an empty notifications":      {pipelines: map[string]any{"notifications": map[string]any{}}},
		"an empty retention job list": {pipelines: map[string]any{"retention": map[string]any{"runs": "30d", "jobs": []any{}}}},
	} {
		for caller, server := range callers {
			t.Run(name+"/"+caller, func(t *testing.T) {
				srv, store, ctx := server(t)
				seedRawPayments(t, store, tc.spec, tc.pipelines)
				if w := putChangedRead(ctx, t, srv, turnBadgeOn); w.Code != http.StatusOK {
					t.Fatalf("PUT status %d: %s", w.Code, w.Body)
				}
				spec := storedPayments(t, store)
				if spec.Pipelines == nil || spec.Pipelines.Badge == nil || !spec.Pipelines.Badge.Enabled {
					t.Errorf("stored pipelines %+v, want the badge on", spec.Pipelines)
				}
				if len(spec.Members) != 0 || len(spec.Subjects) != 0 {
					t.Errorf("stored members %v and subjects %v, want none", spec.Members, spec.Subjects)
				}
			})
		}
	}
}

// TestUpdateTenant_TenantAdminCannotAddAccess adds a subject and a member to a
// Tenant that has neither.
func TestUpdateTenant_TenantAdminCannotAddAccess(t *testing.T) {
	for name, change := range map[string]func(map[string]any){
		"a subject": func(b map[string]any) {
			b["subjects"] = []any{map[string]any{"kind": "User", "name": "tenant-admin"}}
		},
		"a member": func(b map[string]any) { b["members"] = []any{"tenant-admin"} },
	} {
		t.Run(name, func(t *testing.T) {
			srv, store, ctx := tenantPipelinesTenantTestServer(t, "tenant-admin", "pipelines-admin")
			seedRawPayments(t, store, nil, nil)
			if w := putChangedRead(ctx, t, srv, change); w.Code != http.StatusForbidden {
				t.Fatalf("PUT status %d: %s", w.Code, w.Body)
			}
			if spec := storedPayments(t, store); len(spec.Members) != 0 || len(spec.Subjects) != 0 {
				t.Errorf("the refused write stored members %v and subjects %v", spec.Members, spec.Subjects)
			}
		})
	}
}

// TestCreateTenant_WithoutMembersAndSubjects creates a Tenant with neither field
// on both create paths. The answer is equal to the answer for one member.
func TestCreateTenant_WithoutMembersAndSubjects(t *testing.T) {
	create := func(t *testing.T, method, body string) (*httptest.ResponseRecorder, v1alpha1.TenantSpec) {
		t.Helper()
		srv, store, ctx := adminTenantTestServer(t)
		w := httptest.NewRecorder()
		if method == http.MethodPut {
			w = putTenant(ctx, t, srv, body)
		} else {
			srv.HandleTenants(w, httptest.NewRequest(method, "/tenants", strings.NewReader(body)).WithContext(ctx))
		}
		if w.Code >= http.StatusBadRequest {
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}
		return w, storedPayments(t, store)
	}
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		t.Run(method, func(t *testing.T) {
			with, _ := create(t, method, `{"name": "payments", "namespaces": ["ns1"], "members": ["alice"]}`)
			without, spec := create(t, method, `{"name": "payments", "namespaces": ["ns1"]}`)
			if without.Code != with.Code || without.Body.String() != with.Body.String() {
				t.Errorf("answer %d %s, want %d %s", without.Code, without.Body, with.Code, with.Body)
			}
			if len(spec.Members) != 0 || len(spec.Subjects) != 0 || len(spec.Namespaces) != 1 {
				t.Errorf("stored %+v", spec)
			}
		})
	}
}
