// Package api: the non-HTTP entry points the pipeline MCP tools call
// (design D1a: "the four MCP tools call the same internal services the
// handlers call, so each tool calls the seam itself"). Every method
// here is a thin wrapper over the unexported core the matching HTTP
// handler already uses — handlers_pipelines.go's listRunsMerged and
// resolveTenantTenants, handlers_pipelines_write.go's createRun, and
// handlers_runs.go's runByID — so the MCP surface and the REST surface
// share one implementation of every rule. The exported result types
// below (RunSummary, RunListResult, RunDetail, RunStage) restate the
// JSON shape of the HTTP layer's own unexported response types: revive's
// unexported-return rule forbids an exported method from returning an
// unexported type, so a shape-only mirror is unavoidable here, even
// though every field on it comes from converting the HTTP layer's own
// value.
//
// This file exists separately from handlers_pipelines.go because that
// file is under concurrent edit elsewhere in the same change; every
// function this file calls is unexported and already defined there or
// in a sibling handlers_*.go file.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// RunSummary is one row of a run list: the same shape the pipelines
// REST paths serialize (components/schemas.yaml#RunSummary).
type RunSummary struct {
	RunID         string             `json:"runId"`
	BuildNumber   int64              `json:"buildNumber,omitempty"`
	JobPath       string             `json:"jobPath,omitempty"`
	Status        string             `json:"status"`
	Result        string             `json:"result,omitempty"`
	Branch        string             `json:"branch,omitempty"`
	SCMRevision   string             `json:"scmRevision,omitempty"`
	Actor         string             `json:"actor,omitempty"`
	Cause         string             `json:"cause,omitempty"`
	SCMURL        string             `json:"scmUrl,omitempty"`
	SCMForge      string             `json:"scmForge,omitempty"`
	TriggerSource string             `json:"triggerSource,omitempty"`
	ChangeRequest *changeRequestJSON `json:"changeRequest,omitempty"`
	QueuedAt      *time.Time         `json:"queuedAt,omitempty"`
	StartedAt     *time.Time         `json:"startedAt,omitempty"`
	EndedAt       *time.Time         `json:"endedAt,omitempty"`
	DurationMs    int64              `json:"durationMs,omitempty"`
}

// RunListResult is ListRuns' result: RunSummary rows in the same order
// GET .../runs returns, plus the cross-tenant cursor for the next page
// when one exists.
type RunListResult struct {
	Items      []RunSummary `json:"items"`
	NextCursor string       `json:"nextCursor,omitempty"`
}

// RunStage is one stage row of a RunDetail.
type RunStage struct {
	StageID    string     `json:"stageId"`
	ParentID   string     `json:"parentId,omitempty"`
	Name       string     `json:"name"`
	NodeType   string     `json:"nodeType,omitempty"`
	Status     string     `json:"status"`
	StartedAt  *time.Time `json:"startedAt,omitempty"`
	EndedAt    *time.Time `json:"endedAt,omitempty"`
	DurationMs int64      `json:"durationMs,omitempty"`
	Error      string     `json:"error,omitempty"`
}

