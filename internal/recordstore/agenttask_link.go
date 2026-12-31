package recordstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
)

// taskRowKey is the primary key of a link row.
type taskRowKey struct {
	runID   uuid.UUID
	stepID  string
	attempt int
}

// taskRowOwner names the calling run of a link row. A notification needs these
// facts and no other.
type taskRowOwner struct {
	cluster string
	tenant  string
	jobPath string
	runID   uuid.UUID
}

// taskOwnerOf gives the owner of the link rows of a run.
func taskOwnerOf(intent *intentRow) taskRowOwner {
	return taskRowOwner{cluster: intent.cluster, tenant: intent.tenant, jobPath: intent.jobPath, runID: intent.runID}
}

// The reasons of a cancel request that no step sent.
const (
	// taskCancelLateStart is the reason for a session of a failed admission.
	taskCancelLateStart = "late_start"
	// taskCancelBuildEnded is the reason for a waited task run whose build has
	// ended for good.
	taskCancelBuildEnded = "build_ended"
)

// taskDB is the part of a pool, a pooled connection, and a transaction that the
// statements of the link rows use.
type taskDB interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// taskTriggerKeySQL is the trigger key of the link row t. It has the form of
// pipeapi.Key.
const taskTriggerKeySQL = `'pipeline:' || t.run_id::text || ':' || t.step_id || ':a' || t.attempt::text`

// taskPipelineSessionSQL matches a session s of a pipeline start. It is the
// predicate of the index agent_sessions_pipeline_key_idx, so a read by the key
// must carry it.
const taskPipelineSessionSQL = `s.context->'trigger'->>'key' LIKE 'pipeline:%'`

// taskSessionEndedSQL matches a session s with an end state.
const taskSessionEndedSQL = `s.state IN ('completed', 'failed', 'cancelled', 'skipped', 'expired')`

// taskSessionFactsSQL answers what a link row copies from its session. The link
// and the follow share it.
//
// The canceller is the one that won: the store writes cancelled_by only with the
// end of the session, and a denied approval holds the person or the build that
// denied it.
const taskSessionFactsSQL = `
	SELECT s.id, s.context->'trigger'->>'key' AS trigger_key,
	       COALESCE(s.context->'task'->>'namespace', '') AS task_namespace,
	       COALESCE(s.context->'task'->>'uid', '') AS task_uid,
	       s.state, s.skip_reason, s.exit_code, s.started_at,
	       NULLIF(s.context->'report'->>'pull_request_url', '') AS pull_request_url,
	       CASE WHEN ` + taskSessionEndedSQL + ` THEN COALESCE(s.ended_at, statement_timestamp()) END AS ended_at,
	       CASE WHEN ` + taskSessionEndedSQL + ` THEN (
	           SELECT NULLIF(e.payload->>'code', '') FROM varroa.agent_session_events e
	            WHERE e.session_id = s.id AND e.type = 'error' ORDER BY e.seq DESC LIMIT 1) END AS error_code,
	       CASE WHEN s.state = 'cancelled' THEN COALESCE(
	           NULLIF(s.context->'report'->>'cancelled_by', ''),
	           (SELECT NULLIF(a.resolved_by, '') FROM varroa.agent_approvals a
	             WHERE a.session_id = s.id AND a.state = 'denied'
	             ORDER BY a.resolved_at DESC NULLS LAST LIMIT 1)) END AS cancelled_by
	  FROM varroa.agent_sessions s`

// taskCopySQL sets the copy of the session facts f on a link row.
const taskCopySQL = `
	       state = f.state, skip_reason = f.skip_reason, exit_code = f.exit_code, error_code = f.error_code,
	       pull_request_url = f.pull_request_url, started_at = f.started_at, ended_at = COALESCE(t.ended_at, f.ended_at),
	       cancelled_by = f.cancelled_by, updated_at = clock_timestamp()`

