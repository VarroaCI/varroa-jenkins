package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/varroaci/varroa-jenkins/internal/agent"
)

// taskRow is the locked part of the row of one agent task run.
type taskRow struct {
	state agent.SessionState
	owner string
	exit  *int
	// value is the value of the context key that the caller asked for.
	value any
}

func (r taskRow) running() error {
	return Guard{States: []agent.SessionState{agent.StateRunning}}.check(r.state, r.owner)
}

// lockTask locks the row of one agent task run and reads one key of its context.
func lockTask(ctx context.Context, tx pgx.Tx, id uuid.UUID, key string) (taskRow, error) {
	var out taskRow
	var state string
	var raw []byte
	err := tx.QueryRow(ctx, `
		SELECT state, COALESCE(lease_owner, ''), exit_code, context->$2::text
		FROM varroa.agent_sessions WHERE id = $1 AND kind = 'agent_task' FOR UPDATE`, id, key,
	).Scan(&state, &out.owner, &out.exit, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, fmt.Errorf("%w: agent task run %s", ErrNotFound, id)
	}
	if err != nil {
		return out, fmt.Errorf("lock agent task run: %w", err)
	}
	out.state = agent.SessionState(state)
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out.value); err != nil {
			return out, fmt.Errorf("decode run context: %w", err)
		}
	}
	return out, nil
}

// putTaskKey writes one key of the context of a locked run.
func putTaskKey(ctx context.Context, tx pgx.Tx, id uuid.UUID, key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("%w: context value: %w", ErrInvalid, err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE varroa.agent_sessions SET context = jsonb_set(context, ARRAY[$2::text], $3::jsonb, true)
		WHERE id = $1`, id, key, string(raw)); err != nil {
		return fmt.Errorf("write run context: %w", err)
	}
	return nil
}

// inTask runs fn in one transaction under the row lock of a run.
func (p *Postgres) inTask(ctx context.Context, id uuid.UUID, key string, fn func(tx pgx.Tx, row taskRow) error) error {
	if err := p.requireSchema(ctx); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		row, err := lockTask(ctx, tx, id, key)
		if err != nil {
			return err
		}
		return fn(tx, row)
	})
}

// Report records the time of a report of the sandbox.
func (p *Postgres) Report(ctx context.Context, id uuid.UUID, at time.Time) error {
	return p.inTask(ctx, id, agent.CtxReport, func(tx pgx.Tx, row taskRow) error {
		if err := row.running(); err != nil || row.exit != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE varroa.agent_sessions SET reported_at = $2 WHERE id = $1`, id, at.UTC()); err != nil {
			return fmt.Errorf("record report: %w", err)
		}
		return nil
	})
}