// RunDetail is GetRun's result: the same shape GET /runs/{run}
// serializes (components/schemas.yaml#RunDetail).
type RunDetail struct {
	RunID             string                   `json:"runId"`
	JobPath           string                   `json:"jobPath"`
	TenantFolder      string                   `json:"tenantFolder"`
	Tenant            string                   `json:"tenant"`
	BuildNumber       int64                    `json:"buildNumber,omitempty"`
	Branch            string                   `json:"branch,omitempty"`
	SCMRevision       string                   `json:"scmRevision,omitempty"`
	Status            string                   `json:"status"`
	Result            string                   `json:"result,omitempty"`
	QueuedAt          *time.Time               `json:"queuedAt,omitempty"`
	StartedAt         *time.Time               `json:"startedAt,omitempty"`
	EndedAt           *time.Time               `json:"endedAt,omitempty"`
	DurationMs        int64                    `json:"durationMs,omitempty"`
	Actor             string                   `json:"actor,omitempty"`
	Cause             string                   `json:"cause,omitempty"`
	SCMURL            string                   `json:"scmUrl,omitempty"`
	SCMForge          string                   `json:"scmForge,omitempty"`
	TriggerSource     string                   `json:"triggerSource,omitempty"`
	ChangeRequest     *changeRequestJSON       `json:"changeRequest,omitempty"`
	Params            map[string]string        `json:"params,omitempty"`
	TestsTotal        int32                    `json:"testsTotal,omitempty"`
	TestsFailed       int32                    `json:"testsFailed,omitempty"`
	TestsSkipped      int32                    `json:"testsSkipped,omitempty"`
	LogFinalized      bool                     `json:"logFinalized,omitempty"`
	LogComplete       bool                     `json:"logComplete,omitempty"`
	InterruptedReason string                   `json:"interruptedReason,omitempty"`
	InterruptedDetail string                   `json:"interruptedDetail,omitempty"`
	TriggerError      string                   `json:"triggerError,omitempty"`
	TriggerReasonCode string                   `json:"triggerReasonCode,omitempty"`
	RetryRunID        string                   `json:"retryRunId,omitempty"`
	RerunRefusal      string                   `json:"rerunRefusal,omitempty"`
	Stages            []RunStage               `json:"stages,omitempty"`
	Source            *runSourceJSON           `json:"source,omitempty"`
	Summary           string                   `json:"summary,omitempty"`
	Digest            *runDigestJSON           `json:"digest,omitempty"`
	Inputs            []runInputJSON           `json:"inputs,omitempty"`
	TestReport        *runTestReportDetailJSON `json:"testReport,omitempty"`
	Cases             []runTestCaseJSON        `json:"cases,omitempty"`
	Quality           *RunQualityJSON          `json:"quality,omitempty"`
	ReplayOf          string                   `json:"replayOf,omitempty"`
	RestartOf         string                   `json:"restartOf,omitempty"`
	RestartStage      string                   `json:"restartStage,omitempty"`
	Restart           *RunRestart              `json:"restart,omitempty"`
	RejectedSignature string                   `json:"rejectedSignature,omitempty"`
	CommandRefusal    *runCommandRefusalJSON   `json:"commandRefusal,omitempty"`
	Upstream          *RunLink                 `json:"upstream,omitempty"`
	Downstream        *RunLinkPage             `json:"downstream,omitempty"`
	Waiting           *RunWaitJSON             `json:"waiting,omitempty"`
	Dismissal         *RunDismissal            `json:"dismissal,omitempty"`
	CancelledBy       string                   `json:"cancelledBy,omitempty"`
	// AgentTasks holds the task runs that the run started and that the reader may see.
	AgentTasks []runAgentTaskJSON `json:"agentTasks,omitempty"`
}

// convertJSON re-shapes in into a T by round-tripping through JSON. Every
// caller here converts between two types whose json tags already agree
// field for field, so the round trip is a pure re-typing, never a
// projection: it exists only to give an exported method an exported
// return type without hand-copying each field.
func convertJSON[T any](in any) (T, error) {
	var out T
	b, err := json.Marshal(in)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return out, err
	}
	return out, nil
}

// readerServiceError maps a recordstore.Reader failure onto a
// *ServiceError: nil stays nil, ErrUnavailable is 503 with the unreachable
// code, ErrSchemaTooOld is 503, and every other error is 500. It is
// handleReaderError's non-HTTP counterpart, for a caller that reports
// through a *ServiceError instead of writing an HTTP response.
func (s *Server) readerServiceError(err error, action string) *ServiceError {
	if err == nil {
		return nil
	}
	if errors.Is(err, recordstore.ErrUnavailable) {
		return recordStoreUnreachable()
	}
	if errors.Is(err, recordstore.ErrSchemaTooOld) {
		return &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}
	}
	s.deps.Logger.Error(action, "error", err)
	return &ServiceError{Status: http.StatusInternalServerError, Message: action + " failed"}
}

// RunPipeline is the run_pipeline MCP tool's entry into design D3's
// write path. The MCP tool carries no client token, so the BFF mints a
// fresh run identifier for every call (design D3a: "a request that
// carries no clientToken gets one the BFF mints as a UUIDv7"). It
// authorizes with the tenant write check, exactly as
// POST /pipelines/{tenant}/jobs/{job}/runs does. target names the
// cluster the command actually reached, the selected tenant, and the
// folder-qualified job path, for the caller's own activity audit; it is
// zero whenever serr is set.
func (s *Server) RunPipeline(ctx context.Context, claims *auth.Claims, tenant, jobPath, cluster string, parameters map[string]string) (runID, intentKey string, target RequestTarget, serr *ServiceError) {
	return s.createRun(ctx, claims, tenant, jobPath, "", cluster, parameters)
}

