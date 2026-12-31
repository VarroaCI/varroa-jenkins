package recordstore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// taskLinkLockKey is the pg_try_advisory_lock key of the task link round. The
	// migrations, the maintenance round, and the backstop round hold the three
	// keys before it.
	taskLinkLockKey = 8271340192837468
	// TaskLinkInterval is the time between two rounds.
	TaskLinkInterval = 30 * time.Second
	// taskScanLimit is the most rows that one statement of the scan reads.
	taskScanLimit = 500
	// taskFailedScanAge is the time after the deadline at which one more scan
	// proves that a failed row has no session.
	taskFailedScanAge = time.Hour
)

// TaskLinkConfig holds what the task link round needs. It has no bus connection,
// because the round sends no request.
type TaskLinkConfig struct {
	// ConfirmedGoneGrace is the age at which the confirmation of a gone pod
	// counts. Zero is DefaultConfirmedGoneGrace.
	ConfirmedGoneGrace time.Duration
	// Runs publishes the task notifications. A nil value publishes nothing.
	Runs *RunNotifier
	// Cancels gets a nudge after each pass, and each session whose run is gone. It
	// can be nil.
	Cancels *TaskCancelWorker
	// Logger is slog.Default when it is nil.
	Logger *slog.Logger

	// scanLimit replaces taskScanLimit in a test.
	scanLimit int
}

func (cfg TaskLinkConfig) logger() *slog.Logger {
	if cfg.Logger != nil {
		return cfg.Logger
	}
	return slog.Default()
}

func (cfg TaskLinkConfig) grace() time.Duration {
	if cfg.ConfirmedGoneGrace > 0 {
		return cfg.ConfirmedGoneGrace
	}
	return DefaultConfirmedGoneGrace
}

func (cfg TaskLinkConfig) limit() int {
	if cfg.scanLimit > 0 {
		return cfg.scanLimit
	}
	return taskScanLimit
}

