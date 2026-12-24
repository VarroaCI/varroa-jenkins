package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/loop"
	"github.com/varroaci/varroa-jenkins/internal/agent/policy"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskbundle"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/auth"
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
				ObjectMeta: metav1.ObjectMeta{Name: "team-a", UID: "tenant-uid"},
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
		"list_agent_task_runs": {"tenant": "team-a", "task": "triage"},
		"get_agent_task_run":   {"tenant": "team-a", "task": "triage", "run": addToolRun(t, deps, agent.StateRunning, time.Now())},
	} {
		if tr := callPipelineTool(t, deps, name, args); !tr.IsError || toolText(tr) != "tenant not found" {
			t.Errorf("%s = %s, want tenant not found", name, toolText(tr))
		}
	}
}

// fakeTaskRelay records each write and accepts it.
type fakeTaskRelay struct {
	applies []taskapi.ApplyRequest
	deletes []taskapi.DeleteRequest
}

func (f *fakeTaskRelay) Apply(_ context.Context, _ string, req taskapi.ApplyRequest) (taskapi.Reply, error) {
	f.applies = append(f.applies, req)
	return taskapi.Reply{OK: true}, nil
}

func (f *fakeTaskRelay) Delete(_ context.Context, _ string, req taskapi.DeleteRequest) (taskapi.Reply, error) {
	f.deletes = append(f.deletes, req)
	return taskapi.Reply{OK: true}, nil
}

func (f *fakeTaskRelay) writes() int { return len(f.applies) + len(f.deletes) }

func agentTaskTestOptions() validate.Options {
	return validate.Options{MaxTimeout: time.Hour, MaxCPU: resource.MustParse("2"), MaxMemory: resource.MustParse("4Gi")}
}

func agentTaskSpecArg() map[string]any {
	return map[string]any{
		"image": "registry.example.com/agent@sha256:" + strings.Repeat("a", 64), "command": []any{"run"},
		"goal": "review", "outputs": map[string]any{},
	}
}

// agentTaskWriteArgs returns valid arguments of each write tool for team-a.
func agentTaskWriteArgs() map[string]map[string]any {
	return map[string]map[string]any{
		"create_agent_task": {"tenant": "team-a", "name": "fresh", "namespace": "ns-b", "spec": agentTaskSpecArg()},
		"update_agent_task": {"tenant": "team-a", "task": "review", "namespace": "ns-b", "spec": agentTaskSpecArg()},
		"delete_agent_task": {"tenant": "team-a", "task": "triage"},
		"cancel_agent_task_run": {
			"tenant": "team-a", "task": "triage", "run": "019a0000-0000-7000-8000-000000000001",
		},
	}
}

func agentTaskWriteDeps() (*api.Dependencies, *fakeTaskRelay, *recordingSink) {
	deps, relay, sink := agentTaskDeps("write"), &fakeTaskRelay{}, &recordingSink{}
	deps.AgentTaskRelay, deps.ActivityPublisher, deps.CoreCluster = relay, sink, "core"
	deps.AgentTaskOptions = agentTaskTestOptions()
	return deps, relay, sink
}

// callToolWith runs one tool call with a context that edit changes.
func callToolWith(t *testing.T, deps *api.Dependencies, name string, args map[string]any, edit func(context.Context) context.Context) toolResult {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args},
	})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := json.Marshal(NewServer(deps).HandleMessage(edit(auth.ContextWithClaims(context.Background(), pipelinesTestClaims)), raw))
	if err != nil {
		t.Fatal(err)
	}
	var env struct{ Result json.RawMessage }
	if err := json.Unmarshal(reply, &env); err != nil {
		t.Fatal(err)
	}
	return parseToolResult(t, env.Result)
}