// GetRunScript is GET /runs/{run}/script's service entry. It authorizes
// with the run read check, so a run the caller may not read answers 404,
// and it answers the same shape the HTTP path serializes.
func (s *Server) GetRunScript(ctx context.Context, claims *auth.Claims, runID string) (RunScript, *ServiceError) {
	if s.deps.RecordStore == nil || s.deps.BlobStore == nil {
		return RunScript{}, &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}
	}
	run, _, serr := s.runByID(ctx, claims, runID)
	if serr != nil {
		return RunScript{}, serr
	}
	out, err := s.runScriptSource(ctx, run)
	if err != nil {
		s.deps.Logger.Error("read run script", "runId", run.RunID, "error", err)
		return RunScript{}, &ServiceError{Status: http.StatusInternalServerError, Message: "read run script failed"}
	}
	return out, nil
}

// ReplayRun is the replay_run MCP tool's entry into POST
// /runs/{run}/replay. It authorizes with the tenant write check on the
// run's own tenant, exactly as the HTTP path does, and reports no outcome:
// the caller reads the new run to learn it. target names the cluster of
// the home member the command reached and the run's tenant and job path,
// for the caller's own activity audit; it is zero whenever serr is set.
func (s *Server) ReplayRun(ctx context.Context, claims *auth.Claims, runID, script string) (newRunID, intentKey string, target RequestTarget, serr *ServiceError) {
	return s.replayRun(ctx, claims, runID, script)
}

// ScanMultibranch is the scan_multibranch MCP tool's entry into POST
// /pipelines/{tenant}/jobs/{job}/scan. It authorizes with the tenant write
// check, exactly as the HTTP path does. target names the cluster of the
// home member the command reached, the tenant, and the folder-qualified
// job path, for the caller's own activity audit; it is zero whenever serr
// is set.
func (s *Server) ScanMultibranch(ctx context.Context, claims *auth.Claims, tenant, jobPath, cluster string) (scanID string, target RequestTarget, serr *ServiceError) {
	return s.scanMultibranch(ctx, claims, tenant, jobPath, cluster)
}

// ProceedRunInput is the proceed_run_input MCP tool's entry into the
// proceed route. It authorizes with the tenant write check on the run's
// own tenant, exactly as POST /runs/{run}/inputs/{input}/proceed does,
// and reports no outcome: the caller reads the run again to learn it. It
// answers the cluster the command went to and the run's tenant and job
// path, for the tool's audit event.
func (s *Server) ProceedRunInput(ctx context.Context, claims *auth.Claims, runID, inputID string, parameters map[string]string) (RequestTarget, *ServiceError) {
	return s.answerRunInput(ctx, claims, runID, inputID, mitev1.CommandTypeProceedInput, parameters)
}

// AbortRunInput is the abort_run_input MCP tool's entry into the abort
// route. It authorizes the same way ProceedRunInput does, and carries no
// parameters.
func (s *Server) AbortRunInput(ctx context.Context, claims *auth.Claims, runID, inputID string) (RequestTarget, *ServiceError) {
	return s.answerRunInput(ctx, claims, runID, inputID, mitev1.CommandTypeAbortInput, nil)
}

// CancelRun is the cancel_run MCP tool's entry into POST
// /runs/{run}/cancel. It authorizes with the tenant write check on the
// run's own tenant, exactly as the HTTP path does, and reports no outcome:
// the caller reads the run again to learn it. It answers the cluster the
// command went to and the run's tenant and job path, for the tool's audit
// event.
func (s *Server) CancelRun(ctx context.Context, claims *auth.Claims, runID string) (RequestTarget, *ServiceError) {
	return s.cancelRun(ctx, claims, runID)
}

// ListRuns is the list_runs MCP tool's entry into design D1's
// cross-tenant run list. limit is the caller's already-clamped value:
// the MCP tool clamps to 200 rather than answering 400 on an
// out-of-range value, matching list_activity, so the clamp happens in
// the tool, not here. The four filters are separate strings, not
// handlers_pipelines.go's unexported listRunsFilters, because that type
// cannot appear in another package's call to an exported method.
func (s *Server) ListRuns(ctx context.Context, claims *auth.Claims, tenant, jobPath, branch, result, actor, cause string, limit int, cursor string) (RunListResult, *ServiceError, error) {
	if s.deps.RecordStore == nil {
		return RunListResult{}, &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}, nil
	}
	refs, serr := s.resolveTenantTenants(ctx, claims, tenant)
	if serr != nil {
		return RunListResult{}, serr, nil
	}
	admitted, jobPath := s.readableJobTenants(claims, refs, tenant, jobPath)
	if len(admitted) == 0 {
		return RunListResult{}, &ServiceError{Status: http.StatusNotFound, Message: "job not found"}, nil
	}
	filters := listRunsFilters{branch: branch, result: result, actor: actor, cause: cause}
	resp, serr, err := s.listRunsMerged(ctx, claims, admitted, jobPath, filters, limit, cursor)
	if serr != nil || err != nil {
		return RunListResult{}, serr, err
	}
	out, cerr := convertJSON[RunListResult](resp)
	if cerr != nil {
		return RunListResult{}, nil, cerr
	}
	if out.Items == nil {
		out.Items = []RunSummary{}
	}
	return out, nil, nil
}

