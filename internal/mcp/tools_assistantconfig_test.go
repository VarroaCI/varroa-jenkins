package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// fakeMCPAssistantOperator holds one object. A write with a version that does
// not match answers conflict, and conflictsLeft forces that many extra conflicts.
type fakeMCPAssistantOperator struct {
	stored        *v1alpha1.AssistantConfig
	rv            int
	conflictsLeft int
	puts          []*v1alpha1.AssistantConfig
}

func (f *fakeMCPAssistantOperator) GetAssistantConfig(context.Context, string) (*v1alpha1.AssistantConfig, error) {
	if f.stored == nil {
		return nil, nil
	}
	return f.stored.DeepCopy(), nil
}

func (f *fakeMCPAssistantOperator) UpdateAssistantConfig(_ context.Context, _ string, obj *v1alpha1.AssistantConfig) (*v1alpha1.AssistantConfig, error) {
	f.puts = append(f.puts, obj.DeepCopy())
	if f.conflictsLeft > 0 {
		f.conflictsLeft--
		return nil, &api.BroodError{Code: bus.CodeConflict, Msg: "changed"}
	}
	cur := ""
	if f.stored != nil {
		cur = f.stored.ResourceVersion
	}
	if obj.ResourceVersion != cur {
		return nil, &api.BroodError{Code: bus.CodeConflict, Msg: "changed"}
	}
	f.rv++
	c := obj.DeepCopy()
	c.ResourceVersion = string(rune('0' + f.rv))
	f.stored = c
	return c.DeepCopy(), nil
}

func assistantConfigDeps(op *fakeMCPAssistantOperator) *api.Dependencies {
	return &api.Dependencies{
		Client:     &stubClient{},
		Store:      crdstore.NewFake(),
		Authorizer: adminTestAuthorizer(),
		Assistant:  &api.AssistantRuntime{Operator: op, Cluster: "core"},
	}
}

func storedAssistantObject(rv string) *v1alpha1.AssistantConfig {
	return &v1alpha1.AssistantConfig{
		ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.AssistantConfigName, ResourceVersion: rv},
		Spec: v1alpha1.AssistantConfigSpec{
			Providers: []v1alpha1.AssistantProvider{{
				Name: "lab", Kind: v1alpha1.AssistantProviderKindAnthropic, Trust: v1alpha1.AssistantTrustExternal,
				Models: []string{"model-a"},
			}},
			DefaultProvider: "lab",
			Budgets:         v1alpha1.AssistantBudgets{Session: 200000, UserDay: 1000000, TenantDay: 2000000, Steps: 32},
		},
	}
}

func TestGetAssistantConfigToolNeedsAdmin(t *testing.T) {
	deps := assistantConfigDeps(&fakeMCPAssistantOperator{stored: storedAssistantObject("1")})
	tr := callToolAs(t, deps, mcpScopedDevClaims, "get_assistant_config", map[string]interface{}{})
	if !tr.IsError || !strings.Contains(toolText(tr), "assistant:admin") {
		t.Fatalf("non-admin read: isError=%v text=%q, want the assistant:admin refusal", tr.IsError, toolText(tr))
	}
}

func TestUpdateAssistantConfigToolMergesPatch(t *testing.T) {
	op := &fakeMCPAssistantOperator{stored: storedAssistantObject("1"), rv: 1}
	deps := assistantConfigDeps(op)
	tr := callToolAs(t, deps, mcpAdminClaims, "update_assistant_config", map[string]interface{}{
		"object": `{"spec":{"budgets":{"session":300000}}}`,
	})
	if tr.IsError {
		t.Fatalf("update: %s", toolText(tr))
	}
	if len(op.puts) != 1 {
		t.Fatalf("puts: %d, want 1", len(op.puts))
	}
	got := op.puts[0]
	if got.Spec.Budgets.Session != 300000 {
		t.Fatalf("session budget %d, want 300000", got.Spec.Budgets.Session)
	}
	if len(got.Spec.Providers) != 1 || got.Spec.Providers[0].Name != "lab" {
		t.Fatalf("merge dropped the provider list: %+v", got.Spec.Providers)
	}
}

