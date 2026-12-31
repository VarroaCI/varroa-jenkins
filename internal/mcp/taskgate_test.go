package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/server"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/policy"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

const taskBaseCommit = "1111111111111111111111111111111111111111"

var taskRunID = uuid.MustParse("019a0000-0000-7000-8000-000000000001")

// taskHandler serves the MCP endpoint to the session token of one run.
func taskHandler(deps *api.Dependencies, claims *auth.Claims, snap snapshot.Snapshot) http.Handler {
	deps.TaskRun = func(_ context.Context, id string) (agent.Session, snapshot.Snapshot, error) {
		if id != taskRunID.String() {
			return agent.Session{}, snapshot.Snapshot{}, errors.New("unknown run")
		}
		return agent.Session{ID: taskRunID, Kind: agent.KindAgentTask}, snap, nil
	}
	return asTask(NewServer(deps), claims, taskRunID.String())
}

func asTask(s *server.MCPServer, claims *auth.Claims, sid string) http.Handler {
	next := HTTPHandler(s)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := auth.ContextWithClaims(r.Context(), claims)
		ctx = auth.ContextWithCredential(ctx, auth.Credential{Kind: auth.CredentialAgentTask})
		next.ServeHTTP(w, r.WithContext(auth.ContextWithAgentSession(ctx, sid)))
	})
}

func taskListed(t *testing.T, h http.Handler) []string {
	t.Helper()
	var result struct {
		Tools []struct{ Name string } `json:"tools"`
	}
	resp := mcpRequest(t, h, "tools/list", nil, nil)
	if err := json.Unmarshal(resp.Result, &result); err != nil || result.Tools == nil {
		t.Fatalf("tools/list = %s, %v", resp.Result, err)
	}
	names := make([]string, 0, len(result.Tools))
	for _, tool := range result.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

// taskCall calls a tool. It returns the whole result, and whether it is an error.
func taskCall(t *testing.T, h http.Handler, name string, args map[string]any) (string, bool) {
	t.Helper()
	resp := mcpRequest(t, h, "tools/call", map[string]any{"name": name, "arguments": args}, nil)
	if len(resp.Error) != 0 {
		return string(resp.Error), true
	}
	return string(resp.Result), strings.Contains(string(resp.Result), `"isError":true`)
}

func without(names []string, drop ...string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(n string) bool { return slices.Contains(drop, n) })
}

func fullSnapshot() snapshot.Snapshot {
	return snapshot.Snapshot{
		Tenant: "tenant-a", DataSharing: "logs", BaseCommit: taskBaseCommit,
		Workspace: &v1alpha1.AgentTaskWorkspace{Repository: prRepo},
		Outputs:   v1alpha1.AgentTaskOutputs{Notes: true, Issues: &v1alpha1.AgentTaskIssues{}, Webhook: true, Review: true},
		Grants:    []string{"run_pipeline", "restart_run", "scan_multibranch"},
	}
}

// TestTaskGateList checks the tool list of a task session by its snapshot.
func TestTaskGateList(t *testing.T) {
	// No run reads the transcript of a run.
	reads := without(toolsOfKind(true), "get_agent_task_run")
	logs := []string{"get_run_log", "get_controller_logs", "get_catalog_source_webhook"}
	granted := []string{"run_pipeline", "restart_run", "scan_multibranch"}
	outputs := []string{"post_note", "open_issue", "send_webhook", "post_review"}
	sorted := func(lists ...[]string) []string {
		out := slices.Concat(lists...)
		slices.Sort(out)
		return out
	}
	for _, tc := range []struct {
		name string
		edit func(s *snapshot.Snapshot)
		want []string
	}{
		{"every output and grant", func(*snapshot.Snapshot) {}, sorted(reads, granted, outputs)},
		{"an output that is not declared", func(s *snapshot.Snapshot) { s.Outputs.Issues, s.Grants = nil, []string{"restart_run"} },
			sorted(reads, []string{"restart_run"}, without(outputs, "open_issue"))},
		{"a probe", func(s *snapshot.Snapshot) { s.Probe = true }, reads},
		{"a fork", func(s *snapshot.Snapshot) { s.Fork = true }, sorted(reads, outputs)},
		{"no workspace", func(s *snapshot.Snapshot) { s.Workspace = nil }, sorted(without(reads, "read_repo_file"), granted, outputs)},
		{"metadata", func(s *snapshot.Snapshot) { s.DataSharing = "metadata" }, sorted(without(reads, logs...), granted, outputs)},
		{"no data", func(s *snapshot.Snapshot) { s.DataSharing = "none" }, sorted(granted, outputs)},
		{"grants of tools that need a person", func(s *snapshot.Snapshot) {
			s.Outputs, s.Grants = v1alpha1.AgentTaskOutputs{}, slices.Concat(policy.NeverUnattended, policy.DirectCallerOnly,
				[]string{"run_agent_task", "delete_controller", "call_jenkins_tool", "post_note", "post_review"})
		}, reads},
	} {
		snap := fullSnapshot()
		tc.edit(&snap)
		if got := taskListed(t, taskHandler(adminDeps(), mcpAdminClaims, snap)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: missing %v, extra %v", tc.name, without(tc.want, got...), without(got, tc.want...))
		}
	}
}