// GetRun is the get_run MCP tool's entry into design D1a's run read
// path: it authorizes with the same run read check as GET /runs/{run}
// and returns the same detail shape.
func (s *Server) GetRun(ctx context.Context, claims *auth.Claims, runID string) (RunDetail, *ServiceError) {
	if s.deps.RecordStore == nil {
		return RunDetail{}, &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}
	}
	run, stages, serr := s.runByID(ctx, claims, runID)
	if serr != nil {
		return RunDetail{}, serr
	}
	retryRunID := ""
	if intent, found, err := s.deps.RecordStore.GetIntentByKey(ctx, run.Cluster, run.Tenant, "retry:"+run.RunID); err == nil && found {
		retryRunID = intent.RunID
	}
	tenantFolder := ""
	if ref, err := TenantRefFromRow(run.Cluster, run.Namespace, run.Cell, run.Tenant); err == nil {
		tenantFolder = ref.Folder
	} else {
		s.deps.Logger.Warn("resolve run tenant folder failed", "runId", run.RunID, "error", err)
	}
	detail := buildRunDetail(run, stages, retryRunID, tenantFolder)
	if run.Status == recordstore.StatusCompleted || run.Status == recordstore.StatusDuplicate {
		// A failed home read leaves the restart object out. The run read still answers.
		if restart, rerr := s.runRestartSource(ctx, run); rerr == nil {
			detail.Restart = &restart
		} else {
			s.deps.Logger.Warn("read run restart failed", "runId", run.RunID, "error", rerr)
		}
	}
	// A failed case read degrades the two case lists alone: the run read
	// and the rest of the digest still answer.
	cases, casesErr := s.deps.RecordStore.ListTestCases(ctx, run.RunID)
	if casesErr != nil {
		s.deps.Logger.Warn("read run test cases failed", "runId", run.RunID, "error", casesErr)
	} else if len(cases) > 0 {
		detail.Cases = buildRunTestCases(cases)
	}
	// A failed quality read leaves the field out. The run read still answers.
	detail.Quality = s.runQualityJSON(ctx, run.RunID)
	detail.Digest = computeRunDigest(ctx, s.deps.BlobStore, run, stages, runTestCaseRead{cases: cases, err: casesErr})
	detail.Upstream = s.upstreamRunLink(claims, run)
	// A failed downstream read leaves the list out. The run read still answers.
	downstream, dErr := s.downstreamRunPage(ctx, claims, run.RunID, runDetailDownstreamLimit, "")
	switch {
	case dErr != nil:
		s.deps.Logger.Warn("read downstream runs failed", "runId", run.RunID, "error", dErr)
	case len(downstream.Items) > 0:
		detail.Downstream = &downstream
	}
	detail.Waiting = s.runWaitJSON(ctx, run)
	out, cerr := convertJSON[RunDetail](detail)
	if cerr != nil {
		return RunDetail{}, &ServiceError{Status: http.StatusInternalServerError, Message: "encode run detail failed"}
	}
	// A failed read leaves the task runs out. The run read still answers.
	if out.AgentTasks, serr = s.runAgentTasks(ctx, claims, run); serr != nil {
		s.deps.Logger.Warn("read the agent tasks of a run failed", "runId", run.RunID, "error", serr)
	}
	return out, nil
}

// RunWaitJSON is the waiting reason of a queued run that a concurrency cap
// holds. Kind is "tenant" or "cell". Limit names the tenant limit and is
// empty for a cell cap.
type RunWaitJSON struct {
	Kind    string    `json:"kind"`
	Limit   string    `json:"limit,omitempty"`
	Max     int32     `json:"max"`
	Running int32     `json:"running"`
	Cell    string    `json:"cell,omitempty"`
	Since   time.Time `json:"since"`
}

// runWaitEntry is one waiting run of a job: its run id and its reason.
type runWaitEntry struct {
	RunID string `json:"runId"`
	RunWaitJSON
}