// TestAgentTaskWriteTools proves that an API key of a user with tenant write
// defines a task, and that each write emits the event of its route.
func TestAgentTaskWriteTools(t *testing.T) {
	apiKey := func(ctx context.Context) context.Context {
		return auth.ContextWithCredential(ctx, auth.Credential{Kind: auth.CredentialAPIKey})
	}
	for name, reason := range map[string]string{"create_agent_task": "created", "update_agent_task": "updated", "delete_agent_task": "deleted"} {
		deps, relay, sink := agentTaskWriteDeps()
		tr := callToolWith(t, deps, name, agentTaskWriteArgs()[name], apiKey)
		if tr.IsError || relay.writes() != 1 {
			t.Fatalf("%s: %s, writes = %d", name, toolText(tr), relay.writes())
		}
		if len(sink.events) != 1 {
			t.Fatalf("%s: events = %+v", name, sink.events)
		}
		e := sink.events[0]
		if e.Type != "agent_task.run_requested" || e.Reason != reason || e.Tenant != "team-a" || e.ItemPath != "team-a" || e.Cluster != "core" || e.Source != "mcp" {
			t.Errorf("%s: event = %+v", name, e)
		}
		switch name {
		case "delete_agent_task":
			if d := relay.deletes[0]; d.Namespace != "ns-a" || d.Name != "triage" {
				t.Errorf("delete = %+v", d)
			}
		default:
			a := relay.applies[0]
			if a.Tenant != "team-a" || a.Namespace != "ns-b" || a.Spec.TenantRef.Name != "team-a" || a.Spec.Goal != "review" || a.Create != (reason == "created") {
				t.Errorf("%s = %+v", name, a)
			}
		}
	}
}

func TestAgentTaskWriteToolRefusals(t *testing.T) {
	deps, relay, sink := agentTaskWriteDeps()
	badSpec := agentTaskSpecArg()
	badSpec["limits"] = map[string]any{"cpu": "64"}
	for _, tc := range []struct {
		name string
		args map[string]any
		text string
	}{
		{"create_agent_task", map[string]any{"tenant": "team-a", "name": "fresh", "namespace": "ns-a"}, "spec"},
		{"create_agent_task", map[string]any{"tenant": "team-a", "name": "review", "namespace": "ns-a", "spec": agentTaskSpecArg()}, "already has"},
		{"create_agent_task", map[string]any{"tenant": "team-a", "name": "fresh", "namespace": "ns-a", "spec": badSpec}, "limits.cpu"},
		{"update_agent_task", map[string]any{"tenant": "team-a", "task": "review", "spec": agentTaskSpecArg()}, "Set namespace"},
		{"delete_agent_task", map[string]any{"tenant": "team-a", "task": "none"}, "agent task not found"},
	} {
		if tr := callPipelineTool(t, deps, tc.name, tc.args); !tr.IsError || !strings.Contains(toolText(tr), tc.text) {
			t.Errorf("%s %v = %s, want %q", tc.name, tc.args, toolText(tr), tc.text)
		}
	}
	if relay.writes() != 0 || len(sink.events) != 0 {
		t.Errorf("a refused call wrote: %+v %+v", relay, sink.events)
	}
}

// TestNoSessionDefinesAnAgentTask covers the token of an agent session, the
// context of the assistant loop, and the tool host, which the approve path uses.
func TestNoSessionDefinesAnAgentTask(t *testing.T) {
	deps, relay, _ := agentTaskWriteDeps()
	sid := uuid.Must(uuid.NewV7())
	host := NewInProcessHost(NewServer(deps), pipelinesTestClaims)
	tools, err := host.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, tool := range tools {
		listed[tool.Name] = true
	}
	if !listed["get_agent_task"] {
		t.Error("the host does not list get_agent_task")
	}
	if len(policy.DirectCallerOnly) != 4 {
		t.Errorf("DirectCallerOnly = %q", policy.DirectCallerOnly)
	}
	for _, name := range policy.DirectCallerOnly {
		args := agentTaskWriteArgs()[name]
		for kind, edit := range map[string]func(context.Context) context.Context{
			"agent token": func(ctx context.Context) context.Context { return auth.ContextWithAgentSession(ctx, sid.String()) },
			"loop": func(ctx context.Context) context.Context {
				return agent.WithSessionContext(ctx, agent.SessionContext{SessionID: sid})
			},
		} {
			if tr := callToolWith(t, deps, name, args, edit); !tr.IsError || !strings.Contains(toolText(tr), "only a person or an API key") {
				t.Errorf("%s from the %s = %s", name, kind, toolText(tr))
			}
		}
		if listed[name] {
			t.Errorf("the host lists %s", name)
		}
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		if res, err := host.Call(context.Background(), name, raw); err != nil || !res.IsError || res.Content != policy.DirectCallerRefusal {
			t.Errorf("host call of %s = %+v, %v", name, res, err)
		}
	}
	if relay.writes() != 0 {
		t.Errorf("a session wrote: %+v", relay)
	}
}