// TestTaskGateCall checks that a call follows the same rule as the list, and
// that a granted write tool runs with no approval.
func TestTaskGateCall(t *testing.T) {
	bare := snapshot.Snapshot{Tenant: "tenant-a", DataSharing: "metadata"}
	probe := fullSnapshot()
	probe.Probe = true
	for _, tc := range []struct {
		name, tool string
		snap       snapshot.Snapshot
		refused    bool
	}{
		{"no grant", "restart_run", bare, true},
		{"no output", "post_note", bare, true},
		{"above the data level", "get_run_log", bare, true},
		{"no workspace", "read_repo_file", bare, true},
		{"probe with a grant", "restart_run", probe, true},
		{"probe with an output", "post_note", probe, true},
		{"no review output", "post_review", bare, true},
		{"pull request tool", "open_pull_request", fullSnapshot(), true},
		{"task start", "run_agent_task", fullSnapshot(), true},
		{"task cancel", "cancel_agent_task_run", fullSnapshot(), true},
		{"task transcript", "get_agent_task_run", fullSnapshot(), true},
		{"task write", "update_agent_task", fullSnapshot(), true},
		{"administrator write", "delete_group", fullSnapshot(), true},
		{"Jenkins proxy", "call_jenkins_tool", fullSnapshot(), true},
		{"read", "get_me", bare, false},
		{"grant", "restart_run", fullSnapshot(), false},
	} {
		tool := NewServer(adminDeps()).GetTool(tc.tool)
		if tool == nil {
			t.Fatalf("%s is not registered", tc.tool)
		}
		args := map[string]any{}
		// The schema check of a call comes before the gate.
		for _, name := range tool.Tool.InputSchema.Required {
			switch name {
			case "files":
				args[name] = []any{map[string]any{"path": "x", "content": "x"}}
			case "spec":
				args[name] = agentTaskSpecArg()
			default:
				args[name] = "x"
			}
		}
		text, _ := taskCall(t, taskHandler(adminDeps(), mcpAdminClaims, tc.snap), tc.tool, args)
		if refused := strings.Contains(text, taskToolRefused); refused != tc.refused {
			t.Errorf("%s: refused %v: %s", tc.name, refused, text)
		}
	}
}

