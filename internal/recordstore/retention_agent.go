package recordstore

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// agentRetentionBatch caps the sessions one statement deletes.
const agentRetentionBatch = 1000

// agentRetentionRoundBudget caps the sessions the agent step deletes in
// one maintenance round.
const agentRetentionRoundBudget = 10000

// agentFinalStates lists the states that end a session. A waiting or
// running session is never deleted.
const agentFinalStates = "'completed','failed','cancelled','skipped','expired'"

// expiredAgentSessionsSQL locks one batch of final agent sessions. The optional
// cluster and tenant filters narrow the batch to one tenant.
//
// It leaves out a session whose reservation holds no session yet, because the
// delete finds a link row only by its session. The scan passes a reservation that
// another transaction holds, so the link can be missing here. The condition comes
// before the limit, so such sessions never fill a batch.
const expiredAgentSessionsSQL = `
SELECT s.id::text FROM varroa.agent_sessions s
WHERE state IN (` + agentFinalStates + `)
  AND COALESCE(ended_at, started_at) < $1
  AND NOT EXISTS (SELECT 1 FROM varroa.run_agent_tasks t
      WHERE t.session_id IS NULL AND ` + taskTriggerKeySQL + ` = s.context->'trigger'->>'key')
  %s
ORDER BY COALESCE(ended_at, started_at)
LIMIT $2
FOR UPDATE OF s SKIP LOCKED`

// copyTaskEndsSQL copies the end and the result of the sessions $1 to their link
// rows. It answers the rows that it changed, and it changes no row that already
// holds both.
//
// A result that is JSON null is a value and not SQL null, so it stays apart from
// a session with no result. The column takes the stored value with no limit: the
// 64 KiB of the result file do not bound its stored form.
var copyTaskEndsSQL = `
	UPDATE varroa.run_agent_tasks t
	   SET ` + taskCopySQL + `, result = COALESCE(t.result, f.result)
	  FROM (SELECT facts.*, (` + taskResultEventSQL("facts.id") + `) AS result
	          FROM (` + taskSessionFactsSQL + ` WHERE s.id = ANY($1::uuid[])) AS facts) AS f
	 WHERE t.session_id = f.id AND (t.ended_at IS NULL OR (t.result IS NULL AND f.result IS NOT NULL))` + taskOwnerColumns

// tenantFilterSQL narrows a batch to one tenant. Its placeholders are $3
// and $4.
const tenantFilterSQL = `AND cluster = $3 AND tenant = $4`

// deleteExpiredAgentSessions deletes final agent sessions past their
// window, with their events and approvals. The store-wide window applies
// to every session. A tenant window shorter than the store-wide window
// applies to that tenant's sessions only. It deletes at most budget
// sessions and returns the number it deleted.
//
// The link row of a session gets the end and the result of the task run in the
// transaction of the delete. runs publishes each changed row after the commit. It
// is nil while the agent tasks feature is off, and the copy then publishes nothing.
//
//nolint:unparam // the budget stays a parameter so the round bound is visible at the call site
func deleteExpiredAgentSessions(ctx context.Context, db maintTxDB, now time.Time, storeRuns time.Duration, budget int, runs *RunNotifier) (int, error) {
	if storeRuns <= 0 {
		return 0, nil
	}
	rows, err := db.Query(ctx, `SELECT cluster, tenant, policy FROM varroa.tenant_placements`)
	if err != nil {
		return 0, fmt.Errorf("select tenant agent windows: %w", err)
	}
	var tenants []tenantPolicyRow
	for rows.Next() {
		var row tenantPolicyRow
		var raw []byte
		if err := rows.Scan(&row.cluster, &row.tenant, &raw); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan tenant agent window: %w", err)
		}
		row.policy = decodeRetention(raw)
		if row.policy.Runs > 0 && row.policy.Runs < storeRuns {
			tenants = append(tenants, row)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("select tenant agent windows: %w", err)
	}
	rows.Close()

	total := 0
	storeSQL := fmt.Sprintf(expiredAgentSessionsSQL, "")
	n, err := deleteAgentBatches(ctx, db, storeSQL, now.Add(-storeRuns), nil, budget, runs)
	total += n
	if err != nil {
		return total, err
	}
	for _, t := range tenants {
		if total >= budget {
			break
		}
		tenantSQL := fmt.Sprintf(expiredAgentSessionsSQL, tenantFilterSQL)
		cutoff := now.Add(-t.policy.Runs)
		n, err := deleteAgentBatches(ctx, db, tenantSQL, cutoff, &[2]string{t.cluster, t.tenant}, budget-total, runs)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// deleteAgentBatches deletes the batches that sql selects until one batch holds
// fewer than agentRetentionBatch sessions or the budget is used.
func deleteAgentBatches(ctx context.Context, db maintTxDB, sql string, cutoff time.Time, tenant *[2]string, budget int, runs *RunNotifier) (int, error) {
	total := 0
	for total < budget {
		args := []any{cutoff, min(agentRetentionBatch, budget-total)}
		if tenant != nil {
			args = append(args, tenant[0], tenant[1])
		}
		n, changed, err := deleteAgentBatch(ctx, db, sql, args)
		if err != nil {
			return total, fmt.Errorf("delete expired agent sessions: %w", err)
		}
		notifyTaskRows(runs, changed)
		total += n
		if n < agentRetentionBatch {
			break
		}
	}
	return total, nil
}

// deleteAgentBatch deletes the sessions that sql selects, with their events and
// approvals. It answers their number and the link rows that it changed.
//
// The locks of the sessions come before the locks of the link rows, as in
// linkTaskSession. A link that holds its session makes sql leave that session out.
func deleteAgentBatch(ctx context.Context, db maintTxDB, sql string, args []any) (n int, changed []taskRowOwner, err error) {
	err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		sessions, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(sessions) == 0 {
			return err
		}
		if _, err := tx.Exec(ctx, `
			SELECT 1 FROM varroa.run_agent_tasks WHERE session_id = ANY($1::uuid[])
			ORDER BY run_id, step_id, attempt FOR UPDATE
		`, sessions); err != nil {
			return fmt.Errorf("lock the link rows: %w", err)
		}
		if changed, err = taskOwners(tx.Query(ctx, copyTaskEndsSQL, sessions)); err != nil {
			return err
		}
		for _, stmt := range []string{
			`DELETE FROM varroa.agent_session_events WHERE session_id = ANY($1::uuid[])`,
			`DELETE FROM varroa.agent_approvals WHERE session_id = ANY($1::uuid[])`,
			`DELETE FROM varroa.agent_sessions WHERE id = ANY($1::uuid[])`,
		} {
			if _, err := tx.Exec(ctx, stmt, sessions); err != nil {
				return err
			}
		}
		n = len(sessions)
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	return n, changed, nil
}
