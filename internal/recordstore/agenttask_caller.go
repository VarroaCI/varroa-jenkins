package recordstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// callerFacts is what taskCaller read about the caller of a task call. A handler
// decides from these facts and reads none of them again.
type callerFacts struct {
	// placement is the locked placement row of the tenant. Only a task_start
	// reads it. placed is false when the tenant has no row.
	placement tenantPlacementFenceRow
	placed    bool
	intent    *intentRow
	run       taskRun
	// row is the link row of the call. It is nil when no row has the key.
	row *taskLinkRow
}

// taskLinkRow is one row of run_agent_tasks, with the present state of its
// session.
type taskLinkRow struct {
	// request is nil on the marker row of a cancel.
	request           *taskRequest
	admission         string
	admissionReason   string
	taskNamespace     string
	taskTenant        string
	taskName          string
	startMode         string
	cancelRequestedAt *time.Time
	joins             []taskJoin
	sessionID         *uuid.UUID
	// own holds the end that the row itself stores.
	own taskEnd
	// session is the present state of the session. It is nil when the row has
	// no session or the retention deleted it.
	session *taskEnd
}

// taskEnd is the state of a task run and the facts of its end.
type taskEnd struct {
	state          string
	skipReason     string
	exitCode       *int
	errorCode      string
	pullRequestURL string
	startedAt      *time.Time
	endedAt        *time.Time
}

// The values of run_agent_tasks.admission and of start_mode.
const (
	taskAdmissionPending   = "pending"
	taskAdmissionAccepted  = "accepted"
	taskAdmissionRefused   = "refused"
	taskAdmissionStartLost = "start_lost"
	taskAdmissionCancelled = "cancelled"

	taskStartModeWaited  = "waited"
	taskStartModeStarted = "started"
)

// admissionFailed reports an admission that never gives a task run. It stays the
// answer also after the recorder linked a late session.
func (r *taskLinkRow) admissionFailed() bool {
	switch r.admission {
	case taskAdmissionRefused, taskAdmissionStartLost, taskAdmissionCancelled:
		return true
	}
	return false
}

// taskCaller finds the run, the owner, and the link row of one task call inside
// tx. It answers a refusal when the caller has no right to the run. The
// caller tests taskRequestRefusal first, because taskCaller tests neither the
// feature nor the cluster of the recorder.
//
// The lock order is the one of the claim and of the ingest: the placement row
// FOR SHARE for a task_start, then the intent FOR UPDATE, then the run FOR
// SHARE. A task_start cannot know before the intent lock if its row exists, so
// it always locks the placement. A task_status with no join takes no lock, so its
// caller gives a transaction with one snapshot.
//
// Every read goes through tx.
func taskCaller(ctx context.Context, tx pgx.Tx, req CrossTenantRequest) (callerFacts, *CrossTenantResponse, error) {
	var (
		facts callerFacts
		err   error
	)
	if req.Kind == CrossTenantKindTaskStart {
		facts.placement, facts.placed, err = readTenantPlacementForShare(ctx, tx, req.Cluster, req.CallerTenant)
		if err != nil {
			return facts, nil, err
		}
	}
	notFound := taskRefusal(ReasonNotFound, "the recorder holds no such run of this job")
	runID, ok := parseCallerRunID(req.CallerRunID)
	if !ok {
		return facts, notFound, nil
	}

	writes := req.Kind != CrossTenantKindTaskStatus || req.Join
	if writes {
		facts.intent, err = loadIntent(ctx, tx, runID)
	} else {
		facts.intent, err = readIntent(ctx, tx, runID)
	}
	if errors.Is(err, ErrIntentMissing) {
		return facts, notFound, nil
	}
	if err != nil {
		return facts, nil, err
	}

	in := facts.intent
	switch {
	case in.cluster != req.Cluster || in.tenant != req.CallerTenant || in.jobPath != req.CallerJobPath:
		return facts, notFound, nil
	case in.namespace != req.Namespace || in.cellValue() != req.Cell:
		return facts, taskRefusal(ReasonNotOwner, "another cell owns run %s", in.runID), nil
	case req.CallerInstance == "" || in.cellInstanceValue() != req.CallerInstance:
		return facts, taskRefusal(ReasonNotReady, "another instance of this cell owns run %s", in.runID), nil
	}

	facts.run, err = readTaskRun(ctx, tx, in, writes)
	if err != nil {
		return facts, nil, err
	}
	fenced, err := crossTenantRunFenced(ctx, tx, crossTenantRunRecord{tenant: in.tenant, createdAt: in.createdAt})
	if err != nil {
		return facts, nil, err
	}
	if fenced {
		return facts, notFound, nil
	}

	facts.row, err = readTaskLinkRow(ctx, tx, in.runID, req.StepID, req.Attempt, writes)
	if err != nil {
		return facts, nil, err
	}
	newStart := req.Kind == CrossTenantKindTaskStart && facts.row == nil
	switch taskRunState(facts.run, in, newStart) {
	case ReasonNotReady:
		return facts, taskRefusal(ReasonNotReady, "the start or the provenance record of run %s is not stored yet", in.runID), nil
	case ReasonRunEnded:
		return facts, taskRefusal(ReasonRunEnded, "the ledger ended run %s", in.runID), nil
	}
	return facts, nil, nil
}