// TestTaskGateFork checks that a run for a fork holds no granted write tool. The
// same task on a branch of the repository, and a run of no pull request, keep it.
func TestTaskGateFork(t *testing.T) {
	pull := func(fork bool) snapshot.Snapshot {
		s := fullSnapshot()
		s.Trigger.Type, s.Fork = "forge", fork
		s.Forge = &snapshot.ForgeContext{Forge: "gitea", Repository: prRepo, Event: "issue_comment.created", Number: 7, HeadSHA: taskBaseCommit}
		return s
	}
	for _, tc := range []struct {
		name, tool string
		snap       snapshot.Snapshot
		want       string
	}{
		{"a fork", "restart_run", pull(true), taskForkRefused},
		{"a fork, another grant", "run_pipeline", pull(true), taskForkRefused},
		{"a fork, no grant", "cancel_run", pull(true), taskToolRefused},
		{"a fork, a read", "get_me", pull(true), ""},
		{"a fork, an output", "post_note", pull(true), ""},
		{"a branch of the repository", "restart_run", pull(false), ""},
		{"no pull request", "restart_run", fullSnapshot(), ""},
	} {
		args := map[string]any{}
		for _, name := range NewServer(adminDeps()).GetTool(tc.tool).Tool.InputSchema.Required {
			args[name] = "x"
		}
		text, _ := taskCall(t, taskHandler(adminDeps(), mcpAdminClaims, tc.snap), tc.tool, args)
		if refused := strings.Contains(text, "not allowed: "); refused != (tc.want != "") || !strings.Contains(text, tc.want) {
			t.Errorf("%s: %s, want %q", tc.name, text, tc.want)
		}
	}
}

// TestTaskGateWithNoRun proves that a task session whose run cannot be read
// lists no tool and calls none.
func TestTaskGateWithNoRun(t *testing.T) {
	deps := adminDeps()
	taskHandler(deps, mcpAdminClaims, fullSnapshot())
	other := asTask(NewServer(deps), mcpAdminClaims, uuid.NewString())
	noReader := asTask(NewServer(adminDeps()), mcpAdminClaims, taskRunID.String())
	for name, h := range map[string]http.Handler{"unknown run": other, "no reader": noReader} {
		if got := taskListed(t, h); len(got) != 0 {
			t.Errorf("%s: listed %v", name, got)
		}
		if text, failed := taskCall(t, h, "get_me", nil); !failed || !strings.Contains(text, taskRunUnread) {
			t.Errorf("%s: call = %s", name, text)
		}
	}
}

// TestTaskGateLeavesOtherCallers proves that the gate is only for a task session.
func TestTaskGateLeavesOtherCallers(t *testing.T) {
	h := NewHandler(adminDeps())
	req := func(kind auth.CredentialKind) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := auth.ContextWithClaims(r.Context(), mcpAdminClaims)
			h.ServeHTTP(w, r.WithContext(auth.ContextWithCredential(ctx, auth.Credential{Kind: kind})))
		})
	}
	want := slices.Sorted(slices.Values(slices.Concat(toolsOfKind(true), toolsOfKind(false))))
	for _, kind := range []auth.CredentialKind{auth.CredentialAPIKey, auth.CredentialTenantAgent} {
		if got := taskListed(t, req(kind)); !slices.Equal(got, want) {
			t.Errorf("%s: %d tools, want %d", kind, len(got), len(want))
		}
	}
}

// TestTaskGateFiltersTheLogTail proves that a run below the level logs gets no
// log text in either form of the get_run result.
func TestTaskGateFiltersTheLogTail(t *testing.T) {
	for level, want := range map[string]bool{"logs": true, "metadata": false} {
		text, failed := taskCall(t, taskHandler(failedRunDeps(t), pipelinesTestClaims, snapshot.Snapshot{DataSharing: level}), "get_run", map[string]any{"run": "run-a"})
		if failed || !strings.Contains(text, "digest") {
			t.Fatalf("%s: get_run = %s", level, text)
		}
		if got := strings.Contains(text, "logTail"); got != want {
			t.Errorf("%s: logTail present %v, want %v: %s", level, got, want, text)
		}
	}
}

// linkedDeps gives the failed run of failedRunDeps with two task runs. A caller of
// pipelinesTestClaims reads the first one whole.
func linkedDeps(t *testing.T) *api.Dependencies {
	t.Helper()
	deps := failedRunDeps(t)
	id, started, exit := uuid.MustParse("0198f000-0000-7000-8000-00000000c001"), time.Now(), 1
	deps.RecordStore.(*fakePipelineReader).agentTasks = map[string][]recordstore.RunAgentTask{"run-a": {
		{
			StepID: "step-1", Attempt: 1, StageID: "s1", Task: "review", TaskTenant: "team-a", Admission: "accepted", StartMode: "waited",
			Waited: true, TaskNamespace: "ns-a", TaskTenantUID: "uid-a", SessionID: &id, SessionStartedAt: &started, State: "failed",
			ExitCode: &exit, Result: json.RawMessage(`{"summary":"linked-result"}`), StartedAt: &started, EndedAt: &started,
		},
		{StepID: "step-2", Attempt: 1, Task: "triage", TaskTenant: "team-a", Admission: "pending"},
	}}
	deps.AgentTasks = true
	deps.Assistant = &api.AssistantRuntime{}
	deps.AgentTaskSource = linkedTasks{}
	return deps
}