// SetExitCode records the exit code of the command of a running run one time.
func (p *Postgres) SetExitCode(ctx context.Context, id uuid.UUID, code int, at time.Time) (bool, error) {
	set := false
	err := p.inTask(ctx, id, agent.CtxReport, func(tx pgx.Tx, row taskRow) error {
		if row.state != agent.StateRunning || row.exit != nil {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE varroa.agent_sessions SET exit_code = $2, reported_at = $3 WHERE id = $1`, id, code, at.UTC()); err != nil {
			return fmt.Errorf("record exit code: %w", err)
		}
		set = true
		return nil
	})
	return set && err == nil, err
}

// AppendOutput stores one output chunk of a running run.
func (p *Postgres) AppendOutput(ctx context.Context, id uuid.UUID, seq int64, stream, text string, limit OutputLimit) (bool, bool, error) {
	written, cut := false, false
	err := p.inTask(ctx, id, agent.CtxReport, func(tx pgx.Tx, row taskRow) error {
		if err := row.running(); err != nil {
			return err
		}
		report, ev, isCut, err := addOutput(row.value, seq, stream, text, limit)
		if err != nil {
			return err
		}
		cut = isCut
		if ev == nil {
			return nil
		}
		if err := putTaskKey(ctx, tx, id, agent.CtxReport, report); err != nil {
			return err
		}
		written = true
		_, err = appendEvents(ctx, tx, id, []agent.EventInput{*ev}, p.now())
		return err
	})
	if err != nil {
		return false, false, err
	}
	return written, cut, nil
}

// SetTaskContext sets one value of the context of a run.
func (p *Postgres) SetTaskContext(ctx context.Context, id uuid.UUID, path []string, value any) error {
	if err := p.requireSchema(ctx); err != nil {
		return err
	}
	if len(path) == 0 {
		return fmt.Errorf("%w: the context path is empty", ErrInvalid)
	}
	v, err := jsonValue(value)
	if err != nil {
		return err
	}
	return p.inTask(ctx, id, path[0], func(tx pgx.Tx, row taskRow) error {
		return putTaskKey(ctx, tx, id, path[0], setPath(row.value, path[1:], v))
	})
}

// MarkOnce sets one mark of the report of a running run.
func (p *Postgres) MarkOnce(ctx context.Context, id uuid.UUID, key string, events ...agent.EventInput) (bool, error) {
	evs, err := normalizeEvents(events)
	if err != nil {
		return false, err
	}
	first := false
	err = p.inTask(ctx, id, agent.CtxReport, func(tx pgx.Tx, row taskRow) error {
		if err := row.running(); err != nil {
			return err
		}
		report, ok := markReport(row.value, key)
		if !ok {
			return nil
		}
		if err := putTaskKey(ctx, tx, id, agent.CtxReport, report); err != nil {
			return err
		}
		first = true
		_, err := appendEvents(ctx, tx, id, evs, p.now())
		return err
	})
	return first && err == nil, err
}

// TakeOutputSlot takes one slot of a limited output of a running run.
func (p *Postgres) TakeOutputSlot(ctx context.Context, id uuid.UUID, output string, limit int64) (bool, error) {
	taken := false
	err := p.inTask(ctx, id, agent.CtxReport, func(tx pgx.Tx, row taskRow) error {
		if err := row.running(); err != nil {
			return err
		}
		report, ok := changeSlot(row.value, output, 1, limit)
		if !ok {
			return nil
		}
		taken = true
		return putTaskKey(ctx, tx, id, agent.CtxReport, report)
	})
	return taken && err == nil, err
}

// ReturnOutputSlot gives back one slot of a limited output.
func (p *Postgres) ReturnOutputSlot(ctx context.Context, id uuid.UUID, output string) error {
	return p.inTask(ctx, id, agent.CtxReport, func(tx pgx.Tx, row taskRow) error {
		report, ok := changeSlot(row.value, output, -1, math.MaxInt64)
		if !ok {
			return nil
		}
		return putTaskKey(ctx, tx, id, agent.CtxReport, report)
	})
}

// SessionByPipelineKeyTx reads the session of one key of a pipeline start, with no time
// window. The LIKE condition selects the unique index of these keys. Another key answers
// ErrNotFound.
func (p *Postgres) SessionByPipelineKeyTx(ctx context.Context, tx pgx.Tx, key string) (agent.Session, error) {
	return pipelineKeySession(tx.QueryRow(ctx, pipelineKeySQL, key))
}

// SessionByPipelineKey is SessionByPipelineKeyTx with no transaction.
func (p *Postgres) SessionByPipelineKey(ctx context.Context, key string) (agent.Session, error) {
	return pipelineKeySession(p.pool.QueryRow(ctx, pipelineKeySQL, key))
}

func pipelineKeySession(row pgx.Row) (agent.Session, error) {
	s, err := scanSession(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return agent.Session{}, ErrNotFound
	}
	if err != nil {
		return agent.Session{}, fmt.Errorf("read the session of a trigger key: %w", err)
	}
	return s, nil
}

const pipelineKeySQL = `SELECT ` + sessionCols + ` FROM varroa.agent_sessions
	WHERE context->'trigger'->>'key' = $1 AND context->'trigger'->>'key' LIKE 'pipeline:%'`

// WaitingTaskRuns returns the runs that wait for an approval, oldest first.
func (p *Postgres) WaitingTaskRuns(ctx context.Context, limit int) ([]agent.Session, error) {
	return p.taskRuns(ctx, `state = 'waiting_approval'`, limit)
}

// TaskRuns returns the runs that the replica of q can act on, oldest first.
func (p *Postgres) TaskRuns(ctx context.Context, q TaskRunQuery) ([]agent.Session, error) {
	return p.taskRuns(ctx, `(
		(state = 'running' AND (lease_owner IS NULL OR lease_owner = $2 OR lease_expires_at IS NULL OR lease_expires_at < $3))
		OR (state NOT IN ('running', 'waiting_approval', 'skipped') AND ended_at >= $4
		    AND context->'report'->>'stopped' IS DISTINCT FROM 'true'))`,
		q.Limit, q.Owner, q.Now.UTC(), q.Now.UTC().Add(-StopWindow))
}

// taskRuns reads the runs that match cond. The arguments of cond start at $2.
func (p *Postgres) taskRuns(ctx context.Context, cond string, limit int, args ...any) ([]agent.Session, error) {
	if err := p.requireSchema(ctx); err != nil {
		return nil, err
	}
	args = append([]any{clampLimit(limit, taskRunsLimit, taskRunsLimit)}, args...)
	rows, err := p.pool.Query(ctx, `
		SELECT `+sessionCols+` FROM varroa.agent_sessions
		WHERE kind = 'agent_task' AND `+cond+`
		ORDER BY started_at, id LIMIT $1`, args...)
	if err != nil {
		return nil, fmt.Errorf("list agent task runs: %w", err)
	}
	defer rows.Close()
	var out []agent.Session
	for rows.Next() {
		s, err := scanSession(rows)
		if err != nil {
			return nil, fmt.Errorf("scan agent task run: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list agent task runs: %w", err)
	}
	return out, nil
}

// TakeExpiredLease takes or renews the lease of a running run in one statement.
func (p *Postgres) TakeExpiredLease(ctx context.Context, id uuid.UUID, owner string, now, until time.Time) (bool, error) {
	if err := p.requireSchema(ctx); err != nil {
		return false, err
	}
	tag, err := p.pool.Exec(ctx, `
		UPDATE varroa.agent_sessions SET lease_owner = $2, lease_expires_at = $4
		WHERE id = $1 AND kind = 'agent_task' AND state = 'running'
		  AND (lease_owner IS NULL OR lease_owner = $2 OR lease_expires_at IS NULL OR lease_expires_at < $3)`,
		id, owner, now.UTC(), until.UTC())
	if err != nil {
		return false, fmt.Errorf("take run lease: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// MarkTaskStarted records the start of the sandbox of a run.
func (p *Postgres) MarkTaskStarted(ctx context.Context, id uuid.UUID, owner, baseCommit string) (bool, bool, error) {
	marked, ended := false, false
	err := p.inTask(ctx, id, agent.CtxReport, func(tx pgx.Tx, row taskRow) error {
		if row.state != agent.StateRunning {
			ended = true
			return nil
		}
		if row.owner != owner {
			return nil
		}
		now := p.now()
		report, ev, err := startedReport(row.value, now)
		if err != nil {
			return err
		}
		if err := putTaskKey(ctx, tx, id, agent.CtxReport, report); err != nil {
			return err
		}
		if baseCommit != "" {
			if err := putTaskKey(ctx, tx, id, agent.CtxBaseCommit, baseCommit); err != nil {
				return err
			}
		}
		marked = true
		_, err = appendEvents(ctx, tx, id, []agent.EventInput{ev}, now)
		return err
	})
	if err != nil {
		return false, false, err
	}
	return marked, ended, nil
}

// ClaimApproval claims a pending approval of a run in one statement. The lock of
// the session row orders it with ExpireDue and ResolveApproval.
func (p *Postgres) ClaimApproval(ctx context.Context, id uuid.UUID, now time.Time) (bool, error) {
	if err := p.requireSchema(ctx); err != nil {
		return false, err
	}
	now = claimTime(now)
	tag, err := p.pool.Exec(ctx, `
		WITH run AS (
			SELECT s.id FROM varroa.agent_sessions s
			WHERE s.id = (SELECT session_id FROM varroa.agent_approvals WHERE id = $1)
			  AND s.kind = 'agent_task' AND s.state = 'waiting_approval'
			FOR UPDATE)
		UPDATE varroa.agent_approvals a SET claimed_at = $2 FROM run
		WHERE a.id = $1 AND a.session_id = run.id AND a.state = 'pending' AND a.expires_at > $2
		  AND (a.claimed_at IS NULL OR a.claimed_at <= $3)`, id, now, now.Add(-ClaimFor))
	if err != nil {
		return false, fmt.Errorf("claim approval: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// ClearClaim removes the claim that was taken at the time at.
func (p *Postgres) ClearClaim(ctx context.Context, id uuid.UUID, at time.Time) error {
	if err := p.requireSchema(ctx); err != nil {
		return err
	}
	if _, err := p.pool.Exec(ctx, `
		UPDATE varroa.agent_approvals SET claimed_at = NULL
		WHERE id = $1 AND state = 'pending' AND claimed_at = $2`, id, claimTime(at)); err != nil {
		return fmt.Errorf("clear claim: %w", err)
	}
	return nil
}

// CreateTaskApproval parks a running run on one approval.
func (p *Postgres) CreateTaskApproval(ctx context.Context, id uuid.UUID, a agent.Approval, requested agent.EventInput) (TaskOutcome, error) {
	if err := p.requireSchema(ctx); err != nil {
		return "", err
	}
	if err := validateApproval(a); err != nil {
		return "", err
	}
	evs, err := normalizeEvents([]agent.EventInput{requested})
	if err != nil {
		return "", err
	}
	outcome := TaskNotRunning
	err = p.inTask(ctx, id, agent.CtxReport, func(tx pgx.Tx, row taskRow) error {
		if row.state != agent.StateRunning {
			return nil
		}
		now := p.now()
		if reportFlag(row.value, agent.ReportCancelRequested) {
			outcome = TaskCancelled
			return cancelTask(ctx, tx, id, applyCancel(row.value), now)
		}
		at := a.RequestedAt
		if at.IsZero() {
			at = now
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO varroa.agent_approvals (id, session_id, call_id, tool, arguments, target_kind,
			  target_ref, state, requested_at, expires_at)
			VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, 'pending', $8, $9)`,
			a.ID, id, a.CallID, a.Tool, string(nonEmptyJSON(a.Arguments)), string(a.TargetKind), a.TargetRef, at, a.ExpiresAt,
		); err != nil {
			return fmt.Errorf("insert approval: %w", err)
		}
		if err := update(ctx, tx, `
			UPDATE varroa.agent_sessions SET state = 'waiting_approval', lease_owner = NULL, lease_expires_at = NULL
			WHERE id = $1`, id); err != nil {
			return err
		}
		outcome = TaskApprovalCreated
		_, err := appendEvents(ctx, tx, id, evs, now)
		return err
	})
	if err != nil {
		return "", err
	}
	return outcome, nil
}

