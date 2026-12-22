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
}
