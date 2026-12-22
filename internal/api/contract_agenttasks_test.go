package api

import "net/http"

// The contract server turns agent tasks on and has no record store, so each
// route answers its unwired shape. TestAgentTaskAnswersMatchTheContract checks
// the 200 bodies.
func init() {
	const tasks = "/api/v1/pipelines/contract-tenant/tasks"
	registerContractCases(
		contractCase{Name: "listAgentTasks-unwired", Method: "GET", Path: tasks,
			Claims: adminClaims, WantStatus: http.StatusServiceUnavailable},
		contractCase{Name: "getAgentTask-unwired", Method: "GET", Path: tasks + "/review?namespace=test-ns",
			Claims: adminClaims, WantStatus: http.StatusServiceUnavailable},
		contractCase{Name: "listAgentTaskRuns-unwired", Method: "GET", Path: tasks + "/review/runs?limit=10",
			Claims: adminClaims, WantStatus: http.StatusServiceUnavailable},
		contractCase{Name: "listAllAgentTasks-unwired", Method: "GET", Path: "/api/v1/agents/tasks",
			Claims: adminClaims, WantStatus: http.StatusServiceUnavailable},
		contractCase{Name: "listAllAgentTasks-401", Method: "GET", Path: "/api/v1/agents/tasks",
			WantStatus: http.StatusUnauthorized},
	)
}
