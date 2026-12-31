package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// runAgentTaskJSON is one task run that a run started. A short entry has the first five
// fields alone. Each other field is absent when the task run has no value for it.
type runAgentTaskJSON struct {
	StepID  string `json:"stepId"`
	Attempt int    `json:"attempt"`
	// StageID is empty for a step outside each stage.
	StageID string `json:"stageId"`
	Task    string `json:"task"`
	State   string `json:"state"`

	TaskTenant string `json:"taskTenant,omitempty"`
	StartMode  string `json:"startMode,omitempty"`
	Waited     *bool  `json:"waited,omitempty"`
	SkipReason string `json:"skipReason,omitempty"`
	ExitCode   *int   `json:"exitCode,omitempty"`
	ErrorCode  string `json:"errorCode,omitempty"`
	// Result is the value of the result file. JSON null is a result.
	Result          json.RawMessage `json:"result,omitempty"`
	PullRequestURL  string          `json:"pullRequestUrl,omitempty"`
	RunID           string          `json:"runId,omitempty"`
	URL             string          `json:"url,omitempty"`
	ApprovalPending *bool           `json:"approvalPending,omitempty"`
	StartedAt       *time.Time      `json:"startedAt,omitempty"`
	EndedAt         *time.Time      `json:"endedAt,omitempty"`
	CancelledBy     *taskActor      `json:"cancelledBy,omitempty"`
}

// entryLevel is how much of a task run a reader of its build gets.
type entryLevel int

const (
	// entryNone gives no entry, and the answer does not say so.
	entryNone entryLevel = iota
	// entryShort gives the facts of the build: the step, the task name, and the state.
	entryShort
	entryFull
)

// runAgentTasks gives the task runs that run started, as claims can see them. The caller
// makes the run read check first. With the feature off, it reads nothing.
func (s *Server) runAgentTasks(ctx context.Context, claims *auth.Claims, run recordstore.Run) ([]runAgentTaskJSON, *ServiceError) {
	if !s.deps.AgentTasks {
		return nil, nil
	}
	rows, err := s.deps.RecordStore.ListRunAgentTasks(ctx, run.RunID, run.CreatedAt)
	if err != nil {
		return nil, s.readerServiceError(err, "list the agent tasks of a run")
	}
	var out []runAgentTaskJSON
	access := linkedTaskAccess{s: s, claims: claims, tenants: map[string]grantDecision{}}
	actors := s.newTaskProjection(claims)
	actors.builds[[2]string{run.Tenant, run.RunID}] = s.startedByRun(run)
	for _, row := range rows {
		level := access.linkedTaskDecision(ctx, row)
		if level == entryNone {
			continue
		}
		entry := runAgentTaskJSON{StepID: row.StepID, Attempt: row.Attempt, StageID: row.StageID, Task: row.Task, State: row.State}
		if !row.TaskAccepted() {
			entry.State = row.Admission
		}
		if level == entryFull {
			waited, pending := row.Waited, row.State == string(agent.StateWaitingApproval)
			entry.TaskTenant, entry.StartMode, entry.Waited = row.TaskTenant, row.StartMode, &waited
			entry.SkipReason, entry.ExitCode, entry.ErrorCode = row.SkipReason, row.ExitCode, row.ErrorCode
			entry.Result, entry.PullRequestURL, entry.ApprovalPending = row.Result, row.PullRequestURL, &pending
			entry.StartedAt, entry.EndedAt = row.StartedAt, row.EndedAt
			if row.SessionID != nil {
				entry.RunID = row.SessionID.String()
				entry.URL = s.taskPageURL(row.TaskTenant, row.Task, row.TaskNamespace, "run", entry.RunID)
			}
			if row.CancelledBy != "" {
				by := actors.projectTaskActor(ctx, row.CancelledBy, taskCaller{})
				entry.CancelledBy = &by
			}
		}
		out = append(out, entry)
	}
	return out, nil
}

// linkedTaskAccess decides the entries of one answer. It resolves each task tenant one
// time.
type linkedTaskAccess struct {
	s       *Server
	claims  *auth.Claims
	tenants map[string]grantDecision
}

// linkedTaskDecision makes the three checks of agentTaskSessionDecision with the stored
// identity of a task run, so it needs no session. The run fence and the UID of the
// Tenant object decide before the tenant read check: a task run that they refuse gives no
// short entry. A check with no answer gives no entry.
//
// A start with no accepted task run gives the short entry. It holds no fact of a task run.
func (l linkedTaskAccess) linkedTaskDecision(ctx context.Context, row recordstore.RunAgentTask) entryLevel {
	if !row.TaskAccepted() {
		return entryShort
	}
	read := l.tenantRead(ctx, row.TaskTenant)
	in, serr := l.s.agentTaskInput()
	if read == grantUnknown || serr != nil {
		return entryNone
	}
	tenant := pipelinesTenantObject(in, row.TaskTenant)
	if tenant == nil || row.TaskTenantUID == "" || row.TaskTenantUID != string(tenant.UID) {
		return entryNone
	}
	fence := l.s.runReadFence(l.claims, row.TaskTenant)
	if !fence.IsZero() && (row.SessionStartedAt == nil || row.SessionStartedAt.Before(fence)) {
		return entryNone
	}
	if read != grantAllowed {
		return entryShort
	}
	return entryFull
}

// tenantRead applies the tenant read check to the pipelines Tenant of a name.
func (l linkedTaskAccess) tenantRead(ctx context.Context, tenant string) grantDecision {
	if d, ok := l.tenants[tenant]; ok {
		return d
	}
	ref, serr := l.s.resolvePipelinesTenant(ctx, l.claims, tenant)
	var d grantDecision
	switch {
	case serr == nil:
		d = grantOf(l.s.canReadPipeline(l.claims, ref, ""))
	case serr.Status >= http.StatusInternalServerError:
		d = grantUnknown
	default:
		d = grantRefused
	}
	l.tenants[tenant] = d
	return d
}

// taskPageURL gives the page of a task with one more query value. It is empty without a
// dashboard address.
func (s *Server) taskPageURL(tenant, task, namespace, key, value string) string {
	base := s.dashboardBase()
	if base == "" {
		return ""
	}
	return base + "/pipelines/" + url.PathEscape(tenant) + "/tasks/" + url.PathEscape(task) + "?" +
		url.Values{"namespace": {namespace}, key: {value}}.Encode()
}