// linkTaskSession links session to the row of key. It is the only writer of
// session_id, and each caller that finds a session uses it: the answer of an
// ask, a session notice, and the round. changed is false when the row is absent
// or holds a session, and when the session is not the one of key.
//
// A pending row becomes accepted, and it keeps its cancel request. A failed
// admission never changes. The build of such a row does not know the task run,
// so the same statement asks for its cancel in both wait modes.
//
// The lock of the session orders the link against the retention. Without it, the
// retention can delete the session before the row names it, and the row then never
// gets the result.
func linkTaskSession(ctx context.Context, tx pgx.Tx, key taskRowKey, session uuid.UUID) (changed bool, err error) {
	tag, err := tx.Exec(ctx, `
		UPDATE varroa.run_agent_tasks t
		   SET session_id = f.id, session_started_at = f.started_at,
		       task_namespace = f.task_namespace, task_uid = f.task_uid,
		       admission = CASE t.admission WHEN '`+taskAdmissionPending+`' THEN '`+taskAdmissionAccepted+`' ELSE t.admission END,
		       cancel_requested_at = CASE t.admission WHEN '`+taskAdmissionPending+`' THEN t.cancel_requested_at
		           ELSE COALESCE(t.cancel_requested_at, clock_timestamp()) END,
		       cancel_reason = CASE t.admission WHEN '`+taskAdmissionPending+`' THEN t.cancel_reason ELSE '`+taskCancelLateStart+`' END,
		       next_check_at = CASE t.admission WHEN '`+taskAdmissionPending+`' THEN t.next_check_at ELSE clock_timestamp() END,
		       `+taskCopySQL+`
		  FROM (`+taskSessionFactsSQL+` WHERE s.id = $4 FOR KEY SHARE OF s) AS f
		 WHERE t.run_id = $1 AND t.step_id = $2 AND t.attempt = $3
		   AND t.session_id IS NULL AND t.admission <> '`+taskAdmissionAccepted+`' AND f.trigger_key = $5
	`, key.runID, key.stepID, key.attempt, session, pipeapi.Key(key.runID.String(), key.stepID, key.attempt))
	if err != nil {
		return false, fmt.Errorf("link the session of a task run: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// followTaskSessionsSQL copies the state and the canceller of each session to its
// link row, until the row holds the end. It answers the rows that it changed.
//
// It reads a session with no lock, so two concurrent follows can leave an older
// live state on a row. The next pass of the round repairs that. An end is never
// replaced.
const followTaskSessionsSQL = `
	UPDATE varroa.run_agent_tasks t
	   SET ` + taskCopySQL + `
	  FROM (` + taskSessionFactsSQL + `) AS f
	 WHERE t.session_id = f.id AND t.ended_at IS NULL
	   AND (t.state, t.skip_reason, t.exit_code, t.error_code, t.pull_request_url, t.started_at, t.ended_at, t.cancelled_by)
	       IS DISTINCT FROM
	       (f.state, f.skip_reason, f.exit_code, f.error_code, f.pull_request_url, f.started_at, f.ended_at, f.cancelled_by)`

// taskOwnerColumns is the RETURNING list that taskOwners reads.
const taskOwnerColumns = ` RETURNING t.cluster, t.tenant, t.job_path, t.run_id`

// followTaskSessions follows the session of each live row.
func followTaskSessions(ctx context.Context, db taskDB) ([]taskRowOwner, error) {
	return taskOwners(db.Query(ctx, followTaskSessionsSQL+taskOwnerColumns))
}

// followTaskSession follows one session.
func followTaskSession(ctx context.Context, db taskDB, session uuid.UUID) ([]taskRowOwner, error) {
	return taskOwners(db.Query(ctx, followTaskSessionsSQL+` AND t.session_id = $1`+taskOwnerColumns, session))
}

// taskOwners reads the owners of the rows that a statement changed.
func taskOwners(rows pgx.Rows, err error) ([]taskRowOwner, error) {
	if err != nil {
		return nil, fmt.Errorf("change the link rows: %w", err)
	}
	owners, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (taskRowOwner, error) {
		var o taskRowOwner
		err := row.Scan(&o.cluster, &o.tenant, &o.jobPath, &o.runID)
		return o, err
	})
	if err != nil {
		return nil, fmt.Errorf("change the link rows: %w", err)
	}
	return owners, nil
}

// taskOrphan is a live session that a build started and that no link row names.
type taskOrphan struct {
	session uuid.UUID
	// key and the three facts after it come from the caller of the session.
	key       taskRowKey
	cluster   string
	tenant    string
	startMode string
}

// repairTaskOrphan gives a session its link row. With a row, it links. With no
// row and with a run, it writes the row again with the admission start_lost and
// then links, because only the row of a failed admission can go while its session
// lives. changed is nil when no row changed. runGone is true when the run does
// not exist, and it then writes nothing.
func repairTaskOrphan(ctx context.Context, tx pgx.Tx, o taskOrphan) (changed *taskRowOwner, runGone bool, err error) {
	owner := taskRowOwner{runID: o.key.runID}
	// The locks of the intent and of the run come before the row, as in each other
	// writer that inserts one. The lock of the run orders the insert against the
	// retention, so no row stays without its run.
	err = tx.QueryRow(ctx, `
		SELECT i.cluster, i.tenant, i.job_path
		  FROM varroa.run_intents i
		  JOIN varroa.runs r ON r.run_id = i.run_id AND r.created_at = i.created_at
		 WHERE i.run_id = $1 AND i.cluster = $2 AND i.tenant = $3
		   FOR SHARE OF i, r
	`, o.key.runID, o.cluster, o.tenant).Scan(&owner.cluster, &owner.tenant, &owner.jobPath)
	exists := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, fmt.Errorf("read the run of a session with no link row: %w", err)
	}
	if exists {
		if _, err := tx.Exec(ctx, `
			INSERT INTO varroa.run_agent_tasks (
				run_id, run_created_at, step_id, attempt, cluster, tenant, job_path,
				task_tenant, task_name, task_tenant_uid, admission, start_mode, waited, created_at, updated_at)
			SELECT i.run_id, i.created_at, $2, $3, i.cluster, i.tenant, i.job_path,
			       COALESCE(s.context->>'tenant', s.tenant), COALESCE(s.context->'task'->>'name', ''),
			       COALESCE(s.context->>'tenantUID', ''), '`+taskAdmissionStartLost+`', $4,
			       $4 = '`+taskStartModeWaited+`', clock_timestamp(), clock_timestamp()
			  FROM varroa.run_intents i, varroa.agent_sessions s
			 WHERE i.run_id = $1 AND s.id = $5
			ON CONFLICT DO NOTHING
		`, o.key.runID, o.key.stepID, o.key.attempt, o.startMode, o.session); err != nil {
			return nil, false, fmt.Errorf("write the link row of a session again: %w", err)
		}
	}
	linked, err := linkTaskSession(ctx, tx, o.key, o.session)
	if err != nil {
		return nil, false, err
	}
	if !linked && exists {
		return nil, false, nil
	}
	if !exists {
		// The caller of the session can name another tenant than the run. The row
		// then names the owner itself.
		err := tx.QueryRow(ctx, `
			SELECT cluster, tenant, job_path FROM varroa.run_agent_tasks
			 WHERE run_id = $1 AND step_id = $2 AND attempt = $3
		`, o.key.runID, o.key.stepID, o.key.attempt).Scan(&owner.cluster, &owner.tenant, &owner.jobPath)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, true, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("read the owner of a link row: %w", err)
		}
	}
	if !linked {
		return nil, false, nil
	}
	return &owner, false, nil
}
