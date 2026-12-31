package recordstore

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// taskJoinLimit is the most join executions of one link row. An entry never goes,
// so a stopped join keeps its place.
const taskJoinLimit = 16

// The states of a join entry.
const (
	taskJoinEffective = "effective"
	taskJoinStopped   = "stopped"
)

// taskJoin is one entry of run_agent_tasks.joins: one execution of join(). No
// statement changes or removes an entry.
type taskJoin struct {
	ID    string `json:"join_id"`
	State string `json:"state"`
}

// joinState gives the state of the entry of joinID. It is empty for no entry.
func (r *taskLinkRow) joinState(joinID string) string {
	if i := slices.IndexFunc(r.joins, func(j taskJoin) bool { return j.ID == joinID }); i >= 0 {
		return r.joins[i].State
	}
	return ""
}

// taskJoinStatus answers a poll of a join. The first one makes the task run a
// waited one, so each poll takes the locks of a write.
func taskJoinStatus(ctx context.Context, pool *pgxpool.Pool, deps AgentTaskDeps, req CrossTenantRequest) (CrossTenantResponse, error) {
	var (
		resp   CrossTenantResponse
		intent *intentRow
	)
	joined := false
	err := inTaskTx(ctx, pool, pgx.TxOptions{}, func(tx pgx.Tx) (bool, error) {
		facts, refusal, err := taskCaller(ctx, tx, req)
		if err != nil {
			return false, err
		}
		if refusal == nil && facts.row == nil {
			refusal = taskRowMissing()
		}
		if refusal != nil {
			resp = *refusal
			return false, nil
		}
		intent = facts.intent
		if !facts.row.admissionFailed() {
			if facts.row.joinState(req.JoinID) == taskJoinStopped {
				resp.Task = &TaskAnswer{Admission: taskAdmissionCancelled}
				return false, nil
			}
			if joined, refusal, err = joinTaskRow(ctx, tx, req, facts); err != nil {
				return false, err
			}
			if refusal != nil {
				resp = *refusal
				return false, nil
			}
		}
		resp.Task, err = taskAnswer(ctx, tx, deps, facts.row)
		return joined, err
	})
	if err != nil {
		return CrossTenantResponse{}, err
	}
	if joined {
		notifyTaskRow(deps.Runs, taskOwnerOf(intent))
	}
	return resp, nil
}

// joinTaskRow makes the task run a waited one for a join with no entry. It answers
// false for a repeat, which needs no checkpoint. The limit comes before the
// checkpoint, because at the limit no join can write.
func joinTaskRow(ctx context.Context, tx pgx.Tx, req CrossTenantRequest, facts callerFacts) (bool, *CrossTenantResponse, error) {
	if facts.row.joinState(req.JoinID) == taskJoinEffective {
		return false, nil, nil
	}
	in := facts.intent
	if len(facts.row.joins) >= taskJoinLimit {
		return false, taskRefusal(ReasonCapped, "this task run has %d joins, which is the limit", taskJoinLimit), nil
	}
	if !runHoldsCheckpoint(facts, req) {
		return false, taskRefusal(ReasonNotReady, "the stored state of run %s does not hold this join yet", in.runID), nil
	}
	if err := addTaskJoin(ctx, tx, req, in, taskJoinEffective); err != nil {
		return false, nil, err
	}
	return true, nil, nil
}

// stopJoin decides the stop of a join on a live task run. It answers waits for a
// join that took effect, and the caller then stores the cancel. A join with no
// entry gets the entry stopped, so its late request never makes the task run a
// waited one. At the limit it writes nothing, because the limit refuses that
// request.
func stopJoin(ctx context.Context, tx pgx.Tx, req CrossTenantRequest, facts callerFacts) (waits, changed bool, err error) {
	switch {
	case facts.row.joinState(req.JoinID) == taskJoinEffective:
		return true, false, nil
	case facts.row.joinState(req.JoinID) == taskJoinStopped, len(facts.row.joins) >= taskJoinLimit:
		return false, false, nil
	}
	if err := addTaskJoin(ctx, tx, req, facts.intent, taskJoinStopped); err != nil {
		return false, false, err
	}
	return false, true, nil
}

// addTaskJoin adds one entry. An effective one sets waited, and nothing clears it.
// The caller holds the lock of the row and found no entry of the join.
func addTaskJoin(ctx context.Context, tx pgx.Tx, req CrossTenantRequest, intent *intentRow, state string) error {
	if _, err := tx.Exec(ctx, `
		UPDATE varroa.run_agent_tasks
		   SET joins = joins || jsonb_build_array(jsonb_build_object('join_id', $4::text, 'state', $5::text)),
		       waited = waited OR $5::text = '`+taskJoinEffective+`', updated_at = clock_timestamp()
		 WHERE run_id = $1 AND step_id = $2 AND attempt = $3
	`, intent.runID, req.StepID, req.Attempt, req.JoinID, state); err != nil {
		return fmt.Errorf("store a join of a task run: %w", err)
	}
	return nil
}
