package controller

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

func tenantSecretsEngine(conditions ...metav1.Condition) *v1alpha1.SecretsEngine {
	return &v1alpha1.SecretsEngine{
		ObjectMeta: metav1.ObjectMeta{Name: "main"},
		Spec: v1alpha1.SecretsEngineSpec{OpenBao: &v1alpha1.OpenBaoSpec{
			Address:  "https://hidden-address.example.org",
			KVMounts: []v1alpha1.KVMount{{Path: "kv", Version: 2}},
		}},
		Status: v1alpha1.SecretsEngineStatus{Conditions: conditions},
	}
}

func engineCondition(kind string, ok bool, reason string) metav1.Condition {
	status := metav1.ConditionFalse
	if ok {
		status = metav1.ConditionTrue
	}
	return metav1.Condition{Type: kind, Status: status, Reason: reason, Message: "hidden-message"}
}

func secretsDeclaration(id, use, engine, path string) v1alpha1.EngineCredential {
	return v1alpha1.EngineCredential{
		ID: id, Kind: v1alpha1.EngineCredentialSecretText, Use: use,
		From: v1alpha1.EngineRef{Engine: engine, Role: "hidden-role", Path: path, Fields: map[string]string{"secret": "hidden-field"}},
	}
}

func askTenantSecrets(t *testing.T, cc *ConfigCRUD, tenant string) (string, bus.TenantSecretsResponse) {
	t.Helper()
	req, err := json.Marshal(bus.TenantSecretsRequest{Tenant: tenant})
	if err != nil {
		t.Fatal(err)
	}
	raw := cc.HandleTenantSecrets(req)
	var resp bus.TenantSecretsResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode reply: %v", err)
	}
	return string(raw), resp
}

// TestTenantSecretsReferenceValid covers the scenario "A bad reference shows
// before the first build". The reply holds no part of a reference.
func TestTenantSecretsReferenceValid(t *testing.T) {
	cc, st := newTestConfigCRUD(newFakeClient(), "test-ns", nil)
	crdstore.MustSeed(st, tenantSecretsEngine(
		engineCondition(v1alpha1.SecretsEngineCondReady, true, "EngineReady"),
		engineCondition(v1alpha1.SecretsEngineCondIdentityReady, true, "KeysReady")))
	crdstore.MustSeed(st, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: v1alpha1.TenantSpec{Pipelines: &v1alpha1.TenantPipelinesSpec{Secrets: &v1alpha1.TenantSecretsSpec{
			Credentials: []v1alpha1.EngineCredential{
				secretsDeclaration("good", "", "", "kv/hidden-path"),
				secretsDeclaration("task", v1alpha1.EngineCredentialUseAgentTask, "main", "kv/hidden-path"),
				secretsDeclaration("other-mount", "pipeline", "main", "hidden-mount/x"),
				secretsDeclaration("other-engine", "pipeline", "second", "kv/hidden-path"),
			},
		}}},
	})
	crdstore.MustSeed(st, &v1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "no-pipelines"}})

	raw, resp := askTenantSecrets(t, cc, "payments")
	want := []bus.TenantDeclaration{
		{ID: "good", Kind: "secretText", Use: "pipeline", ReferenceValid: true},
		{ID: "task", Kind: "secretText", Use: "agentTask", ReferenceValid: true},
		{ID: "other-mount", Kind: "secretText", Use: "pipeline"},
		{ID: "other-engine", Kind: "secretText", Use: "pipeline"},
	}
	if resp.Engine != bus.TenantEngineReady || resp.Code != "" || !slices.Equal(resp.Declarations, want) {
		t.Errorf("reply = %+v, want ready and %+v", resp, want)
	}
	if strings.Contains(raw, "hidden") {
		t.Errorf("the reply holds a part of a reference or of the engine: %s", raw)
	}

	for _, name := range []string{"unknown", "no-pipelines"} {
		if _, resp := askTenantSecrets(t, cc, name); resp.Code != bus.CodeNotFound {
			t.Errorf("%s: code = %q, want %q", name, resp.Code, bus.CodeNotFound)
		}
	}
	if _, resp := askTenantSecrets(t, cc, ""); resp.Code != bus.CodeInvalid {
		t.Errorf("empty tenant: code = %q, want %q", resp.Code, bus.CodeInvalid)
	}
	cc.Store = failingGetStore{cc.Store}
	if raw, resp := askTenantSecrets(t, cc, "payments"); resp.Code != bus.CodeInternal || strings.Contains(raw, "apiserver") {
		t.Errorf("store fault: reply = %s, want code %q and no error text", raw, bus.CodeInternal)
	}
}