// runWaitJSON reads the live wait of a queued run. A read error is logged
// and leaves the reason out, so the run read still answers.
func (s *Server) runWaitJSON(ctx context.Context, run recordstore.Run) *RunWaitJSON {
	if run.Status != "QUEUED" {
		return nil
	}
	w, ok, err := s.deps.RecordStore.GetRunWait(ctx, run.RunID)
	if err != nil {
		s.deps.Logger.Warn("read run wait failed", "runId", run.RunID, "error", err)
		return nil
	}
	if !ok {
		return nil
	}
	return &RunWaitJSON{Kind: w.Kind, Limit: w.Limit, Max: w.Max, Running: w.Running, Cell: w.Cell, Since: w.Since}
}

// GetRunLog is the get_run_log MCP tool's entry into the log history
// reader, bounded to one window instead of streamed (mcp-jenkins-proxy,
// "get_run_log SHALL return a bounded text result"). It authorizes with
// the run read check and reads the run's console object. It splits the
// object into lines with console notes removed by the rule the SSE path
// uses (splitRunLogLines), then buildRunLogWindow selects the window. A
// zero fromLine selects the last lines. It starts no live tail: it never
// touches the tail registry the SSE handler uses, so an agent that needs
// live output must poll.
func (s *Server) GetRunLog(ctx context.Context, claims *auth.Claims, runID string, fromLine int64, lines int) (RunLogWindow, *ServiceError) {
	if s.deps.RecordStore == nil {
		return RunLogWindow{}, &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}
	}
	if s.deps.BlobStore == nil {
		return RunLogWindow{}, &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}
	}
	run, _, serr := s.runByID(ctx, claims, runID)
	if serr != nil {
		return RunLogWindow{}, serr
	}

	consoleData, err := readRunLogObject(ctx, s.deps.BlobStore, run.RunID)
	if err != nil {
		s.deps.Logger.Error("read run log", "run_id", run.RunID, "error", err)
		return RunLogWindow{}, &ServiceError{Status: http.StatusInternalServerError, Message: "read run log failed"}
	}

	logLines, _, _ := splitUnfinishedTail(splitRunLogLines(consoleData, map[int64]runLogIndexEntry{}), consoleData, run.Status)
	return buildRunLogWindow(logLines, fromLine, lines, RunLogTextMaxBytes), nil
}

// FleetLockRow is one row of a fleet lock list: the same shape both lock
// routes serialize (components/schemas.yaml#FleetLock). The response
// carries no holder field and no queue position, so a consumer that
// wants either groups the rows it already has by name.
type FleetLockRow struct {
	Name         string     `json:"name"`
	Cluster      string     `json:"cluster"`
	Tenant       string     `json:"tenant"`
	JobPath      string     `json:"jobPath"`
	State        string     `json:"state"`
	RunID        string     `json:"runId"`
	RunLink      *string    `json:"runLink,omitempty"`
	WaitingSince *time.Time `json:"waitingSince,omitempty"`
	AcquiredAt   *time.Time `json:"acquiredAt,omitempty"`
}

// ListFleetLocks is the list_fleet_locks MCP tool's entry into the tenant
// lock read. It is the same read GET /pipelines/{tenant}/locks serves, so
// the tool and the route authorize a caller and shape a row
// identically. The tenant read check answers for every resolved tenant,
// and a tenant the caller may read on no tenant answers not found.
func (s *Server) ListFleetLocks(ctx context.Context, claims *auth.Claims, tenant string) ([]FleetLockRow, *ServiceError) {
	if s.deps.RecordStore == nil {
		return nil, &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}
	}
	refs, serr := s.resolveTenantTenants(ctx, claims, tenant)
	if serr != nil {
		return nil, serr
	}
	var admitted []TenantRef
	for _, ref := range refs {
		if s.canReadPipeline(claims, ref, "") {
			admitted = append(admitted, ref)
		}
	}
	if len(admitted) == 0 {
		return nil, &ServiceError{Status: http.StatusNotFound, Message: "tenant not found"}
	}

	rows, err := s.listTenantFleetLocks(ctx, claims, admitted)
	if serr := s.readerServiceError(err, "list fleet locks"); serr != nil {
		return nil, serr
	}
	out, cerr := convertJSON[[]FleetLockRow](rows)
	if cerr != nil {
		return nil, &ServiceError{Status: http.StatusInternalServerError, Message: "encode fleet locks failed"}
	}
	if out == nil {
		out = []FleetLockRow{}
	}
	return out, nil
}
