package api

import (
	"net/http"
	"strings"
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
