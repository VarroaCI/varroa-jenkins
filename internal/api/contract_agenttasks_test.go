package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/varroaci/varroa-jenkins/api/openapi"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// The contract server turns agent tasks on and has no record store, so each
// route answers its unwired shape. TestAgentTaskAnswersMatchTheContract checks
// the 200 bodies.
func init() {
	const tasks = "/api/v1/pipelines/contract-tenant/tasks"
	spec := map[string]any{
		"image": "registry.example.com/agent@sha256:" + strings.Repeat("a", 64), "command": []string{"run"}, "outputs": map[string]any{},
	}
	grantBody := map[string]any{"tools": []string{"pull_request"}, "specHash": "0f"}
	registerContractCases(
		contractCase{Name: "listAgentTasks-unwired", Method: "GET", Path: tasks,
			Claims: adminClaims, WantStatus: http.StatusServiceUnavailable},
		contractCase{Name: "getAgentTask-unwired", Method: "GET", Path: tasks + "/review?namespace=test-ns",
			Claims: adminClaims, WantStatus: http.StatusServiceUnavailable},
		contractCase{Name: "listAgentTaskRuns-unwired", Method: "GET", Path: tasks + "/review/runs?limit=10",
			Claims: adminClaims, WantStatus: http.StatusServiceUnavailable},
		contractCase{Name: "getAgentTaskRun-unwired", Method: "GET", Path: tasks + "/review/runs/run-1?namespace=test-ns&fromLine=3&lines=10",
			Claims: adminClaims, WantStatus: http.StatusServiceUnavailable},
		contractCase{Name: "runAgentTask-unwired", Method: "POST", Path: tasks + "/review/run",
			Body:   map[string]any{"inputs": map[string]any{"path": "docs"}, "probe": true},
			Claims: adminClaims, WantStatus: http.StatusServiceUnavailable},
		contractCase{Name: "cancelAgentTaskRun-unwired", Method: "POST", Path: tasks + "/review/runs/run-1/cancel?namespace=test-ns",
			Claims: adminClaims, WantStatus: http.StatusServiceUnavailable},
		contractCase{Name: "listAllAgentTasks-unwired", Method: "GET", Path: "/api/v1/agents/tasks",
			Claims: adminClaims, WantStatus: http.StatusServiceUnavailable},
		contractCase{Name: "listAllAgentTasks-401", Method: "GET", Path: "/api/v1/agents/tasks",
			WantStatus: http.StatusUnauthorized},
		contractCase{Name: "createAgentTask-unwired", Method: "POST", Path: tasks, Body: map[string]any{"name": "review", "spec": spec},
			Claims: adminClaims, WantStatus: http.StatusServiceUnavailable},
		contractCase{Name: "updateAgentTask-unwired", Method: "PUT", Path: tasks + "/review?namespace=test-ns", Body: map[string]any{"spec": spec},
			Claims: adminClaims, WantStatus: http.StatusServiceUnavailable},
		contractCase{Name: "deleteAgentTask-unwired", Method: "DELETE", Path: tasks + "/review",
			Claims: adminClaims, WantStatus: http.StatusServiceUnavailable},
		contractCase{Name: "putAgentTaskUnattended-unwired", Method: "PUT", Path: "/api/v1/agents/tasks/test-ns/review/unattended", Body: grantBody,
			Claims: adminClaims, WantStatus: http.StatusServiceUnavailable},
		contractCase{Name: "putAgentTaskUnattended-401", Method: "PUT", Path: "/api/v1/agents/tasks/test-ns/review/unattended", Body: grantBody,
			WantStatus: http.StatusUnauthorized},
	)

	// The contract server has no session token of a run, so each report route
	// refuses the user.
	const run = "/api/v1/task-runs/0198f000-0000-7000-8000-000000000001/"
	for _, r := range []struct {
		name, method, path string
		body               any
	}{
		{"getTaskFile", "GET", "task", nil},
		{"postTaskOutput", "POST", "output", map[string]any{"seq": 1, "stream": "stdout", "text": "x"}},
		{"postTaskHeartbeat", "POST", "heartbeat", nil},
		{"putTaskResult", "PUT", "result", map[string]any{"summary": "x"}},
		{"putTaskUsage", "PUT", "usage", map[string]any{"tokens": 1}},
		{"postTaskExit", "POST", "exit", map[string]any{"code": 0}},
		{"putTaskBundle", "PUT", "bundle", nil},
	} {
		var raw []byte
		contentType := ""
		if r.path == "bundle" {
			raw, contentType = []byte("bundle"), "application/octet-stream"
		}
		registerContractCases(
			contractCase{Name: r.name + "-403", Method: r.method, Path: run + r.path, Body: r.body, RawBody: raw, ContentType: contentType,
				Claims: adminClaims, WantStatus: http.StatusForbidden},
			contractCase{Name: r.name + "-401", Method: r.method, Path: run + r.path, Body: r.body, RawBody: raw, ContentType: contentType,
				WantStatus: http.StatusUnauthorized},
		)
	}
}

