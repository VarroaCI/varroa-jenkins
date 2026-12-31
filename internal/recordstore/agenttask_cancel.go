package recordstore

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// taskCancelStepStopped is the cancel reason of a step that Jenkins stopped.
const taskCancelStepStopped = "step_stopped"

// taskCancel answers the cancel of a stopped step. It needs no current placement
// and no checkpoint, because the owner of a run can always stop its own step.
//
// The answer always has a task when the recorder accepted the cancel. A pending
// or live task run in it means that the request is stored.
func taskCancel(ctx context.Context, pool *pgxpool.Pool, deps AgentTaskDeps, req CrossTenantRequest) (CrossTenantResponse, error) {
	if refusal := taskRequestRefusal(deps, req); refusal != nil {
		return *refusal, nil
	}
	var (
		resp   CrossTenantResponse
		intent *intentRow
	)
	requested := false
	err := inTaskTx(ctx, pool, pgx.TxOptions{}, func(tx pgx.Tx) (bool, error) {
		facts, refusal, err := taskCaller(ctx, tx, req)
		if err != nil {
			return false, err
		}
		if refusal != nil {
			resp = *refusal
			return false, nil
		}
		intent = facts.intent
		if facts.row == nil {
			resp.Task = &TaskAnswer{Admission: taskAdmissionCancelled}
			return markCancelBeforeStart(ctx, tx, req, facts.intent)
		}

		row := facts.row
		live := !row.admissionFailed() && !row.present().ended()
		if live && row.startMode != taskStartModeWaited {
			resp = *taskRefusal(ReasonNotWaited, "the step does not wait for this task run")
			return false, nil
		}
		if resp.Task, err = taskAnswer(ctx, tx, deps, row); err != nil {
			return false, err
		}
		if !live || row.cancelRequestedAt != nil {
			return false, nil
		}
		if err := storeTaskCancel(ctx, tx, req, facts.intent); err != nil {
			return false, err
		}
		requested = true
		return true, nil
	})
	if err != nil {
		return CrossTenantResponse{}, err
	}
	if requested {
		notifyTaskRow(deps.Runs, taskOwnerOf(intent))
	}
	return resp, nil
}

// markCancelBeforeStart writes the marker row of a cancel that passed its start.
// A start of that key that arrives later then admits no work. At the row limit
// it writes nothing, because the limit refuses that start.
func markCancelBeforeStart(ctx context.Context, tx pgx.Tx, req CrossTenantRequest, intent *intentRow) (bool, error) {
	below, err := belowTaskRowLimit(ctx, tx, intent)
	if err != nil || !below {
		return false, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO varroa.run_agent_tasks (
			run_id, run_created_at, step_id, attempt, cluster, tenant, job_path, admission, created_at, updated_at)
		SELECT $1, $2, $3, $4, $5, $6, $7, '`+taskAdmissionCancelled+`', at, at
		  FROM (SELECT clock_timestamp() AS at) AS clock
	`, intent.runID, intent.createdAt, req.StepID, req.Attempt, intent.cluster, intent.tenant, intent.jobPath); err != nil {
		return false, fmt.Errorf("mark a cancel before its start: %w", err)
	}
	return true, nil
}

// storeTaskCancel writes the first cancel request of a waited row. The caller
// holds the lock of the row.
func storeTaskCancel(ctx context.Context, tx pgx.Tx, req CrossTenantRequest, intent *intentRow) error {
	if _, err := tx.Exec(ctx, `
		UPDATE varroa.run_agent_tasks
		   SET cancel_requested_at = clock.at, cancel_reason = '`+taskCancelStepStopped+`',
		       next_check_at = clock.at, updated_at = clock.at
		  FROM (SELECT clock_timestamp() AS at) AS clock
		 WHERE run_id = $1 AND step_id = $2 AND attempt = $3 AND cancel_requested_at IS NULL
	`, intent.runID, req.StepID, req.Attempt); err != nil {
		return fmt.Errorf("store the cancel of a task run: %w", err)
	}
	return nil
}