// cancelTask ends a locked running run as cancelled and writes its report in the same
// statement.
func cancelTask(ctx context.Context, tx pgx.Tx, id uuid.UUID, report any, now time.Time) error {
	raw, err := json.Marshal(report)
	if err != nil {
		return fmt.Errorf("%w: report: %w", ErrInvalid, err)
	}
	if err := update(ctx, tx, `
		UPDATE varroa.agent_sessions SET state = 'cancelled', ended_at = $2, lease_owner = NULL, lease_expires_at = NULL,
		  context = CASE WHEN $4::jsonb = 'null'::jsonb THEN context ELSE jsonb_set(context, ARRAY[$3::text], $4::jsonb, true) END
		WHERE id = $1`, id, now, agent.CtxReport, string(raw)); err != nil {
		return err
	}
	_, err = appendEvents(ctx, tx, id, []agent.EventInput{doneEnd(agent.StateCancelled)}, now)
	return err
}

// BeginPush records the start of the push of a running run.
func (p *Postgres) BeginPush(ctx context.Context, id uuid.UUID) (bool, error) {
	began := false
	err := p.inTask(ctx, id, agent.CtxReport, func(tx pgx.Tx, row taskRow) error {
		if row.state != agent.StateRunning {
			return nil
		}
		began = true
		return putTaskKey(ctx, tx, id, agent.CtxReport, setPath(row.value, []string{agent.ReportPushing}, true))
	})
	return began && err == nil, err
}

