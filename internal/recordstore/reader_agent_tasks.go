package recordstore

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// RunAgentTask is one start of the agent task step in a run, as a reader of the
// run can get it. The BFF decides which part of it a caller sees.
//
// Admission is pending, start_lost, or accepted. Only an accepted row has the
// fields after StartMode.
type RunAgentTask struct {
	StepID     string
	Attempt    int
	StageID    string
	Task       string
	TaskTenant string
	Admission  string
	StartMode  string

	Waited bool
	// TaskTenantUID, TaskUID, SessionID, and SessionStartedAt are the identity of
	// the task run. They stay after the retention deleted the session.
	TaskNamespace    string
	TaskTenantUID    string
	TaskUID          string
	SessionID        *uuid.UUID
	SessionStartedAt *time.Time

	State      string
	SkipReason string
	ExitCode   *int
	ErrorCode  string
	// Result is the JSON value of the result file of an ended task run. JSON null
	// is a result, and nil is no result.
	Result         json.RawMessage
	PullRequestURL string
	StartedAt      *time.Time
	EndedAt        *time.Time
	CancelledBy    string
}

// TaskAccepted reports whether a start got a task run.
func (t RunAgentTask) TaskAccepted() bool { return t.Admission == taskAdmissionAccepted }

// runAgentTasksSQL reads the link rows of one run in one statement. One snapshot
// then holds the row and its session, so a delete of the session during the read
// gives the session or the copy of the row.
//
// Only an accepted row joins its session. The late session of a failed admission
// is no fact of the build. A refused start and a marker row give nothing.
const runAgentTasksSQL = `
	SELECT t.step_id, t.attempt, t.stage_id, t.task_name, t.task_tenant, t.admission,
	       COALESCE(t.start_mode, ''), t.waited, t.task_namespace,
	       CASE WHEN s.id IS NULL THEN t.task_tenant_uid ELSE COALESCE(s.context->>'tenantUID', '') END,
	       t.task_uid, t.session_id,
	       CASE WHEN s.id IS NULL THEN t.session_started_at ELSE s.started_at END,
	       CASE WHEN s.id IS NULL THEN COALESCE(t.state, '') ELSE f.state END,
	       COALESCE(CASE WHEN s.id IS NULL THEN t.skip_reason ELSE f.skip_reason END, ''),
	       CASE WHEN s.id IS NULL THEN t.exit_code ELSE f.exit_code END,
	       COALESCE(CASE WHEN s.id IS NULL THEN t.error_code ELSE f.error_code END, ''),
	       COALESCE(CASE WHEN s.id IS NULL THEN t.pull_request_url ELSE f.pull_request_url END, ''),
	       CASE WHEN s.id IS NULL THEN t.started_at ELSE f.started_at END,
	       CASE WHEN s.id IS NULL THEN t.ended_at ELSE f.ended_at END,
	       COALESCE(CASE WHEN s.id IS NULL THEN t.cancelled_by ELSE f.cancelled_by END, ''),
	       CASE WHEN s.id IS NULL THEN t.result
	            WHEN f.ended_at IS NOT NULL THEN (
	                SELECT e.payload->'result' FROM varroa.agent_session_events e
	                 WHERE e.session_id = s.id AND e.type = 'result' AND e.payload ? 'result'
	                 ORDER BY e.seq LIMIT 1) END
	  FROM varroa.run_agent_tasks t
	  LEFT JOIN varroa.agent_sessions s ON s.id = t.session_id AND t.admission = '` + taskAdmissionAccepted + `'
	  LEFT JOIN LATERAL (` + taskSessionFactsSQL + ` WHERE s.id = t.session_id) f ON f.id = s.id
	 WHERE t.run_id = $1 AND t.run_created_at = $2
	   AND t.admission IN ('` + taskAdmissionPending + `', '` + taskAdmissionStartLost + `', '` + taskAdmissionAccepted + `')
	 ORDER BY t.created_at, t.step_id, t.attempt`

// ListRunAgentTasks answers the task runs that one run started, in the order of
// their creation. It answers no row for a run with none.
func (r *pgReader) ListRunAgentTasks(ctx context.Context, runID string, runCreatedAt time.Time) ([]RunAgentTask, error) {
	if err := r.checkSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := r.pool.Query(ctx, runAgentTasksSQL, runID, runCreatedAt)
	if err != nil {
		if isUndefinedTable(err) {
			return nil, fmt.Errorf("%w: run_agent_tasks is missing", ErrSchemaTooOld)
		}
		return nil, fmt.Errorf("list the agent tasks of a run: %w", err)
	}
	defer rows.Close()
	var out []RunAgentTask
	for rows.Next() {
		var (
			t      RunAgentTask
			result []byte
		)
		if err := rows.Scan(&t.StepID, &t.Attempt, &t.StageID, &t.Task, &t.TaskTenant, &t.Admission,
			&t.StartMode, &t.Waited, &t.TaskNamespace, &t.TaskTenantUID, &t.TaskUID, &t.SessionID, &t.SessionStartedAt,
			&t.State, &t.SkipReason, &t.ExitCode, &t.ErrorCode, &t.PullRequestURL, &t.StartedAt, &t.EndedAt,
			&t.CancelledBy, &result); err != nil {
			return nil, fmt.Errorf("scan an agent task of a run: %w", err)
		}
		if !t.TaskAccepted() {
			// The row can hold the copy of a late session, which is no fact of the build.
			t = RunAgentTask{
				StepID: t.StepID, Attempt: t.Attempt, StageID: t.StageID, Task: t.Task, TaskTenant: t.TaskTenant,
				Admission: t.Admission, StartMode: t.StartMode,
			}
		} else if result != nil {
			t.Result = result
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the agent tasks of a run: %w", err)
	}
	return out, nil
}