// linkedTasks holds the Tenant object of the linked task runs.
type linkedTasks struct{ api.AgentTaskSource }

func (linkedTasks) Synced() bool { return true }

func (linkedTasks) Snapshot() taskaccept.Input {
	return taskaccept.Input{Tenants: []v1alpha1.Tenant{{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a", UID: "uid-a"},
		Spec:       v1alpha1.TenantSpec{Pipelines: &v1alpha1.TenantPipelinesSpec{}},
	}}}
}

// linkedForms calls get_run and returns agentTasks of the text form and of the structured
// form.
func linkedForms(t *testing.T, h http.Handler) (text, structured []map[string]any) {
	t.Helper()
	raw, failed := taskCall(t, h, "get_run", map[string]any{"run": "run-a"})
	var res struct {
		Content           []struct{ Text string }
		StructuredContent *struct{ AgentTasks []map[string]any }
	}
	if err := json.Unmarshal([]byte(raw), &res); err != nil || failed || len(res.Content) != 1 || res.StructuredContent == nil {
		t.Fatalf("get_run = %s, %v, want both forms", raw, err)
	}
	var content struct{ AgentTasks []map[string]any }
	if err := json.Unmarshal([]byte(res.Content[0].Text), &content); err != nil {
		t.Fatal(err)
	}
	return content.AgentTasks, res.StructuredContent.AgentTasks
}

func TestTaskGateLinkedTasks(t *testing.T) {
	t.Run("A task session reads a build", func(t *testing.T) {
		// Without a task session, the entry is whole, so the cut below has an effect.
		next := HTTPHandler(NewServer(linkedDeps(t)))
		plain, _ := linkedForms(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.ContextWithClaims(r.Context(), pipelinesTestClaims)))
		}))
		if len(plain) != 2 || plain[0]["result"] == nil || plain[0]["runId"] == nil {
			t.Fatalf("entries of a plain client = %v, want a full entry", plain)
		}
		want := []map[string]any{{"task": "review", "state": "failed"}, {"task": "triage", "state": "pending"}}
		for _, level := range []string{"logs", "metadata"} {
			text, structured := linkedForms(t, taskHandler(linkedDeps(t), pipelinesTestClaims, snapshot.Snapshot{DataSharing: level}))
			if !reflect.DeepEqual(text, want) || !reflect.DeepEqual(structured, want) {
				t.Errorf("%s: text %v, structured %v, want %v in both", level, text, structured, want)
			}
		}
	})

	t.Run("A task session asks for a task run", func(t *testing.T) {
		deps := agentTaskDeps("read")
		args := map[string]any{"tenant": "team-a", "task": "triage", "run": addToolRun(t, deps, agent.StateRunning, time.Now())}
		if tr := callPipelineTool(t, deps, "get_agent_task_run", args); tr.IsError {
			t.Fatalf("get_agent_task_run of a plain client = %s, want the task run", toolText(tr))
		}
		h := taskHandler(deps, pipelinesTestClaims, fullSnapshot())
		if slices.Contains(taskListed(t, h), "get_agent_task_run") {
			t.Error("the tool list of the session holds get_agent_task_run")
		}
		if text, failed := taskCall(t, h, "get_agent_task_run", args); !failed || !strings.Contains(text, taskToolRefused) {
			t.Errorf("get_agent_task_run = %s, want the refusal of the gate", text)
		}
	})
}

// buildReader holds the row of one build.
type buildReader struct {
	*fakePipelineReader
	build recordstore.Run
}

func (r buildReader) GetRunRow(context.Context, string) (recordstore.Run, error) { return r.build, nil }