// RunTaskLinkScheduler runs a round now and at each TaskLinkInterval until ctx
// ends.
func RunTaskLinkScheduler(ctx context.Context, pool *pgxpool.Pool, cfg TaskLinkConfig) {
	ticker := time.NewTicker(TaskLinkInterval)
	defer ticker.Stop()
	for {
		if err := RunTaskLinkRound(ctx, pool, cfg); err != nil && ctx.Err() == nil {
			cfg.logger().Error("agent task link round failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// taskLinkPass is one pass of the round on one connection.
type taskLinkPass struct {
	conn    *pgxpool.Conn
	cfg     TaskLinkConfig
	changed []taskRowOwner
	// gone holds the live sessions whose run does not exist.
	gone []taskOrphan
}

// RunTaskLinkRound repairs the link rows: it finds lost sessions, copies the state
// of each task run, and asks for the cancel of each task run whose build has ended
// for good. It does nothing when another replica holds the lock of the round.
//
// The round holds the lock only for database statements. After the unlock it
// publishes the notifications and gives work to the cancel worker.
func RunTaskLinkRound(ctx context.Context, pool *pgxpool.Pool, cfg TaskLinkConfig) error {
	pass := &taskLinkPass{cfg: cfg}
	ran, err := pass.runLocked(ctx, pool)
	if !ran {
		return err
	}
	// The rows of a step that committed stay changed also when a later step failed.
	notifyTaskRows(cfg.Runs, pass.changed)
	if cfg.Cancels != nil {
		for _, orphan := range pass.gone {
			cfg.Cancels.cancelOrphan(orphan)
		}
		cfg.Cancels.Nudge()
	}
	return err
}

// runLocked runs the steps under the lock. ran is false when another replica
// holds it.
func (p *taskLinkPass) runLocked(ctx context.Context, pool *pgxpool.Pool) (ran bool, err error) {
	p.conn, err = pool.Acquire(ctx)
	if err != nil {
		return false, fmt.Errorf("acquire the connection of the task link round: %w", err)
	}
	defer p.conn.Release()
	if err := p.conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", taskLinkLockKey).Scan(&ran); err != nil {
		return false, fmt.Errorf("try the lock of the task link round: %w", err)
	}
	if !ran {
		return false, nil
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), taskStoreTimeout)
		defer cancel()
		if _, unlockErr := p.conn.Exec(unlockCtx, "SELECT pg_advisory_unlock($1)", taskLinkLockKey); unlockErr != nil {
			// The lock belongs to the connection, so its end frees the lock.
			_ = p.conn.Conn().Close(unlockCtx)
		}
	}()

	// A fault of one step does not stop the next one: the cancel of an ended
	// build must not wait for the repair of a scan.
	for _, step := range []func(context.Context) error{p.scanKeys, p.repairOrphans, p.loseStarts, p.follow, p.cancelEnded} {
		err = errors.Join(err, step(ctx))
	}
	return true, err
}

// taskSessionOfKeySQL is the session with the trigger key of the link row t, or
// null.
const taskSessionOfKeySQL = `(SELECT s.id FROM varroa.agent_sessions s
	WHERE ` + taskPipelineSessionSQL + ` AND s.context->'trigger'->>'key' = ` + taskTriggerKeySQL + `)`

// scanKeys looks for the session of each row that has none, by its trigger key.
// A fault of one row does not stop the scan of the others.
//
// It leaves out a failed row after the scan that proves that no session exists.
// statement_timestamp is never later than the snapshot of the statement, so
// key_scanned_at never claims a read that did not happen. A row whose session is
// found gets the time only in the transaction that links it. So a link that fails
// on the last scan leaves the row for the next pass.
func (p *taskLinkPass) scanKeys(ctx context.Context) error {
	type found struct {
		key     taskRowKey
		owner   taskRowOwner
		session *uuid.UUID
	}
	var (
		last taskRowKey
		errs error
	)
	for {
		rows, err := p.conn.Query(ctx, `
			WITH due AS (
				SELECT run_id, step_id, attempt FROM varroa.run_agent_tasks
				 WHERE session_id IS NULL AND (run_id, step_id, attempt) > ($1::uuid, $2::text, $3::int)
				   AND (admission = '`+taskAdmissionPending+`'
				        OR (admission <> '`+taskAdmissionAccepted+`'
				            AND (key_scanned_at IS NULL
				                 OR key_scanned_at <= COALESCE(ask_deadline, created_at) + $5::bigint * interval '1 millisecond')))
				 ORDER BY run_id, step_id, attempt
				 LIMIT $4
				   FOR UPDATE SKIP LOCKED),
			scanned AS (
				UPDATE varroa.run_agent_tasks t SET key_scanned_at =
				       CASE WHEN `+taskSessionOfKeySQL+` IS NULL THEN statement_timestamp() ELSE t.key_scanned_at END
				  FROM due
				 WHERE t.run_id = due.run_id AND t.step_id = due.step_id AND t.attempt = due.attempt
				RETURNING t.run_id, t.step_id, t.attempt, t.cluster, t.tenant, t.job_path,
				          `+taskSessionOfKeySQL+` AS session_id)
			SELECT * FROM scanned ORDER BY run_id, step_id, attempt
		`, last.runID, last.stepID, last.attempt, p.cfg.limit(), taskFailedScanAge.Milliseconds())
		if err != nil {
			return fmt.Errorf("scan for the sessions of the link rows: %w", err)
		}
		page, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (found, error) {
			var f found
			err := row.Scan(&f.key.runID, &f.key.stepID, &f.key.attempt,
				&f.owner.cluster, &f.owner.tenant, &f.owner.jobPath, &f.session)
			f.owner.runID = f.key.runID
			return f, err
		})
		if err != nil {
			return fmt.Errorf("scan for the sessions of the link rows: %w", err)
		}
		for _, f := range page {
			last = f.key
			if f.session == nil {
				continue
			}
			changed := false
			err := inTaskTx(ctx, p.conn, pgx.TxOptions{}, func(tx pgx.Tx) (_ bool, err error) {
				if changed, err = linkTaskSession(ctx, tx, f.key, *f.session); err != nil || !changed {
					return false, err
				}
				_, err = tx.Exec(ctx, `
					UPDATE varroa.run_agent_tasks SET key_scanned_at = clock_timestamp()
					 WHERE run_id = $1 AND step_id = $2 AND attempt = $3
				`, f.key.runID, f.key.stepID, f.key.attempt)
				return true, err
			})
			errs = errors.Join(errs, err)
			if err == nil && changed {
				p.changed = append(p.changed, f.owner)
			}
		}
		if len(page) < p.cfg.limit() || ctx.Err() != nil {
			return errs
		}
	}
}

// taskOrphanSQL reads the live sessions of builds that no link row names, after
// the trigger key $1. The predicate of the partial index bounds the read.
const taskOrphanSQL = `
	SELECT s.id, s.context->'trigger'->>'key', s.context->'caller'
	  FROM varroa.agent_sessions s
	 WHERE ` + taskPipelineSessionSQL + ` AND s.context->'trigger'->>'key' > $1
	   AND NOT ` + taskSessionEndedSQL + `
	   AND NOT EXISTS (SELECT 1 FROM varroa.run_agent_tasks t WHERE t.session_id = s.id)
	 ORDER BY s.context->'trigger'->>'key'
	 LIMIT $2`