// CancelTaskRun ends a running run, or records the request during a push.
func (p *Postgres) CancelTaskRun(ctx context.Context, id uuid.UUID, by string, at time.Time) (TaskOutcome, error) {
	outcome := TaskNotRunning
	err := p.inTask(ctx, id, agent.CtxReport, func(tx pgx.Tx, row taskRow) error {
		switch {
		case row.state != agent.StateRunning:
			return nil
		case reportFlag(row.value, agent.ReportPushing):
			outcome = TaskCancelDeferred
			return putTaskKey(ctx, tx, id, agent.CtxReport, requestCancel(row.value, by))
		}
		outcome = TaskCancelled
		return cancelTask(ctx, tx, id, cancelledBy(row.value, by), at.UTC())
	})
	if err != nil {
		return "", err
	}
	return outcome, nil
}

// UpdateConflict turns an update that git cannot merge into a run with a sandbox.
func (p *Postgres) UpdateConflict(ctx context.Context, id uuid.UUID, at time.Time) (TaskOutcome, error) {
	outcome := TaskNotRunning
	err := p.inTask(ctx, id, agent.CtxReport, func(tx pgx.Tx, row taskRow) error {
		if row.state != agent.StateRunning {
			return nil
		}
		if reportFlag(row.value, agent.ReportCancelRequested) {
			outcome = TaskCancelled
			return cancelTask(ctx, tx, id, applyCancel(row.value), at.UTC())
		}
		outcome = TaskConflict
		if err := putTaskKey(ctx, tx, id, agent.CtxCause, agent.CauseConflict); err != nil {
			return err
		}
		return putTaskKey(ctx, tx, id, agent.CtxReport, setPath(row.value, []string{agent.ReportPushing}, false))
	})
	if err != nil {
		return "", err
	}
	return outcome, nil
}