// TestUpdateAssistantConfigToolKeepsReadVersion pins that the write fences on
// the version the tool read, not on a version the patch names.
func TestUpdateAssistantConfigToolKeepsReadVersion(t *testing.T) {
	op := &fakeMCPAssistantOperator{stored: storedAssistantObject("5"), rv: 5}
	deps := assistantConfigDeps(op)
	tr := callToolAs(t, deps, mcpAdminClaims, "update_assistant_config", map[string]interface{}{
		"object": `{"metadata":{"resourceVersion":"99"},"spec":{"approvalExpiry":"12h"}}`,
	})
	if tr.IsError {
		t.Fatalf("update: %s", toolText(tr))
	}
	if len(op.puts) != 1 || op.puts[0].ResourceVersion != "5" {
		t.Fatalf("write carried version %v, want 5 (the patch must not move the fence)", op.puts)
	}
}

func TestUpdateAssistantConfigToolRetriesOnConflict(t *testing.T) {
	op := &fakeMCPAssistantOperator{stored: storedAssistantObject("1"), rv: 1, conflictsLeft: 1}
	deps := assistantConfigDeps(op)
	tr := callToolAs(t, deps, mcpAdminClaims, "update_assistant_config", map[string]interface{}{
		"object": `{"spec":{"approvalExpiry":"12h"}}`,
	})
	if tr.IsError {
		t.Fatalf("update after one conflict: %s", toolText(tr))
	}
	if len(op.puts) != 2 {
		t.Fatalf("puts: %d, want 2 (one conflict, one retry)", len(op.puts))
	}
}

// assertObjectText fails unless the text content is the AssistantConfig JSON
// object, not a base64 string of it.
func assertObjectText(t *testing.T, tr toolResult) {
	t.Helper()
	if tr.IsError {
		t.Fatalf("tool failed: %s", toolText(tr))
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(toolText(tr)), &obj); err != nil {
		t.Fatalf("text content is not a JSON object: %v: %q", err, toolText(tr))
	}
	if obj["kind"] != "AssistantConfig" {
		t.Fatalf("kind = %v, want AssistantConfig", obj["kind"])
	}
}

// TestGetAssistantConfigToolAnswersTheObject pins that the read answers the JSON object.
func TestGetAssistantConfigToolAnswersTheObject(t *testing.T) {
	deps := assistantConfigDeps(&fakeMCPAssistantOperator{stored: storedAssistantObject("3")})
	assertObjectText(t, callToolAs(t, deps, mcpAdminClaims, "get_assistant_config", map[string]interface{}{}))
}

// TestUpdateAssistantConfigToolAnswersTheObject pins that the write reply is the JSON object.
func TestUpdateAssistantConfigToolAnswersTheObject(t *testing.T) {
	op := &fakeMCPAssistantOperator{stored: storedAssistantObject("1"), rv: 1}
	deps := assistantConfigDeps(op)
	assertObjectText(t, callToolAs(t, deps, mcpAdminClaims, "update_assistant_config", map[string]interface{}{
		"object": `{"spec":{"budgets":{"session":300000}}}`,
	}))
}

// TestAssistantConfigToolsWithEngineReference pins that the tools show and keep a
// reference, and that the write tool adds none while the secrets engine is off.
func TestAssistantConfigToolsWithEngineReference(t *testing.T) {
	const add = `{"spec":{"providers":[{"name":"lab","kind":"anthropic","trust":"external","models":["model-a"],` +
		`"engineRef":{"role":"models","path":"secret/models/lab","field":"key"}}]}}`
	op := &fakeMCPAssistantOperator{stored: storedAssistantObject("1"), rv: 1}
	deps := assistantConfigDeps(op)
	update := func(patch string) toolResult {
		t.Helper()
		return callToolAs(t, deps, mcpAdminClaims, "update_assistant_config", map[string]interface{}{"object": patch})
	}
	if tr := update(add); !tr.IsError || !strings.Contains(toolText(tr), "secretsEngine.enabled") || len(op.puts) != 0 {
		t.Fatalf("a new reference with the engine off: isError=%v text=%q", tr.IsError, toolText(tr))
	}
	deps.Assistant.SecretsEngine = true
	assertObjectText(t, update(add))
	assertObjectText(t, update(`{"spec":{"approvalExpiry":"12h"}}`))
	tr := callToolAs(t, deps, mcpAdminClaims, "get_assistant_config", map[string]interface{}{})
	assertObjectText(t, tr)
	if !strings.Contains(toolText(tr), "secret/models/lab") {
		t.Errorf("the answer has no reference: %s", toolText(tr))
	}
}

func (*fakeMCPAssistantOperator) SetAssistantKey(context.Context, string, string, []byte) error {
	return nil
}

func (*fakeMCPAssistantOperator) ClearAssistantKey(context.Context, string, string) error { return nil }