// TestTenantSecretsWithNoEngineObject pins that a member cluster with the feature on
// and no engine object answers off, and keeps its declarations. The core cluster
// answers not_ready for a missing object: TestEngineStateNeedsBothConditions of
// internal/api pins that. The contract makes this difference.
func TestTenantSecretsWithNoEngineObject(t *testing.T) {
	cc, st := newTestConfigCRUD(newFakeClient(), "test-ns", nil)
	crdstore.MustSeed(st, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: v1alpha1.TenantSpec{Pipelines: &v1alpha1.TenantPipelinesSpec{Secrets: &v1alpha1.TenantSecretsSpec{
			Credentials: []v1alpha1.EngineCredential{secretsDeclaration("good", "", "", "kv/hidden-path")},
		}}},
	})
	want := []bus.TenantDeclaration{{ID: "good", Kind: "secretText", Use: "pipeline"}}
	if _, resp := askTenantSecrets(t, cc, "payments"); resp.Engine != bus.TenantEngineOff || resp.Code != "" || !slices.Equal(resp.Declarations, want) {
		t.Errorf("reply = %+v, want off and %+v", resp, want)
	}
}

// TestTenantSecretsWithAProviderThatCannotOpen pins that a spec with a bad CA bundle
// answers not_ready while the conditions still say ready. A locked engine stays locked.
func TestTenantSecretsWithAProviderThatCannotOpen(t *testing.T) {
	tenant := &v1alpha1.Tenant{Spec: v1alpha1.TenantSpec{Pipelines: &v1alpha1.TenantPipelinesSpec{Secrets: &v1alpha1.TenantSecretsSpec{
		Credentials: []v1alpha1.EngineCredential{secretsDeclaration("good", "", "", "kv/hidden-path")},
	}}}}
	identity := engineCondition(v1alpha1.SecretsEngineCondIdentityReady, true, "KeysReady")
	for want, ready := range map[string]metav1.Condition{
		bus.TenantEngineNotReady: engineCondition(v1alpha1.SecretsEngineCondReady, true, "EngineReady"),
		bus.TenantEngineLocked:   engineCondition(v1alpha1.SecretsEngineCondReady, false, v1alpha1.SecretsEngineReasonEngineLocked),
	} {
		engine := tenantSecretsEngine(ready, identity)
		engine.Spec.OpenBao.CABundle = "no certificate"
		got := TenantSecretsView([]*v1alpha1.SecretsEngine{engine}, tenant)
		if got.Engine != want || len(got.Declarations) != 1 || got.Declarations[0].ReferenceValid {
			t.Errorf("view = %+v, want %s and one declaration that is not valid", got, want)
		}
	}
}

// TestTenantEngineState pins the first-match order of the two conditions.
func TestTenantEngineState(t *testing.T) {
	ready, identity := v1alpha1.SecretsEngineCondReady, v1alpha1.SecretsEngineCondIdentityReady
	locked := engineCondition(ready, false, v1alpha1.SecretsEngineReasonEngineLocked)
	for name, c := range map[string]struct {
		engine *v1alpha1.SecretsEngine
		want   string
	}{
		"no object":       {nil, bus.TenantEngineOff},
		"no conditions":   {tenantSecretsEngine(), bus.TenantEngineNotReady},
		"both true":       {tenantSecretsEngine(engineCondition(ready, true, "A"), engineCondition(identity, true, "B")), bus.TenantEngineReady},
		"locked":          {tenantSecretsEngine(locked, engineCondition(identity, true, "B")), bus.TenantEngineLocked},
		"locked, no keys": {tenantSecretsEngine(locked, engineCondition(identity, false, "KeySecretInvalid")), bus.TenantEngineLocked},
		"no identity":     {tenantSecretsEngine(engineCondition(ready, true, "A"), engineCondition(identity, false, "KeySecretInvalid")), bus.TenantEngineNotReady},
		"unreachable":     {tenantSecretsEngine(engineCondition(ready, false, "EngineUnreachable"), engineCondition(identity, true, "B")), bus.TenantEngineNotReady},
	} {
		if got := tenantEngineState(c.engine); got != c.want {
			t.Errorf("%s: state = %q, want %q", name, got, c.want)
		}
	}
}