const (
	pullRequestRowSelect = `
	SELECT id, state, started_at, COALESCE(context->'task'->>'uid', ''), COALESCE(context->>'tenantUID', ''), context->'pull_request'
	FROM varroa.agent_sessions
	WHERE principal = $1 AND pull_request IS NOT NULL AND state <> 'skipped'
	  AND context->'pull_request' IS NOT NULL`
	pullRequestRowNewest = ` ORDER BY started_at DESC, id DESC LIMIT 1`
	pullRequestRowSQL    = pullRequestRowSelect + ` AND pull_request = $2` + pullRequestRowNewest
	branchRowSQL         = pullRequestRowSelect + ` AND context->'pull_request'->>'branch' = $2` + pullRequestRowNewest
)

// PullRequestRowOfBranch reads the row that holds the record of a branch. Only the agent
// runner calls it, so it is no method of Store.
func (p *Postgres) PullRequestRowOfBranch(ctx context.Context, principal, branch string) (PullRequestRow, error) {
	return scanPullRequestRow(p.pool.QueryRow(ctx, branchRowSQL, principal, branch))
}

// PullRequestRowOfBranchTx is PullRequestRowOfBranch under the row lock.
func (p *Postgres) PullRequestRowOfBranchTx(ctx context.Context, tx pgx.Tx, principal, branch string) (PullRequestRow, error) {
	return scanPullRequestRow(tx.QueryRow(ctx, branchRowSQL+" FOR UPDATE", principal, branch))
}

