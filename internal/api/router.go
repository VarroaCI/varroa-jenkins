package api

import (
	"net/http"
	"strings"

	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

// NewRouter returns an http.Handler that routes /api/v1/... requests.
func NewRouter(deps *Dependencies) http.Handler {
	srv := NewServer(deps)
	mux := http.NewServeMux()

	mux.HandleFunc("/me", srv.HandleMe)
	mux.HandleFunc("/me/preferences", srv.HandleUpdatePreferences)
	mux.HandleFunc("/me/password", srv.HandleChangePassword)
	mux.HandleFunc("/logout", srv.HandleLogout)
	// API key self-service.
	mux.HandleFunc("/me/apikeys", srv.handleMeApiKeys)
	mux.HandleFunc("/me/apikeys/", srv.handleMeApiKeyDispatch)

	// MCP OAuth consent requests, grants, and clients. Each route answers 404
	// while OAuth is off.
	mux.HandleFunc(oauthRequestsPath, srv.handleOAuthRequestDispatch)
	mux.HandleFunc(myOAuthGrantsPath, srv.handleMyOAuthGrants)
	mux.HandleFunc(myOAuthGrantsPath+"/", srv.handleMyOAuthGrants)
	mux.HandleFunc(oauthClientsPath, srv.handleOAuthClients)
	mux.HandleFunc(oauthClientsPath+"/", srv.handleOAuthClients)
	// Auth config (unauthenticated) + local login.
	mux.HandleFunc("/auth-config", srv.HandleAuthConfig)
	mux.HandleFunc("/login", srv.HandleLogin)
	// The Jenkins realm sign-in entry. POST stays the local sign-in.
	mux.HandleFunc("GET /login", srv.HandleBrowserLogin)
	// The Jenkins realm checks a local account session here.
	mux.HandleFunc("GET /auth/session", srv.HandleSessionCheck)
	// Users list/create (admin) + sub-resource dispatch (password, apikeys, delete).
	mux.HandleFunc("/users", srv.HandleUsers)
	mux.HandleFunc("/users/", srv.handleUsersDispatch)
	// Identity settings (admin, read-only).
	mux.HandleFunc("/identity-settings", srv.HandleIdentitySettings)
	// Built-in roles reference (admin, read-only, live-CRD-sourced).
	mux.HandleFunc("/builtin-roles", srv.HandleBuiltinRoles)
	// Groups list/create (admin) + detail dispatch (delete).
	mux.HandleFunc("/groups", srv.HandleGroups)
	mux.HandleFunc("/groups/", srv.HandleGroupDispatch)
	// Tenants list/create (admin) + detail dispatch (get/update/delete).
	mux.HandleFunc("/tenants", srv.HandleTenants)
	mux.HandleFunc("/tenants/", srv.HandleTenantDispatch)
	// Runners: external agent registration (list/create) + detail dispatch
	// (get/patch/delete). Runner is cluster-scoped, so no namespace segment.
	mux.HandleFunc("/runners", srv.HandleRunners)
	mux.HandleFunc("/runners/", srv.HandleRunnerDispatch)
	mux.HandleFunc("/cellpools", srv.HandleCellPools)
	mux.HandleFunc("/cellpools/", srv.HandleCellPoolDispatch)
	// Fleet locks: the cluster-wide lock list, beside the cell-pool
	// family because both are flat fleet views.
	mux.HandleFunc("GET /locks", srv.handleListAllFleetLocks)
	mux.HandleFunc("POST /locks/release", srv.handleReleaseFleetLock)
	// Assistant: sessions, approvals, settings, and the caller's own view.
	// Every route answers 503 when deps.Assistant is nil.
	mux.HandleFunc("POST /assistant/sessions", srv.handleCreateAssistantSession)
	mux.HandleFunc("GET /assistant/sessions", srv.handleListAssistantSessions)
	mux.HandleFunc("GET /assistant/sessions/{id}", srv.handleGetAssistantSession)
	mux.HandleFunc("POST /assistant/sessions/{id}/messages", srv.handlePostAssistantMessage)
	mux.HandleFunc("GET /assistant/sessions/{id}/events", srv.handleStreamAssistantEvents)
	mux.HandleFunc("POST /assistant/sessions/{id}/cancel", srv.handleCancelAssistantSession)
	mux.HandleFunc("GET /assistant/approvals", srv.handleListAssistantApprovals)
	mux.HandleFunc("POST /assistant/approvals/{id}/approve", srv.handleApproveAssistantApproval)
	mux.HandleFunc("POST /assistant/approvals/{id}/deny", srv.handleDenyAssistantApproval)
	mux.HandleFunc("GET /assistant/settings", srv.handleGetAssistantSettings)
	mux.HandleFunc("PUT /assistant/settings", srv.handlePutAssistantSettings)
	mux.HandleFunc("GET /assistant/config", srv.handleGetAssistantConfig)
	mux.HandleFunc("PUT /assistant/config", srv.handlePutAssistantConfig)
	mux.HandleFunc("PUT /assistant/providers/{name}/key", srv.handlePutAssistantProviderKey)
	mux.HandleFunc("DELETE /assistant/providers/{name}/key", srv.handleDeleteAssistantProviderKey)
	mux.HandleFunc("GET /assistant/providers", srv.handleListAssistantProviders)
	mux.HandleFunc("GET /me/assistant", srv.handleGetMyAssistant)
	mux.HandleFunc("PUT /me/assistant", srv.handlePutMyAssistant)
	mux.HandleFunc("PUT /me/assistant/key", srv.handlePutAssistantKey)
	mux.HandleFunc("DELETE /me/assistant/key", srv.handleDeleteAssistantKey)
	// Controllers: GET list (creation is declarative via the Kubernetes API).
	mux.HandleFunc("/controllers", srv.HandleControllers)
	// Clusters: GET list, + cluster-scoped dispatch.
	mux.HandleFunc("/clusters", srv.handleClusters)
	mux.HandleFunc("/clusters/", srv.handleClusterDispatch)
	// RBAC roles: GET list, POST create, GET/PUT/DELETE detail.
	mux.HandleFunc("/roles", srv.handleVarroaRoles)
	mux.HandleFunc("/roles/", srv.handleVarroaRoleDispatch)
	// RBAC role bindings: GET list, POST create, GET/PUT/DELETE detail.
	mux.HandleFunc("/rolebindings", srv.handleVarroaRoleBindings)
	mux.HandleFunc("/rolebindings/", srv.handleVarroaRoleBindingDispatch)
	// VarroaRole /roles and /rolebindings stay flat (core-only).
	// Current user permissions.
	mux.HandleFunc("/me/permissions", srv.handleMePermissions)
	// The opt-in features that are on. The route exists in both states.
	mux.HandleFunc("GET /features", srv.handleFeatures)
	// Activity feed.
	mux.HandleFunc("/activity", srv.handleActivity)
	mux.HandleFunc("/activity/stream", srv.handleActivityStream)
	// Search.
	mux.HandleFunc("/search", srv.handleSearch)
	// Brood-wide SSE stream.
	if deps.Broadcaster != nil {
		mux.HandleFunc("/stream/brood", srv.handleBroodStreamSSE)
	}
	// Brood operations.
	mux.HandleFunc("/brood-operations", srv.handleBroodOperations)
	mux.HandleFunc("/brood-operations/", srv.handleBroodOperations)
	// Brood schedules.
	mux.HandleFunc("/brood-schedules", srv.handleBroodSchedules)
	mux.HandleFunc("/brood-schedules/", srv.handleBroodSchedules)
	// SSE stream-ticket issuance (header-less EventSource auth).
	mux.HandleFunc("POST /stream/ticket", srv.handleStreamTicket)
	// OpenAPI spec (unauthenticated).
	mux.HandleFunc("/openapi.json", srv.HandleOpenAPISpec)
	// RapiDoc docs interface (unauthenticated).
	mux.HandleFunc("/docs", srv.HandleDocs)
	mux.HandleFunc("/docs/", srv.HandleDocs)
	// Update Center.
	mux.HandleFunc("GET /updatecenter", srv.HandleUpdateCenterStatus)
	mux.HandleFunc("GET /updatecenter/plugins", srv.HandleUpdateCenterPlugins)
	mux.HandleFunc("POST /updatecenter/plugins", srv.HandleUpdateCenterUpload)

	// Fleet plugin inventory.
	mux.HandleFunc("/fleet/plugins", srv.HandleFleetPlugins)
	mux.HandleFunc("/fleet/plugins/", srv.HandleFleetPluginDetail)

	// Upgrade tracking: clusterless ProfileCandidate list/get/promote.
	mux.HandleFunc("/version-candidates", srv.HandleVersionCandidates)
	mux.HandleFunc("/version-candidates/", srv.HandleVersionCandidateDispatch)

	// Cells: the flat cell usage family. A cell usage row is a fleet
	// view, so it does not live under /clusters/{cluster}/controllers/.
	mux.HandleFunc("GET /cells/usage", srv.handleListCellUsage)
	mux.HandleFunc("GET /cells/{namespace}/{name}/usage", srv.handleCellUsage)
	mux.HandleFunc("GET /cells/{namespace}/{name}/grants", srv.handleCellGrants)

	// Pipelines: the landing-page tenant list, tenant-scoped job listing,
	// job detail, run list/create, and one test case's history.
	mux.HandleFunc("GET /pipelines", srv.handleListPipelineTenants)
	mux.HandleFunc("GET /pipelines/runs", srv.handleListFleetRuns)
	mux.HandleFunc("GET /pipelines/overview", srv.handlePipelinesOverview)
	mux.HandleFunc("GET /pipelines/runs/stream", srv.handleFleetRunStream)
	mux.HandleFunc("GET /pipelines/runs/groups", srv.handleListFleetRunGroups)
	mux.HandleFunc("GET /pipelines/{tenant}", srv.handleListPipelines)
	mux.HandleFunc("GET /pipelines/{tenant}/jobs/{job}", srv.handleGetPipelineJob)
	mux.HandleFunc("GET /pipelines/{tenant}/jobs/{job}/branches", srv.handleListJobBranches)
	mux.HandleFunc("GET /pipelines/{tenant}/jobs/{job}/badge", srv.handleGetJobBadge)

	mux.HandleFunc("GET /pipelines/{tenant}/jobs/{job}/notes", srv.handleListJobNotes)
	mux.HandleFunc("GET /pipelines/{tenant}/jobs/{job}/runs", srv.handleListRuns)
	mux.HandleFunc("POST /pipelines/{tenant}/jobs/{job}/runs", srv.handleCreateRun)
	mux.HandleFunc("POST /pipelines/{tenant}/jobs/{job}/scan", srv.handleScanMultibranch)
	mux.HandleFunc("GET /pipelines/{tenant}/jobs/{job}/tests/{case}", srv.handleListJobTestCaseHistory)
	mux.HandleFunc("POST /pipelines/{tenant}/markers/validate", srv.handleValidatePipelineMarker)
	mux.HandleFunc("POST /pipelines/{tenant}/lint", srv.handleLintJenkinsfile)
	mux.HandleFunc("GET /pipelines/{tenant}/cell", srv.handleGetTenantCell)
	mux.HandleFunc("POST /pipelines/{tenant}/propose", srv.handleProposePipeline)
	mux.HandleFunc("GET /pipelines/{tenant}/locks", srv.handleListTenantFleetLocks)
	mux.HandleFunc("GET /pipelines/{tenant}/stream", srv.handleTenantRunStream)
	mux.HandleFunc("GET /pipelines/{tenant}/agent", srv.handleGetTenantAgent)
	mux.HandleFunc("GET /pipelines/{tenant}/agent/sessions", srv.handleListTenantAgentSessions)
	mux.HandleFunc("GET /pipelines/{tenant}/agent/capabilities", srv.handleTenantAgentCapabilities)
	mux.HandleFunc("POST /pipelines/{tenant}/agent/run", srv.handleRunTenantAgent)
	mux.HandleFunc("GET /agents", srv.handleListAgents)
	mux.HandleFunc("PUT /agents/{namespace}/{name}/unattended", srv.handlePutAgentUnattended)
	if deps.AgentTasks {
		mux.HandleFunc("GET /pipelines/{tenant}/tasks", srv.handleListAgentTasks)
		mux.HandleFunc("GET /pipelines/{tenant}/tasks/{task}", srv.handleGetAgentTask)
		mux.HandleFunc("GET /pipelines/{tenant}/tasks/{task}/runs", srv.handleListAgentTaskRuns)
		mux.HandleFunc("GET /pipelines/{tenant}/tasks/{task}/runs/{run}", srv.handleGetAgentTaskRun)
		mux.HandleFunc("GET /agents/tasks", srv.handleListAllAgentTasks)
		mux.HandleFunc("POST /pipelines/{tenant}/tasks", srv.handleCreateAgentTask)
		mux.HandleFunc("PUT /pipelines/{tenant}/tasks/{task}", srv.handleUpdateAgentTask)
		mux.HandleFunc("DELETE /pipelines/{tenant}/tasks/{task}", srv.handleDeleteAgentTask)
		mux.HandleFunc("PUT /agents/tasks/{namespace}/{name}/unattended", srv.handlePutAgentTaskUnattended)
		mux.HandleFunc("POST /pipelines/{tenant}/tasks/{task}/run", srv.handleRunAgentTask)
		mux.HandleFunc("POST /pipelines/{tenant}/tasks/{task}/runs/{run}/cancel", srv.handleCancelAgentTaskRun)
		mux.HandleFunc("GET /task-runs/{run}/task", srv.handleGetTaskFile)
		mux.HandleFunc("POST /task-runs/{run}/output", srv.handleTaskOutput)
		mux.HandleFunc("POST /task-runs/{run}/heartbeat", srv.handleTaskHeartbeat)
		mux.HandleFunc("PUT /task-runs/{run}/result", srv.handleTaskResult)
		mux.HandleFunc("PUT /task-runs/{run}/usage", srv.handleTaskUsage)
		mux.HandleFunc("PUT /task-runs/{run}/bundle", srv.handleTaskBundle)
		mux.HandleFunc("POST /task-runs/{run}/exit", srv.handleTaskExit)
	}
	if deps.SecretsEngine {
		// The issuer of the identities. An engine reads both with no sign-in.
		mux.HandleFunc("GET "+identityKeysPath+identity.DiscoveryPath, srv.handleIdentityDiscovery)
		mux.HandleFunc("GET "+identityKeysPath+identity.JWKSPath, srv.handleIdentityJWKS)
		mux.HandleFunc("GET /pipelines/{tenant}/secrets", srv.handleGetTenantSecrets)
	}
	// Runs: detail, log stream, artifacts, tests, changes, downstream, script, restart,
	// cancel, rerun, replay, and the two input routes.
	mux.HandleFunc("GET /runs/{run}", srv.handleGetRun)
	mux.HandleFunc("GET /runs/{run}/log", srv.handleStreamRunLog)
	mux.HandleFunc("GET /runs/{run}/artifacts", srv.handleListRunArtifacts)
	mux.HandleFunc("GET /runs/{run}/artifacts/{path...}", srv.handleDownloadRunArtifact)
	mux.HandleFunc("GET /runs/{run}/tests", srv.handleListRunTests)
	mux.HandleFunc("GET /runs/{run}/changes", srv.handleListRunChanges)
	mux.HandleFunc("GET /runs/{run}/downstream", srv.handleListRunDownstream)
	mux.HandleFunc("GET /runs/{run}/script", srv.handleGetRunScript)
	mux.HandleFunc("GET /runs/{run}/restart", srv.handleGetRunRestart)
	mux.HandleFunc("POST /runs/{run}/restart", srv.handleRestartRun)
	mux.HandleFunc("GET /runs/{run}/notes", srv.handleListRunNotes)
	mux.HandleFunc("POST /runs/{run}/notes", srv.handleCreateRunNote)
	mux.HandleFunc("POST /runs/{run}/cancel", srv.handleCancelRun)
	mux.HandleFunc("POST /runs/{run}/rerun", srv.handleRerunRun)
	mux.HandleFunc("POST /runs/{run}/replay", srv.handleReplayRun)
	mux.HandleFunc("POST /runs/{run}/dismiss", srv.handleDismissRun)
	mux.HandleFunc("DELETE /runs/{run}/dismiss", srv.handleRestoreRun)
	mux.HandleFunc("POST /runs/{run}/notes/{note}/dismiss", srv.handleDismissRunNote)
	mux.HandleFunc("DELETE /runs/{run}/notes/{note}/dismiss", srv.handleRestoreRunNote)
	mux.HandleFunc("POST /runs/{run}/inputs/{input}/proceed", srv.handleProceedRunInput)
	mux.HandleFunc("POST /runs/{run}/inputs/{input}/abort", srv.handleAbortRunInput)

	return http.StripPrefix("/api/v1", mux)
}

// TrimPrefix is a utility for sub-mux routing.
func TrimPrefix(path, prefix string) string {
	return strings.TrimPrefix(path, prefix)
}