// startedRunDeps gives one run of the task triage that a build started and cancelled. A
// caller of pipelinesTestClaims can read the build.
func startedRunDeps(t *testing.T) (*api.Dependencies, string) {
	t.Helper()
	deps := agentTaskDeps("read")
	build := uuid.NewString()
	deps.RecordStore = buildReader{newFakePipelineReader(), recordstore.Run{
		RunID: build, Tenant: "team-a", JobPath: "team-a/deploy", Status: "RUNNING", CreatedAt: time.Now(),
	}}
	id := uuid.MustParse(addToolRun(t, deps, agent.StateCancelled, time.Now()))
	for path, value := range map[string]any{
		"caller":        map[string]any{"cluster": "core", "tenant": "team-a", "runID": build, "stepID": "s1", "attempt": 1, "wait": "waited"},
		agent.CtxReport: map[string]any{"cancelled_by": "run:team-a/" + build},
	} {
		if err := deps.Assistant.Store.SetTaskContext(t.Context(), id, []string{path}, value); err != nil {
			t.Fatal(err)
		}
	}
	return deps, build
}

// runForms calls list_agent_task_runs and returns its only run of the text form and of
// the structured form.
func runForms(t *testing.T, h http.Handler) (text, structured map[string]any) {
	t.Helper()
	raw, failed := taskCall(t, h, "list_agent_task_runs", map[string]any{"tenant": "team-a", "task": "triage"})
	type page struct{ Items []map[string]any }
	var res struct {
		Content           []struct{ Text string }
		StructuredContent page
	}
	if err := json.Unmarshal([]byte(raw), &res); err != nil || failed || len(res.Content) != 1 || len(res.StructuredContent.Items) != 1 {
		t.Fatalf("list_agent_task_runs = %s, %v, want one run in both forms", raw, err)
	}
	var content page
	if err := json.Unmarshal([]byte(res.Content[0].Text), &content); err != nil || len(content.Items) != 1 {
		t.Fatalf("text = %s, %v, want one run", res.Content[0].Text, err)
	}
	return content.Items[0], res.StructuredContent.Items[0]
}

// setTenantLevel stores the level of team-a.
func setTenantLevel(t *testing.T, deps *api.Dependencies, level agent.DataSharing) {
	t.Helper()
	patch := store.SettingsPatch{TenantSet: &agent.TenantLevel{Tenant: "team-a", Level: level}}
	if _, err := deps.Assistant.Store.PutSettings(t.Context(), agent.ScopeGlobal, patch, "admin"); err != nil {
		t.Fatal(err)
	}
}

// noSettings is a store that cannot read the settings.
type noSettings struct{ store.Store }

func (noSettings) GetSettings(context.Context, string) (agent.Settings, error) {
	return agent.Settings{}, errors.New("no answer")
}

// TestTaskGateFiltersBothForms reads a task run whose build has a tenant at none.
func TestTaskGateFiltersBothForms(t *testing.T) {
	snap := snapshot.Snapshot{DataSharing: "logs"}
	cut := func(t *testing.T, h http.Handler) {
		t.Helper()
		text, structured := runForms(t, h)
		for form, run := range map[string]map[string]any{"text": text, "structured": structured} {
			if !reflect.DeepEqual(run["startedBy"], map[string]any{"tenant": "team-a"}) || run["cancelledBy"] != "run:team-a" {
				t.Errorf("%s: startedBy = %v, cancelledBy = %v; want the tenant alone", form, run["startedBy"], run["cancelledBy"])
			}
		}
	}
	t.Run("the tenant at none", func(t *testing.T) {
		deps, _ := startedRunDeps(t)
		setTenantLevel(t, deps, agent.DataNone)
		cut(t, taskHandler(deps, pipelinesTestClaims, snap))
	})
	t.Run("the settings cannot be read", func(t *testing.T) {
		deps, _ := startedRunDeps(t)
		deps.Assistant.Store = noSettings{deps.Assistant.Store}
		cut(t, taskHandler(deps, pipelinesTestClaims, snap))
	})
	t.Run("an error keeps its text", func(t *testing.T) {
		deps, _ := startedRunDeps(t)
		text, failed := taskCall(t, taskHandler(deps, pipelinesTestClaims, snap), "list_agent_task_runs", map[string]any{"tenant": "team-a", "task": "absent"})
		if !failed || !strings.Contains(text, "not found") {
			t.Errorf("list_agent_task_runs of an absent task = %s, want the error of the tool", text)
		}
	})
}

