package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// declarationsJSON is spec.pipelines.secrets with one declaration.
const declarationsJSON = `{"credentials": [{"id": "deploy-key", "kind": "usernamePassword", "use": "pipeline",
	"username": "deploy", "encoding": "text", "allowedHosts": ["git.example.org"],
	"from": {"engine": "main", "role": "app-main", "path": "kv/app", "fields": {"password": "token"}}}]}`

// secretsTenantBody answers a PUT body for the tenant payments. An empty secrets
// leaves the block out.
func secretsTenantBody(secrets, more string) string {
	if secrets != "" {
		more += `, "secrets": ` + secrets
	}
	return fmt.Sprintf(`{"name": "payments", "members": ["alice"], "namespaces": ["ns1"],
		"pipelines": {"profile": "lts", "agentNamespace": "ns1"%s}}`, more)
}

func declared(t *testing.T) *v1alpha1.TenantSecretsSpec {
	t.Helper()
	var out v1alpha1.TenantSecretsSpec
	if err := json.Unmarshal([]byte(declarationsJSON), &out); err != nil {
		t.Fatal(err)
	}
	return &out
}

func seedSecretsTenant(store *crdstore.Fake, secrets *v1alpha1.TenantSecretsSpec) {
	crdstore.MustSeed(store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: v1alpha1.TenantSpec{Members: []string{"alice"}, Namespaces: []string{"ns1"},
			Pipelines: &v1alpha1.TenantPipelinesSpec{Profile: "lts", AgentNamespace: "ns1", Secrets: secrets}},
	})
}

func storedSecrets(t *testing.T, store *crdstore.Fake) *v1alpha1.TenantSecretsSpec {
	t.Helper()
	tenant, err := crdstore.Get[v1alpha1.Tenant](context.Background(), store, "payments", "")
	if err != nil {
		t.Fatal(err)
	}
	if tenant.Spec.Pipelines == nil {
		return nil
	}
	return tenant.Spec.Pipelines.Secrets
}

// TestTenantAdminWritesDeclaration adds a declaration as a pipelines administrator
// who is no Varroa administrator. The next read gives the whole block.
func TestTenantAdminWritesDeclaration(t *testing.T) {
	srv, store, ctx := tenantPipelinesTenantTestServer(t, "tenant-admin", "pipelines-admin")
	srv.deps.SecretsEngine = true
	seedSecretsTenant(store, nil)
	if w := putTenant(ctx, t, srv, tenantBodyAt(t, secretsTenantBody(declarationsJSON, ""), storedPaymentsVersion(t, store))); w.Code != http.StatusOK {
		t.Fatalf("PUT status %d: %s", w.Code, w.Body)
	}
	if got := storedSecrets(t, store); !reflect.DeepEqual(got, declared(t)) {
		t.Errorf("stored %+v", got)
	}
	w := httptest.NewRecorder()
	srv.HandleTenantDispatch(w, httptest.NewRequest(http.MethodGet, "/tenants/payments", nil).WithContext(ctx))
	var got tenantEntry
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
		t.Fatalf("GET status %d, %v", w.Code, err)
	}
	if got.Pipelines == nil || !reflect.DeepEqual(got.Pipelines.Secrets, declared(t)) {
		t.Errorf("GET %s, want the whole block", w.Body)
	}

	// The same right removes it, and it reaches no other field.
	other := tenantBodyAt(t, secretsTenantBody("", `, "cellPool": "large"`), storedPaymentsVersion(t, store))
	if w := putTenant(ctx, t, srv, other); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "secrets") {
		t.Errorf("a changed pool: status %d: %s", w.Code, w.Body)
	}
	if w := putTenant(ctx, t, srv, tenantBodyAt(t, secretsTenantBody("", ""), storedPaymentsVersion(t, store))); w.Code != http.StatusOK || storedSecrets(t, store) != nil {
		t.Errorf("the removal: status %d: %s", w.Code, w.Body)
	}
}