// addToolRun stores one run of the task triage and returns its id.
func addToolRun(t *testing.T, deps *api.Dependencies, state agent.SessionState, at time.Time) string {
	t.Helper()
	s, _, err := deps.Assistant.Store.CreateSession(context.Background(), agent.Session{
		Kind: agent.KindAgentTask, Principal: "agent:ns-a/team-a/tasks/triage", Tenant: "team-a", Cluster: "core", Trigger: "manual",
		KeySource: agent.KeySourceTenant, DataSharing: agent.DataMetadata, State: state, StartedAt: at,
		Context: map[string]any{"tenantUID": "tenant-uid", "task": map[string]any{"namespace": "ns-a", "name": "triage"},
			"trigger": map[string]any{"type": "manual", "key": "manual:request-1"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s.ID.String()
}

func TestListAgentTaskRunsTool(t *testing.T) {
	deps := agentTaskDeps("read")
	// The limit of zero accepted tasks leaves triage in the list as not accepted.
	source := deps.AgentTaskSource.(fakeTaskSource)
	source.in.MaxPerTenant = 0
	deps.AgentTaskSource = source
	at := time.Unix(1700000000, 0)
	old := addToolRun(t, deps, agent.StateRunning, at)
	newest := addToolRun(t, deps, agent.StateRunning, at.Add(time.Minute))
	// The task image writes the usage report, so the tool leaves it out.
	if err := deps.Assistant.Store.SetTaskContext(context.Background(), uuid.MustParse(old), []string{agent.CtxReport, agent.ReportUsage}, "image text"); err != nil {
		t.Fatal(err)
	}
	page := func(args map[string]any) (ids []string, cursor string) {
		t.Helper()
		tr := callPipelineTool(t, deps, "list_agent_task_runs", args)
		if tr.IsError {
			t.Fatalf("list_agent_task_runs: %s", toolText(tr))
		}
		if strings.Contains(toolText(tr)+string(tr.StructuredContent), "image text") {
			t.Error("the answer holds the usage report of the image")
		}
		var got struct {
			Items      []api.AgentTaskRunView
			Count      int
			NextCursor string
		}
		if err := json.Unmarshal(tr.StructuredContent, &got); err != nil {
			t.Fatal(err)
		}
		for _, r := range got.Items {
			ids = append(ids, r.ID)
			if r.RequestID == nil || *r.RequestID != "request-1" {
				t.Errorf("requestId = %v, want request-1", r.RequestID)
			}
		}
		if got.Count != len(ids) {
			t.Errorf("count = %d, want %d", got.Count, len(ids))
		}
		return ids, got.NextCursor
	}
	ids, cursor := page(map[string]any{"tenant": "team-a", "task": "triage", "limit": 1})
	if !slices.Equal(ids, []string{newest}) || cursor == "" {
		t.Fatalf("first page = %q, cursor %q; want the newest run and a cursor", ids, cursor)
	}
	if ids, cursor = page(map[string]any{"tenant": "team-a", "task": "triage", "limit": 1, "cursor": cursor}); !slices.Equal(ids, []string{old}) || cursor != "" {
		t.Errorf("second page = %q, cursor %q; want the old run", ids, cursor)
	}
	for text, args := range map[string]map[string]any{
		"missing property": {"tenant": "team-a"}, "between 1 and 200": {"tenant": "team-a", "task": "triage", "limit": 201},
		"invalid cursor": {"tenant": "team-a", "task": "triage", "cursor": "bad"},
	} {
		if tr := callPipelineTool(t, deps, "list_agent_task_runs", args); !tr.IsError || !strings.Contains(toolText(tr), text) {
			t.Errorf("%v = %s, want %q", args, toolText(tr), text)
		}
	}
}

func TestGetAgentTaskRunTool(t *testing.T) {
	deps := agentTaskDeps("read")
	id := addToolRun(t, deps, agent.StateRunning, time.Now())
	var output strings.Builder
	for i := range 600 {
		fmt.Fprintf(&output, "\x1b[32mline %d <<<<<<<<<<\n", i+1)
	}
	for _, e := range []struct {
		kind    agent.EventType
		payload any
	}{
		{agent.EventOutput, agent.OutputPayload{Stream: "stdout", Text: output.String()}},
		{agent.EventResult, agent.ResultPayload{Result: strings.Repeat("r", 20<<10)}},
	} {
		ev, err := agent.NewEvent(e.kind, e.payload)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := deps.Assistant.Store.AppendEvent(context.Background(), uuid.MustParse(id), store.Guard{}, ev); err != nil {
			t.Fatal(err)
		}
	}
	read := func(args map[string]any) (got api.AgentTaskRunDetail) {
		t.Helper()
		call := map[string]any{"tenant": "team-a", "task": "triage", "run": id}
		maps.Copy(call, args)
		tr := callPipelineTool(t, deps, "get_agent_task_run", call)
		if tr.IsError {
			t.Fatalf("get_agent_task_run: %s", toolText(tr))
		}
		// The loop of an agent session keeps only the start of a longer result.
		if n := len(toolText(tr)); n > loop.MaxResultBytes {
			t.Errorf("the answer to %v has %d bytes", args, n)
		}
		if err := json.Unmarshal(tr.StructuredContent, &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := read(nil)
	if w := got.Transcript; got.State != "running" || w.StartLine != 501 || w.EndLine != 600 || w.TotalLines != 600 || w.Truncated ||
		!strings.HasPrefix(w.Text, "line 501 <") || !slices.Equal(got.Omitted, []string{"result"}) {
		t.Errorf("run = %+v", got)
	}
	if w := read(map[string]any{"fromLine": 10, "lines": 2}).Transcript; w.StartLine != 10 || w.EndLine != 11 {
		t.Errorf("window = %+v, want the lines 10 and 11", w)
	}
	if w := read(map[string]any{"lines": 1e9}).Transcript; w.EndLine != 600 || w.StartLine <= 101 || !w.Truncated {
		t.Errorf("window = %+v, want an end that the size limit cuts", w)
	}
	for text, args := range map[string]map[string]any{
		"missing property": {"tenant": "team-a", "task": "triage"},
		"run not found":    {"tenant": "team-a", "task": "triage", "run": uuid.NewString()},
		"Set namespace":    {"tenant": "team-a", "task": "review", "run": id},
	} {
		if tr := callPipelineTool(t, deps, "get_agent_task_run", args); !tr.IsError || !strings.Contains(toolText(tr), text) {
			t.Errorf("%v = %s, want %q", args, toolText(tr), text)
		}
	}
}

func TestRunAgentTaskTool(t *testing.T) {
	deps, _, sink := agentTaskWriteDeps()
	var sent []startreq.StartRequest
	deps.AgentTaskStart = func(_ context.Context, r startreq.StartRequest) error {
		sent = append(sent, r)
		return nil
	}
	tr := callPipelineTool(t, deps, "run_agent_task", map[string]any{
		"tenant": "team-a", "task": "triage", "inputs": map[string]any{"path": "docs"}, "probe": true,
	})
	if tr.IsError || len(sent) != 1 || !strings.Contains(string(tr.StructuredContent)+toolText(tr), "requestId") {
		t.Fatalf("run_agent_task = %s, requests = %+v", toolText(tr), sent)
	}
	if r := sent[0]; r.Name != "triage" || r.TenantUID != "tenant-uid" || r.TriggerType != "manual" || !r.Probe || r.Inputs["path"] != "docs" {
		t.Errorf("request = %+v", r)
	}
	if len(sink.events) != 1 || sink.events[0].Type != "agent_task.run_requested" || sink.events[0].Reason != "requested" {
		t.Errorf("events = %+v", sink.events)
	}
	for text, args := range map[string]map[string]any{
		"want object": {"tenant": "team-a", "task": "triage", "inputs": "x"},
		"not found":   {"tenant": "team-a", "task": "none"},
	} {
		if tr := callPipelineTool(t, deps, "run_agent_task", args); !tr.IsError || !strings.Contains(toolText(tr), text) {
			t.Errorf("%v = %s, want %q", args, toolText(tr), text)
		}
	}
	reader := agentTaskDeps("read")
	if tr := callPipelineTool(t, reader, "run_agent_task", map[string]any{"tenant": "team-a", "task": "triage"}); !tr.IsError || toolText(tr) != "forbidden" {
		t.Errorf("a reader started a run: %s", toolText(tr))
	}
	if len(sent) != 1 {
		t.Errorf("a refused call sent a request: %+v", sent)
	}
	markup := strings.Repeat("<&>", 1300)
	tr = callPipelineTool(t, deps, "run_agent_task", map[string]any{
		"tenant": "team-a", "task": "triage", "inputs": map[string]any{"html": markup},
	})
	if tr.IsError || len(sent) != 2 || sent[1].Inputs["html"] != markup {
		t.Errorf("inputs below 4 KiB with HTML characters = %s", toolText(tr))
	}

	// A follow-up names the pull request of the task. Each value that is not a number of 1 or
	// more is a tool error, and sends no request.
	fu, _, _ := agentTaskWriteDeps()
	var followSent []startreq.StartRequest
	fu.AgentTaskStart = func(_ context.Context, r startreq.StartRequest) error {
		followSent = append(followSent, r)
		return nil
	}
	recordTriageRun(t, fu)
	before := len(followSent)
	tr = callPipelineTool(t, fu, "run_agent_task", map[string]any{"tenant": "team-a", "task": "triage", "pullRequest": 58})
	if tr.IsError || len(followSent) != before+1 {
		t.Fatalf("a follow-up = %s, requests = %d", toolText(tr), len(followSent))
	}
	if r := followSent[len(followSent)-1]; r.PullRequest != 58 || r.Cause != agent.CauseRequest {
		t.Errorf("request = pullRequest %d, cause %q; want 58 and request", r.PullRequest, r.Cause)
	}
	// An update merges the target branch. It needs the number, and the tool sends no request without it.
	before = len(followSent)
	tr = callPipelineTool(t, fu, "run_agent_task", map[string]any{"tenant": "team-a", "task": "triage", "pullRequest": 58, "update": true})
	if tr.IsError || len(followSent) != before+1 {
		t.Fatalf("an update = %s, requests = %d", toolText(tr), len(followSent)-before)
	}
	if r := followSent[len(followSent)-1]; r.PullRequest != 58 || r.Cause != agent.CauseUpdate {
		t.Errorf("request = pullRequest %d, cause %q; want 58 and update", r.PullRequest, r.Cause)
	}
	before = len(followSent)
	if tr := callPipelineTool(t, fu, "run_agent_task", map[string]any{"tenant": "team-a", "task": "triage", "update": true}); !tr.IsError || len(followSent) != before {
		t.Errorf("an update with no pullRequest = %s with %d requests; want a tool error and no request", toolText(tr), len(followSent)-before)
	}
	for _, bad := range []any{"x", 1.5, 0} {
		before := len(followSent)
		if tr := callPipelineTool(t, fu, "run_agent_task", map[string]any{"tenant": "team-a", "task": "triage", "pullRequest": bad}); !tr.IsError || len(followSent) != before {
			t.Errorf("pullRequest %v = %s with %d requests; want a tool error and no request", bad, toolText(tr), len(followSent)-before)
		}
	}
	if tr := callPipelineTool(t, fu, "run_agent_task", map[string]any{"tenant": "team-a", "task": "triage", "pullRequest": 59}); !tr.IsError || !strings.Contains(toolText(tr), "Varroa holds no record of pull request #59") {
		t.Errorf("a number with no record = %s", toolText(tr))
	}
}

// recordTriageRun gives the task triage a workspace, a pull request output, and a completed run
// with the record of pull request 58.
func recordTriageRun(t *testing.T, deps *api.Dependencies) {
	t.Helper()
	ts := deps.AgentTaskSource.(fakeTaskSource)
	ts.in.Tasks[2].Spec.Outputs.PullRequest = &v1alpha1.AgentTaskPullRequest{}
	ts.in.Tasks[2].Spec.Workspace = &v1alpha1.AgentTaskWorkspace{Repository: "https://git.example.org/acme/app"}
	ctx := context.Background()
	id, _, err := deps.Assistant.Store.CreateSession(ctx, agent.Session{
		Kind: agent.KindAgentTask, Principal: "agent:ns-a/team-a/tasks/triage", Tenant: "team-a", Cluster: "core",
		Trigger: "manual", KeySource: agent.KeySourceTenant, DataSharing: agent.DataMetadata, State: agent.StateCompleted,
		StartedAt: time.Now(), Context: map[string]any{"task": map[string]any{"uid": ""}, "tenantUID": "tenant-uid"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := deps.Assistant.Store.SetPullRequest(ctx, id.ID, agent.PullRequest{
		Repository: "https://git.example.org/acme/app", Number: 58, URL: "https://git.example.org/acme/app/pulls/58",
		Branch: taskbundle.Branch("triage", id.ID.String()), Base: "main", OpenedBy: id.ID.String(), Head: "head-1",
	}); err != nil {
		t.Fatal(err)
	}
}

// TestNoToolUpdatesAPullRequest proves that no tool carries the approval of a follow-up. The
// approval comes from the run that a person asks, and no tool names it.
func TestNoToolUpdatesAPullRequest(t *testing.T) {
	if _, ok := liveByName(t)["update_pull_request"]; ok {
		t.Error("a tool is named update_pull_request")
	}
}

func TestCancelAgentTaskRunTool(t *testing.T) {
	deps, _, sink := agentTaskWriteDeps()
	running := addToolRun(t, deps, agent.StateRunning, time.Now())
	waiting := addToolRun(t, deps, agent.StateWaitingApproval, time.Now())
	args := func(run string) map[string]any {
		return map[string]any{"tenant": "team-a", "task": "triage", "run": run}
	}
	reader := *deps
	reader.Authorizer = pipelinesTestAuthorizer("read")
	if tr := callPipelineTool(t, &reader, "cancel_agent_task_run", args(running)); !tr.IsError || toolText(tr) != "forbidden" {
		t.Errorf("a reader cancelled a run: %s", toolText(tr))
	}
	if tr := callPipelineTool(t, deps, "cancel_agent_task_run", args(waiting)); !tr.IsError || !strings.Contains(toolText(tr), "another decision") {
		t.Errorf("a waiting run = %s", toolText(tr))
	}
	if tr := callPipelineTool(t, deps, "cancel_agent_task_run", args(running)); tr.IsError {
		t.Fatalf("cancel_agent_task_run: %s", toolText(tr))
	}
	s, err := deps.Assistant.Store.GetSession(context.Background(), uuid.MustParse(running))
	if err != nil || s.State != agent.StateCancelled {
		t.Errorf("state = %s, %v; want cancelled", s.State, err)
	}
	if tr := callPipelineTool(t, deps, "cancel_agent_task_run", args(running)); !tr.IsError || !strings.Contains(toolText(tr), "not running") {
		t.Errorf("a second cancel = %s", toolText(tr))
	}
	if len(sink.events) != 1 || sink.events[0].Reason != "cancelled" {
		t.Errorf("events = %+v, want one cancel", sink.events)
	}
}

// TestDirectOnlyToolCreatesNoApproval runs an assistant loop whose model calls a
// direct-only tool.
func TestDirectOnlyToolCreatesNoApproval(t *testing.T) {
	deps, relay := guardEmitDeps(t, &recordingSink{}), &fakeTaskRelay{}
	deps.AgentTaskRelay = relay
	args, err := json.Marshal(guardArgsFor("create_agent_task"))
	if err != nil {
		t.Fatal(err)
	}
	rt := loopRuntime(t, deps, loopCall("create_agent_task", string(args)), loopText("I cannot do that"))
	deps.Assistant = rt
	router := api.NewRouter(deps)
	rec := loopDo(t, router, guardClaims, http.MethodPost, "/assistant/sessions", map[string]any{"message": "define a task"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("start = %d %s", rec.Code, rec.Body)
	}
	var started struct{ ID string }
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	rt.Wait()
	sess := readSession(t, deps, started.ID)
	if sess.Session.State != "completed" || len(sess.Approvals) != 0 || relay.writes() != 0 {
		t.Errorf("session = %+v, writes = %d; want no approval and no write", sess, relay.writes())
	}
	events, err := rt.Store.Events(context.Background(), uuid.MustParse(started.ID), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(events, func(e agent.Event) bool { return strings.Contains(string(e.Payload), "unknown tool") }) {
		t.Errorf("events = %+v, want the result unknown tool", events)
	}
}