// repairOrphans gives each live session of a build its link row. It keeps a
// session whose run is gone for the cancel worker.
func (p *taskLinkPass) repairOrphans(ctx context.Context) error {
	type session struct {
		id     uuid.UUID
		key    string
		caller []byte
	}
	last := ""
	var errs error
	for {
		rows, err := p.conn.Query(ctx, taskOrphanSQL, last, p.cfg.limit())
		if err != nil {
			return fmt.Errorf("read the sessions with no link row: %w", err)
		}
		page, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (session, error) {
			var s session
			return s, row.Scan(&s.id, &s.key, &s.caller)
		})
		if err != nil {
			return fmt.Errorf("read the sessions with no link row: %w", err)
		}
		for _, s := range page {
			last = s.key
			orphan, ok := parseTaskOrphan(s.id, s.caller)
			if !ok {
				p.cfg.logger().Warn("agent task link round: the caller of a session is not readable", "sessionID", s.id)
				continue
			}
			var (
				changed *taskRowOwner
				runGone bool
			)
			err := inTaskTx(ctx, p.conn, pgx.TxOptions{}, func(tx pgx.Tx) (_ bool, err error) {
				changed, runGone, err = repairTaskOrphan(ctx, tx, orphan)
				return changed != nil, err
			})
			switch {
			case err != nil:
				errs = errors.Join(errs, err)
			case changed != nil:
				p.changed = append(p.changed, *changed)
			case runGone:
				p.gone = append(p.gone, orphan)
			}
		}
		if len(page) < p.cfg.limit() || ctx.Err() != nil {
			return errs
		}
	}
}

// loseStarts ends each reservation that has no session at its deadline. The
// statement tests for a session again, because a session can commit after the
// scan of this pass. The next pass then links it as an ordinary start.
func (p *taskLinkPass) loseStarts(ctx context.Context) error {
	for {
		owners, err := taskOwners(p.conn.Query(ctx, `
			WITH due AS (
				SELECT t.run_id, t.step_id, t.attempt FROM varroa.run_agent_tasks t
				 WHERE t.admission = '`+taskAdmissionPending+`' AND t.session_id IS NULL
				   AND t.ask_deadline <= statement_timestamp()
				   AND NOT EXISTS (SELECT 1 FROM varroa.agent_sessions s
				        WHERE `+taskPipelineSessionSQL+` AND s.context->'trigger'->>'key' = `+taskTriggerKeySQL+`)
				 LIMIT $1
				   FOR UPDATE SKIP LOCKED)
			UPDATE varroa.run_agent_tasks t
			   SET admission = '`+taskAdmissionStartLost+`', updated_at = clock_timestamp()
			  FROM due
			 WHERE t.run_id = due.run_id AND t.step_id = due.step_id AND t.attempt = due.attempt`+taskOwnerColumns,
			p.cfg.limit()))
		if err != nil {
			return err
		}
		p.changed = append(p.changed, owners...)
		if len(owners) < p.cfg.limit() {
			return nil
		}
	}
}

// follow copies the state and the canceller of each live task run.
func (p *taskLinkPass) follow(ctx context.Context) error {
	owners, err := followTaskSessions(ctx, p.conn)
	p.changed = append(p.changed, owners...)
	return err
}

// cancelEnded writes the cancel request of each waited task run whose build has
// ended for good.
//
// The statement locks the runs row before it writes the link row, as a call of a
// step does. A writer that commits while the statement waits makes the database
// test the row again, so a build that lives again gets no cancel. A present
// request keeps its time and its reason.
func (p *taskLinkPass) cancelEnded(ctx context.Context) error {
	owners, err := taskOwners(p.conn.Query(ctx, cancelEndedTasksSQL, p.cfg.grace().Milliseconds()))
	p.changed = append(p.changed, owners...)
	return err
}

// taskAwaitsCancelSQL matches a link row t of a waited task run that has not ended
// and has no cancel request. A failed admission with no session has no task run.
const taskAwaitsCancelSQL = `(t.waited AND t.ended_at IS NULL AND t.cancel_requested_at IS NULL
	AND (t.session_id IS NOT NULL OR t.admission = '` + taskAdmissionPending + `'))`

var cancelEndedTasksSQL = `
	WITH ended AS MATERIALIZED (
		SELECT runs.run_id FROM varroa.runs AS runs
		  JOIN varroa.run_intents AS run_intents ON run_intents.run_id = runs.run_id
		 WHERE (runs.run_id, runs.created_at) IN (
		           SELECT t.run_id, t.run_created_at FROM varroa.run_agent_tasks t WHERE ` + taskAwaitsCancelSQL + `)
		   AND ` + runEndedForGoodSQL("$1::bigint * interval '1 millisecond'") + `
		 ORDER BY runs.run_id
		   FOR SHARE OF runs)
	UPDATE varroa.run_agent_tasks t
	   SET cancel_requested_at = clock_timestamp(), cancel_reason = '` + taskCancelBuildEnded + `',
	       next_check_at = clock_timestamp(), updated_at = clock_timestamp()
	  FROM ended
	 WHERE t.run_id = ended.run_id AND ` + taskAwaitsCancelSQL + taskOwnerColumns