// servedSchema returns one component schema of the served document. A schema that only a
// path names has the prefix of its file.
func servedSchema(t *testing.T, name string) *openapi3.Schema {
	t.Helper()
	doc, err := (&openapi3.Loader{IsExternalRefsAllowed: false}).LoadFromData(openapi.SpecJSON)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{name, "components_schemas_" + name} {
		if ref := doc.Components.Schemas[key]; ref != nil {
			return ref.Value
		}
	}
	t.Fatalf("no schema %s", name)
	return nil
}

func matchesSchema(t *testing.T, name string, body any) {
	t.Helper()
	if err := servedSchema(t, name).VisitJSON(body, openapi3.MultiErrors()); err != nil {
		t.Errorf("%v does not match %s: %v", body, name, err)
	}
}

func TestContractRunAgentTasks(t *testing.T) {
	t.Run("Each form of an entry", func(t *testing.T) {
		f := newLinkedFixture(t,
			linkedRow("team-a", func(r *recordstore.RunAgentTask) {
				r.State, r.SkipReason, r.ErrorCode, r.CancelledBy = "cancelled", "budget_day", "exit_nonzero", "run:team-a/"+linkedBuild
			}),
			linkedRow("payments", nil),
			linkedRow("team-a", func(r *recordstore.RunAgentTask) { r.Result, r.CancelledBy = json.RawMessage("null"), "bob" }),
			linkedRow("team-a", func(r *recordstore.RunAgentTask) { r.Admission, r.StageID = "start_lost", "" }))
		body := f.readRun(t, f.reader)
		if list, _ := body["agentTasks"].([]any); len(list) != 4 {
			t.Fatalf("agentTasks = %v, want four entries", body["agentTasks"])
		}
		matchesSchema(t, "RunDetail", body)
		required := []string{"attempt", "stageId", "state", "stepId", "task"}
		if got := slices.Sorted(slices.Values(servedSchema(t, "RunAgentTask").Required)); !slices.Equal(got, required) {
			t.Errorf("required fields = %q, want the short entry %q", got, required)
		}
	})

	t.Run("An HTTP reader gets the result", func(t *testing.T) {
		for _, result := range []string{`{"a":[1,null]}`, `[1,2]`, `"text"`, `7`, `true`, `null`} {
			f := newLinkedFixture(t, linkedRow("team-a", func(r *recordstore.RunAgentTask) { r.Result = json.RawMessage(result) }))
			body := f.readRun(t, f.reader)
			got, err := json.Marshal(body["agentTasks"].([]any)[0].(map[string]any)["result"])
			if err != nil || string(got) != result {
				t.Errorf("result = %s, %v, want %s", got, err, result)
			}
			matchesSchema(t, "RunDetail", body)
		}
	})

	t.Run("An HTTP reader is not limited", func(t *testing.T) {
		f := newLinkedFixture(t, linkedRow("team-a", nil))
		level := agent.TenantLevel{Tenant: "team-a", Level: agent.DataMetadata}
		if _, err := f.mem.PutSettings(t.Context(), agent.ScopeGlobal, store.SettingsPatch{TenantSet: &level}, "ops"); err != nil {
			t.Fatal(err)
		}
		if got := f.only(t, f.reader); got["result"] == nil {
			t.Errorf("entry = %v, want the result", got)
		}
	})

	t.Run("The entry holds no content of the transcript", func(t *testing.T) {
		row := linkedRow("team-a", nil)
		f := newLinkedFixture(t, row)
		addTaskRunEvents(t, f.tenantAgentFixture, func(s *agent.Session) {
			s.ID, s.StartedAt = *row.SessionID, *row.SessionStartedAt
			s.Context["inputs"] = map[string]any{"path": "input-text"}
		}, taskEvent(t, agent.EventOutput, agent.OutputPayload{Stream: "stdout", Text: "output-text"}),
			taskEvent(t, agent.EventError, agent.ErrorPayload{Code: agent.CodeExitNonzero, Message: "error-text"}))
		raw, err := json.Marshal(f.only(t, f.reader))
		if err != nil {
			t.Fatal(err)
		}
		for _, text := range []string{"output-text", "error-text", "input-text", "transcript", "errorMessage"} {
			if strings.Contains(string(raw), text) {
				t.Errorf("entry = %s, want no %s", raw, text)
			}
		}
	})

	t.Run("The build of a task run", func(t *testing.T) {
		f, run, _ := newTaskResponseRun(t, false)
		for _, claims := range []*auth.Claims{f.reader, f.auditor} {
			matchesSchema(t, "AssistantSessionDetail", decodeMap(t, f.do(t, claims, http.MethodGet, "/assistant/sessions/"+run.String(), nil)))
			matchesSchema(t, "AssistantApprovalList", decodeMap(t, f.do(t, claims, http.MethodGet, "/assistant/approvals?session="+run.String(), nil)))
			matchesSchema(t, "AgentTaskRunList", decodeMap(t, f.do(t, claims, http.MethodGet, strings.TrimSuffix(reviewRuns, "/"), nil)))
			matchesSchema(t, "AgentTaskRunDetail", decodeMap(t, f.do(t, claims, http.MethodGet, reviewRuns+run.String(), nil)))
		}
	})
}