// TestPresentLevelsOfTheGate reads the callback of the gate.
func TestPresentLevelsOfTheGate(t *testing.T) {
	deps, _ := startedRunDeps(t)
	want := func(name string, levels map[string]agent.DataSharing) {
		t.Helper()
		level := presentLevels(t.Context(), deps)
		for tenant, want := range levels {
			if got := level(tenant); got != want {
				t.Errorf("%s: %q = %s, want %s", name, tenant, got, want)
			}
		}
	}
	want("no stored level", map[string]agent.DataSharing{"team-a": agent.DataLogs, "gone": agent.DataNone, "": agent.DataNone})
	setTenantLevel(t, deps, agent.DataMetadata)
	want("a stored level", map[string]agent.DataSharing{"team-a": agent.DataMetadata, "gone": agent.DataNone})
	deps.AgentTaskSource = nil
	want("no cache", map[string]agent.DataSharing{"team-a": agent.DataNone})
}

// TestLoweredLevelAppliesAtTheNextCall lowers the tenant of the build between two calls.
func TestLoweredLevelAppliesAtTheNextCall(t *testing.T) {
	deps, build := startedRunDeps(t)
	h := taskHandler(deps, pipelinesTestClaims, snapshot.Snapshot{DataSharing: "logs"})
	for _, want := range []any{build, nil} {
		text, structured := runForms(t, h)
		for form, run := range map[string]map[string]any{"text": text, "structured": structured} {
			if got := run["startedBy"].(map[string]any)["runId"]; got != want {
				t.Errorf("%s: run id of the build = %v, want %v", form, got, want)
			}
		}
		setTenantLevel(t, deps, agent.DataNone)
	}
}

// TestTaskGateRepoRead proves that read_repo_file reads the workspace of the run
// at its base commit, and no other repository.
func TestTaskGateRepoRead(t *testing.T) {
	read := func(snap snapshot.Snapshot, repo string) (*tenantAgentFakes, string, bool) {
		t.Helper()
		f := newTenantAgentFakes()
		f.readReply.ReadDir = &forgeapi.ReadDir{Entries: []forgeapi.DirEntry{{Name: "go.mod"}}}
		deps := tenantAgentDeps(t, f, &recordingSink{})
		mem := store.NewMemory(store.Options{})
		row := agent.Session{ID: taskRunID, Kind: agent.KindAgentTask, State: agent.StateRunning, Principal: "agent:ns-a/obj/tasks/review",
			Tenant: "obj", Cluster: "core", Trigger: agent.TriggerManual, DataSharing: agent.DataMetadata, KeySource: agent.KeySourceChart, Context: map[string]any{}}
		if _, _, err := mem.CreateSession(context.Background(), row, nil); err != nil {
			t.Fatal(err)
		}
		deps.Assistant = &api.AssistantRuntime{Store: mem}
		args := map[string]any{"tenant": "obj", "path": "."}
		if repo != "" {
			args["repo"] = repo
		}
		text, failed := taskCall(t, taskHandler(deps, guardClaims, snap), "read_repo_file", args)
		return f, text, failed
	}
	for _, repo := range []string{"", prRepo} {
		f, text, failed := read(fullSnapshot(), repo)
		if failed || len(f.readReqs) != 1 || f.readReqs[0].Repo != prRepo || f.readReqs[0].Revision != taskBaseCommit {
			t.Errorf("repo %q: %s; reads %+v", repo, text, f.readReqs)
		}
	}
	if f, text, failed := read(fullSnapshot(), "https://git.example.org/other"); !failed || len(f.readReqs) != 0 || !strings.Contains(text, "repo outside the session") {
		t.Errorf("another repository: %s", text)
	}
	early := fullSnapshot()
	early.BaseCommit = ""
	if f, text, failed := read(early, ""); !failed || len(f.readReqs) != 0 || !strings.Contains(text, "base commit") {
		t.Errorf("no base commit: %s", text)
	}
}
