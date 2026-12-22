package mcp

import (
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/api"
)

type fakeTaskSource struct{ in taskaccept.Input }

func (f fakeTaskSource) Snapshot() taskaccept.Input { return f.in }
func (f fakeTaskSource) Synced() bool               { return true }

func agentTaskDeps(verb string) *api.Dependencies {
	task := func(ns, name string, age int64) v1alpha1.AgentTask {
		return v1alpha1.AgentTask{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, CreationTimestamp: metav1.Unix(age, 0)},
			Spec: v1alpha1.AgentTaskSpec{
				TenantRef: v1alpha1.AgentTaskTenantRef{Name: "team-a"}, Goal: "a long goal",
				Triggers: []v1alpha1.AgentTaskTrigger{{Type: "cron", Schedule: "0 1 * * *"}},
			},
		}
	}
	return &api.Dependencies{
		AgentTasks:     true,
		Authorizer:     pipelinesTestAuthorizer(verb),
		RecordStore:    newFakePipelineReader(),
		TenantResolver: &fakePipelineTenantResolver{refs: []api.TenantRef{{Tenant: "team-a", TenantName: "team-a", Folder: "team-a"}}},
		Assistant:      &api.AssistantRuntime{Store: store.NewMemory(store.Options{Now: time.Now})},
		Logger:         slog.Default(),
		AgentTaskSource: fakeTaskSource{in: taskaccept.Input{
			MaxPerTenant: 5,
			Tenants: []v1alpha1.Tenant{{
				ObjectMeta: metav1.ObjectMeta{Name: "team-a"},
				Spec:       v1alpha1.TenantSpec{Namespaces: []string{"ns-a", "ns-b"}, Pipelines: &v1alpha1.TenantPipelinesSpec{}},
			}},
			Tasks: []v1alpha1.AgentTask{task("ns-a", "review", 1), task("ns-b", "review", 2), task("ns-a", "triage", 3)},
		}},
	}
}

func TestListAgentTasksTool(t *testing.T) {
	tr := callPipelineTool(t, agentTaskDeps("read"), "list_agent_tasks", map[string]any{"tenant": "team-a"})
	if tr.IsError {
		t.Fatalf("list_agent_tasks: %s", toolText(tr))
	}
	var got struct {
		Items []agentTaskSummary `json:"items"`
		Count int                `json:"count"`
	}
	if err := json.Unmarshal(tr.StructuredContent, &got); err != nil {
		t.Fatal(err)
	}
	if got.Count != 3 || got.Items[0].Name != "review" || !got.Items[0].Accepted || !got.Items[0].Enabled || got.Items[0].Unattended != "NotRequested" ||
		len(got.Items[0].Triggers) != 1 || got.Items[2].Namespace != "ns-b" || got.Items[2].Accepted || got.Items[2].Reason != "NameConflict" {
		t.Errorf("tasks = %+v", got)
	}
	if strings.Contains(string(tr.StructuredContent), "a long goal") {
		t.Error("the summary holds the goal of a task")
	}
}

func TestGetAgentTaskTool(t *testing.T) {
	deps := agentTaskDeps("read")
	for _, tc := range []struct {
		name string
		args map[string]any
		fail bool
		text string
	}{
		{"one task", map[string]any{"tenant": "team-a", "task": "triage"}, false, "a long goal"},
		{"two namespaces", map[string]any{"tenant": "team-a", "task": "review"}, true, "Set namespace"},
		{"a namespace", map[string]any{"tenant": "team-a", "task": "review", "namespace": "ns-b"}, false, "NameConflict"},
		{"absent", map[string]any{"tenant": "team-a", "task": "none"}, true, "agent task not found"},
	} {
		tr := callPipelineTool(t, deps, "get_agent_task", tc.args)
		if text := toolText(tr) + string(tr.StructuredContent); tr.IsError != tc.fail || !strings.Contains(text, tc.text) {
			t.Errorf("%s: error = %v, text = %s; want error %v with %q", tc.name, tr.IsError, text, tc.fail, tc.text)
		}
	}
}

// TestAgentTaskToolsNeedTenantRead refuses a caller whose grant reads no
// pipeline.
func TestAgentTaskToolsNeedTenantRead(t *testing.T) {
	deps := agentTaskDeps("write")
	for name, args := range map[string]map[string]any{
		"list_agent_tasks": {"tenant": "team-a"}, "get_agent_task": {"tenant": "team-a", "task": "triage"},
	} {
		if tr := callPipelineTool(t, deps, name, args); !tr.IsError || toolText(tr) != "tenant not found" {
			t.Errorf("%s = %s, want tenant not found", name, toolText(tr))
		}
	}
}