// parseCallerRunID answers false for a text that is no UUID. No row can have
// such an id.
func parseCallerRunID(raw string) (uuid.UUID, bool) {
	id, err := uuid.Parse(raw)
	return id, err == nil
}

// readTaskLinkRow reads the link row of one step attempt and the present state
// of its session. It answers nil for no row. lock holds the row against the
// workers that change it with no intent lock, and it comes in a statement of its
// own: a statement that waited for the lock reads the changed row and still the
// session of its first snapshot, which the retention can have deleted.
func readTaskLinkRow(ctx context.Context, tx pgx.Tx, runID uuid.UUID, stepID string, attempt int, lock bool) (*taskLinkRow, error) {
	if lock {
		if _, err := tx.Exec(ctx, `
			SELECT 1 FROM varroa.run_agent_tasks
			 WHERE run_id = $1 AND step_id = $2 AND attempt = $3 FOR UPDATE
		`, runID, stepID, attempt); err != nil {
			return nil, fmt.Errorf("lock the link row of a task run: %w", err)
		}
	}
	const query = `
		SELECT t.request, t.admission, t.admission_reason, t.task_namespace, t.task_tenant, t.task_name,
		       COALESCE(t.start_mode, ''), t.cancel_requested_at, t.joins, t.session_id,
		       COALESCE(t.state, ''), COALESCE(t.skip_reason, ''), t.exit_code, COALESCE(t.error_code, ''),
		       COALESCE(t.pull_request_url, ''), t.started_at, t.ended_at,
		       s.id IS NOT NULL, COALESCE(s.state, ''), COALESCE(s.skip_reason, ''), s.exit_code,
		       COALESCE(s.context->'report'->>'pull_request_url', ''), s.started_at, s.ended_at
		  FROM varroa.run_agent_tasks t
		  LEFT JOIN varroa.agent_sessions s ON s.id = t.session_id
		 WHERE t.run_id = $1 AND t.step_id = $2 AND t.attempt = $3`
	var (
		row     taskLinkRow
		request []byte
		joins   []byte
		live    bool
		sess    taskEnd
	)
	err := tx.QueryRow(ctx, query, runID, stepID, attempt).Scan(
		&request, &row.admission, &row.admissionReason, &row.taskNamespace, &row.taskTenant, &row.taskName,
		&row.startMode, &row.cancelRequestedAt, &joins, &row.sessionID,
		&row.own.state, &row.own.skipReason, &row.own.exitCode, &row.own.errorCode,
		&row.own.pullRequestURL, &row.own.startedAt, &row.own.endedAt,
		&live, &sess.state, &sess.skipReason, &sess.exitCode,
		&sess.pullRequestURL, &sess.startedAt, &sess.endedAt)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read the link row of a task run: %w", err)
	}
	if request != nil {
		row.request = &taskRequest{}
		if json.Unmarshal(request, row.request) != nil {
			return nil, errors.New("decode the stored request of a task run")
		}
	}
	if json.Unmarshal(joins, &row.joins) != nil {
		return nil, errors.New("decode the stored joins of a task run")
	}
	if live {
		row.session = &sess
	}
	return &row, nil
}

// oneSnapshot is for a call that takes no lock. Each read of the call then sees
// the same owner of the run.
var oneSnapshot = pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}

// taskTxBeginner is a pool or a pooled connection.
type taskTxBeginner interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

// inTaskTx runs fn in one transaction and commits it when fn answers commit. A
// call that locks rows needs the zero options, because it must read what another
// transaction committed while it waited.
func inTaskTx(ctx context.Context, db taskTxBeginner, opts pgx.TxOptions, fn func(tx pgx.Tx) (commit bool, err error)) error {
	tx, err := db.BeginTx(ctx, opts)
	if err != nil {
		return fmt.Errorf("begin the transaction of a task call: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()
	commit, err := fn(tx)
	if err != nil || !commit {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit a task call: %w", err)
	}
	return nil
}
