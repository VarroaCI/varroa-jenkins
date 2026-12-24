package api

import (
	"bytes"
	"context"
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

func TestValidateTenantPipelines_RejectsBadLimit(t *testing.T) {
	t.Parallel()

	ok := []v1alpha1.TenantConcurrencyLimit{{Name: "deploys", Jobs: []string{"deploy/*"}, Max: 1}}
	base := func(limits []v1alpha1.TenantConcurrencyLimit) *tenantPipelinesEntry {
		return &tenantPipelinesEntry{Profile: "p", AgentNamespace: "jenkins", ConcurrencyLimits: limits}
	}
	if msg := validateTenantPipelines(base(ok), []string{"jenkins"}); msg != "" {
		t.Fatalf("a valid limit was refused: %s", msg)
	}
	cases := map[string][]v1alpha1.TenantConcurrencyLimit{
		"empty jobs":     {{Name: "a", Jobs: nil, Max: 1}},
		"leading slash":  {{Name: "a", Jobs: []string{"/x"}, Max: 1}},
		"max zero":       {{Name: "a", Jobs: []string{"*"}, Max: 0}},
		"duplicate name": {{Name: "a", Jobs: []string{"*"}, Max: 1}, {Name: "a", Jobs: []string{"*"}, Max: 2}},
		"bad name":       {{Name: "Not_Valid", Jobs: []string{"*"}, Max: 1}},
	}
	for label, limits := range cases {
		msg := validateTenantPipelines(base(limits), []string{"jenkins"})
		if !strings.HasPrefix(msg, "pipelines.concurrencyLimits[") {
			t.Errorf("%s: message = %q, want a concurrencyLimits refusal", label, msg)
		}
	}
}

// TestValidateServiceAccounts checks the rules of spec.pipelines.serviceAccounts.
func TestValidateServiceAccounts(t *testing.T) {
	t.Parallel()

	many := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("sa-%02d", i)
		}
		return out
	}
	cases := []struct {
		name  string
		names []string
		want  string
	}{
		{name: "one valid name", names: []string{"deployer"}},
		{name: "the name default", names: []string{"default"}},
		{name: "sixteen names", names: many(16)},
		{name: "seventeen names refused", names: many(17), want: "pipelines.serviceAccounts must have at most 16 entries"},
		{name: "agent prefix refused", names: []string{"varroa-agent-search"}, want: "pipelines.serviceAccounts[0] is invalid"},
		{name: "upper case refused", names: []string{"Deployer"}, want: "pipelines.serviceAccounts[0] is invalid"},
		{name: "empty name refused", names: []string{""}, want: "pipelines.serviceAccounts[0] is invalid"},
		{name: "duplicate refused", names: []string{"deployer", "deployer"}, want: "pipelines.serviceAccounts[1] is a duplicate"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := validateServiceAccounts(tc.names); got != tc.want {
				t.Fatalf("validateServiceAccounts() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestTenantHandlers_ServiceAccountsReservedNameWritesNothing proves that a PUT
// with a reserved name is refused and that the stored Tenant does not change.
func TestTenantHandlers_ServiceAccountsReservedNameWritesNothing(t *testing.T) {
	srv, store, ctx := adminTenantTestServer(t)
	crdstore.MustSeed(store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: v1alpha1.TenantSpec{
			Members:    []string{"alice"},
			Namespaces: []string{"ns1"},
			Pipelines:  &v1alpha1.TenantPipelinesSpec{Profile: "lts", AgentNamespace: "ns1", ServiceAccounts: []string{"deployer"}},
		},
	})
	body := `{"name":"payments","members":["alice"],"namespaces":["ns1"],
		"pipelines":{"profile":"lts","agentNamespace":"ns1","serviceAccounts":["varroa-agent-search"]}}`
	req := httptest.NewRequest(http.MethodPut, "/tenants/payments", bytes.NewReader([]byte(tenantBodyAt(t, body, storedPaymentsVersion(t, store)))))
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	srv.HandleTenantDispatch(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("PUT status = %d, want 400; body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "pipelines.serviceAccounts[0] is invalid") {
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