// TestOtherCallerCannotWriteDeclaration sends the same PUT with the right to read
// the tenant alone.
func TestOtherCallerCannotWriteDeclaration(t *testing.T) {
	srv, store, ctx := tenantPipelinesTenantTestServer(t, "tenant-reader", "pipelines-reader")
	srv.deps.SecretsEngine = true
	seedSecretsTenant(store, nil)
	version := storedPaymentsVersion(t, store)
	if w := putTenant(ctx, t, srv, tenantBodyAt(t, secretsTenantBody(declarationsJSON, ""), version)); w.Code != http.StatusForbidden {
		t.Errorf("PUT status %d: %s", w.Code, w.Body)
	}
	if storedSecrets(t, store) != nil || storedPaymentsVersion(t, store) != version {
		t.Error("the refused write changed the Tenant")
	}
}

// TestDeclarationChangeWithFeatureOff changes the block with the secrets engine
// off, on each path that writes a Tenant. A write that repeats the block passes.
func TestDeclarationChangeWithFeatureOff(t *testing.T) {
	refused := func(t *testing.T, w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "secretsEngine.enabled") {
			t.Errorf("status %d: %s", w.Code, w.Body)
		}
	}
	changed := strings.Replace(declarationsJSON, "app-main", "app-other", 1)
	noPipelines := `{"name": "payments", "members": ["alice"], "namespaces": ["ns1"]}`
	for name, tc := range map[string]struct {
		stored *v1alpha1.TenantSecretsSpec
		body   string
		want   int
	}{
		"a new declaration":         {nil, secretsTenantBody(declarationsJSON, ""), http.StatusBadRequest},
		"a changed role":            {declared(t), secretsTenantBody(changed, ""), http.StatusBadRequest},
		"a removed block":           {declared(t), secretsTenantBody("", ""), http.StatusBadRequest},
		"an empty list":             {declared(t), secretsTenantBody(`{"credentials": []}`, ""), http.StatusBadRequest},
		"a removed pipelines block": {declared(t), noPipelines, http.StatusBadRequest},
		"the stored block":          {declared(t), secretsTenantBody(declarationsJSON, `, "badge": {"enabled": true}`), http.StatusOK},
		"a new empty block":         {nil, secretsTenantBody(`{}`, ""), http.StatusBadRequest},
		"a removed empty block":     {&v1alpha1.TenantSecretsSpec{}, secretsTenantBody("", ""), http.StatusBadRequest},
		"the stored empty block":    {&v1alpha1.TenantSecretsSpec{}, secretsTenantBody(`{}`, ""), http.StatusOK},
		"no block before and after": {nil, secretsTenantBody("", ""), http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			srv, store, ctx := adminTenantTestServer(t)
			seedSecretsTenant(store, tc.stored)
			w := putTenant(ctx, t, srv, tenantBodyAt(t, tc.body, storedPaymentsVersion(t, store)))
			if tc.want == http.StatusBadRequest {
				refused(t, w)
				if !reflect.DeepEqual(storedSecrets(t, store), tc.stored) {
					t.Error("the refused write changed the Tenant")
				}
			} else if w.Code != tc.want {
				t.Errorf("status %d: %s", w.Code, w.Body)
			}
		})
	}
	t.Run("a pipelines administrator", func(t *testing.T) {
		srv, store, ctx := tenantPipelinesTenantTestServer(t, "tenant-admin", "pipelines-admin")
		seedSecretsTenant(store, nil)
		refused(t, putTenant(ctx, t, srv, tenantBodyAt(t, secretsTenantBody(declarationsJSON, ""), storedPaymentsVersion(t, store))))
	})
	t.Run("a new tenant", func(t *testing.T) {
		srv, store, ctx := adminTenantTestServer(t)
		w := httptest.NewRecorder()
		srv.HandleTenants(w, httptest.NewRequest(http.MethodPost, "/tenants", bytes.NewReader([]byte(secretsTenantBody(declarationsJSON, "")))).WithContext(ctx))
		refused(t, w)
		refused(t, putTenant(ctx, t, srv, secretsTenantBody(declarationsJSON, "")))
		if tenants, err := crdstore.List[v1alpha1.Tenant](ctx, store, "", ""); err != nil || len(tenants) != 0 {
			t.Errorf("%d tenants, %v", len(tenants), err)
		}
	})
}
