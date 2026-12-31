package recordstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// taskNoticeQueueGroup is the queue group of the recorder replicas. One of them
// reads each session notice.
const taskNoticeQueueGroup = "recorder"

// taskNotices does the work of one link row when a session notice arrives. A
// lost notice delays that work to the next pass of the round.
type taskNotices struct {
	deps TaskWorkerDeps
	// changed runs after each change of a row, so the cancel worker can write an
	// owed audit event at once.
	changed func()
}

// RegisterTaskSessionNotices subscribes to the session notices of the cluster of
// deps. changed can be nil, and it must not block.
func RegisterTaskSessionNotices(deps TaskWorkerDeps, changed func()) (*bus.Listener, error) {
	n := &taskNotices{deps: deps, changed: changed}
	// The last part of the subject is the tenant.
	return deps.Conn.Listen(bus.AgentSessionSubject(deps.Cluster, ">"), taskNoticeQueueGroup, func(_ string, data []byte) {
		n.handle(context.Background(), data)
	})
}

// handle reads one notice. A notice of another kind of session costs no read, and
// a notice of a task run that no build started costs one.
func (n *taskNotices) handle(ctx context.Context, data []byte) {
	var notice struct {
		SessionID uuid.UUID `json:"session_id"`
		Kind      string    `json:"kind"`
	}
	log := n.deps.logger()
	if json.Unmarshal(data, &notice) != nil {
		log.Warn("agent task notice: the notice is not readable")
		return
	}
	if notice.Kind != "agent_task" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, taskStoreTimeout)
	defer cancel()
	owners, err := applyTaskNotice(ctx, n.deps.Pool, notice.SessionID, log)
	if err != nil {
		log.Warn("agent task notice: the notice is lost, the next round repairs its row", "error", err)
		return
	}
	if len(owners) == 0 {
		return
	}
	notifyTaskRows(n.deps.Runs, owners)
	if n.changed != nil {
		n.changed()
	}
}

// taskNoticeDB is a pool or a pooled connection that reads and that opens a
// transaction for each write of a link.
type taskNoticeDB interface {
	taskDB
	taskTxBeginner
}

// applyTaskNotice links or follows the one row of session. It answers the rows
// that changed. A session with no row changes nothing here: only the round writes
// a row again.
func applyTaskNotice(ctx context.Context, db taskNoticeDB, session uuid.UUID, log *slog.Logger) ([]taskRowOwner, error) {
	var (
		linked bool
		caller []byte
	)
	err := db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM varroa.run_agent_tasks t WHERE t.session_id = s.id),
		       CASE WHEN `+taskPipelineSessionSQL+` THEN s.context->'caller' END
		  FROM varroa.agent_sessions s WHERE s.id = $1
	`, session).Scan(&linked, &caller)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the session of a notice: %w", err)
	}
	if linked {
		return followTaskSession(ctx, db, session)
	}
	if caller == nil {
		return nil, nil
	}
	orphan, ok := parseTaskOrphan(session, caller)
	if !ok {
		log.Warn("agent task notice: the caller of the session is not readable", "sessionID", session)
		return nil, nil
	}

	owner := taskRowOwner{runID: orphan.key.runID}
	changed := false
	err = inTaskTx(ctx, db, pgx.TxOptions{}, func(tx pgx.Tx) (bool, error) {
		var err error
		if changed, err = linkTaskSession(ctx, tx, orphan.key, session); err != nil || !changed {
			return false, err
		}
		if err := tx.QueryRow(ctx, `
			SELECT cluster, tenant, job_path FROM varroa.run_agent_tasks WHERE session_id = $1
		`, session).Scan(&owner.cluster, &owner.tenant, &owner.jobPath); err != nil {
			return false, fmt.Errorf("read the owner of a link row: %w", err)
		}
		return true, nil
	})
	if err != nil || !changed {
		return nil, err
	}
	return []taskRowOwner{owner}, nil
}

// parseTaskOrphan reads the caller of a session. It answers false for a caller
// that names no key.
func parseTaskOrphan(session uuid.UUID, caller []byte) (taskOrphan, bool) {
	var c struct {
		Cluster string `json:"cluster"`
		Tenant  string `json:"tenant"`
		RunID   string `json:"runID"`
		StepID  string `json:"stepID"`
		Attempt int    `json:"attempt"`
		Wait    string `json:"wait"`
	}
	if json.Unmarshal(caller, &c) != nil {
		return taskOrphan{}, false
	}
	runID, ok := parseCallerRunID(c.RunID)
	if !ok || !isStepID(c.StepID) || c.Attempt < 1 {
		return taskOrphan{}, false
	}
	mode := taskStartModeStarted
	if c.Wait == taskStartModeWaited {
		mode = taskStartModeWaited
	}
	return taskOrphan{
		session: session, key: taskRowKey{runID: runID, stepID: c.StepID, attempt: c.Attempt},
		cluster: c.Cluster, tenant: c.Tenant, startMode: mode,
	}, true
}