// pullRequestsOfBaseMax bounds the conflict checks of one push for one task.
const pullRequestsOfBaseMax = 20

// PullRequestsOfBase reads the newest record of each pull request with the target branch.
func (p *Postgres) PullRequestsOfBase(ctx context.Context, principal, taskUID, tenantUID, base string) ([]agent.PullRequest, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT record FROM (
			SELECT DISTINCT ON (pull_request) pull_request AS number, context->'pull_request' AS record
			FROM varroa.agent_sessions
			WHERE principal = $1 AND pull_request IS NOT NULL AND state <> 'skipped'
			  AND context->'pull_request' IS NOT NULL
			  AND context->'task'->>'uid' = $2 AND context->>'tenantUID' = $3
			ORDER BY pull_request, started_at DESC, id DESC
		) r
		WHERE record->>'base' = $4
		ORDER BY number DESC
		LIMIT $5`, principal, taskUID, tenantUID, base, pullRequestsOfBaseMax)
	if err != nil {
		return nil, fmt.Errorf("list the pull requests of a branch: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (agent.PullRequest, error) {
		var raw []byte
		var rec agent.PullRequest
		if err := row.Scan(&raw); err != nil {
			return rec, err
		}
		return rec, json.Unmarshal(raw, &rec)
	})
	if err != nil {
		return nil, fmt.Errorf("list the pull requests of a branch: %w", err)
	}
	return out, nil
}

// WaitsForPerson reports whether the round limit stopped an automatic follow-up after row.
func (p *Postgres) WaitsForPerson(ctx context.Context, principal string, number int, row PullRequestRow) (bool, error) {
	var waits bool
	err := p.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM varroa.agent_sessions
			WHERE principal = $1 AND pull_request = $2 AND state = 'skipped'
			  AND skip_reason = 'follow_up_limit' AND (started_at, id) > ($3, $4))`,
		principal, number, row.StartedAt, row.ID).Scan(&waits)
	if err != nil {
		return false, fmt.Errorf("read the round limit: %w", err)
	}
	return waits, nil
}

// PullRequestRow reads the row that holds the record of a pull request.
func (p *Postgres) PullRequestRow(ctx context.Context, principal string, number int) (PullRequestRow, error) {
	return scanPullRequestRow(p.pool.QueryRow(ctx, pullRequestRowSQL, principal, number))
}

// PullRequestRowTx is PullRequestRow under the row lock.
func (p *Postgres) PullRequestRowTx(ctx context.Context, tx pgx.Tx, principal string, number int) (PullRequestRow, error) {
	return scanPullRequestRow(tx.QueryRow(ctx, pullRequestRowSQL+" FOR UPDATE", principal, number))
}

func scanPullRequestRow(row pgx.Row) (PullRequestRow, error) {
	var out PullRequestRow
	var raw []byte
	err := row.Scan(&out.ID, &out.State, &out.StartedAt, &out.TaskUID, &out.TenantUID, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrNotFound
	}
	if err != nil {
		return out, fmt.Errorf("read the pull request row: %w", err)
	}
	if err := json.Unmarshal(raw, &out.Record); err != nil {
		return out, fmt.Errorf("decode the pull request row %s: %w", out.ID, err)
	}
	return out, nil
}

// SetPullRequest writes the record of the pull request of a run in any state.
func (p *Postgres) SetPullRequest(ctx context.Context, id uuid.UUID, rec agent.PullRequest) error {
	return p.inTask(ctx, id, agent.CtxReport, func(tx pgx.Tx, row taskRow) error {
		if err := putTaskKey(ctx, tx, id, agent.CtxPullRequest, rec); err != nil {
			return err
		}
		if err := putTaskKey(ctx, tx, id, agent.CtxReport, setPath(row.value, []string{agent.ReportPullRequestURL}, rec.URL)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE varroa.agent_sessions SET pull_request = $2 WHERE id = $1`, id, rec.Number); err != nil {
			return fmt.Errorf("write pull request number: %w", err)
		}
		return nil
	})
}
