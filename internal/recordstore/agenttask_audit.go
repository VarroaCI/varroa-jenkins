package recordstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
)

// The type and the reason of the audit event of a cancel. The BFF writes the same
// two for the cancel of a person.
const (
	taskAuditType   = "agent_task.run_requested"
	taskAuditReason = "cancelled"
)

// taskAuditOwedSQL matches a link row t that owes its audit event: the build of
// the row cancelled the task run. The cancel of a person has the audit of its own
// route.
const taskAuditOwedSQL = `(t.state = 'cancelled' AND t.cancel_audited_at IS NULL
	AND t.cancelled_by = 'run:' || t.tenant || '/' || t.run_id::text)`

// taskAuditRow is a link row that owes an audit event, with the facts that the
// event may hold.
type taskAuditRow struct {
	key           taskRowKey
	cluster       string
	tenant        string
	taskTenant    string
	taskNamespace string
	taskName      string
}

// nextTaskAudit locks one row that owes an audit event. It answers nil for none.
func nextTaskAudit(ctx context.Context, tx pgx.Tx) (*taskAuditRow, error) {
	var row taskAuditRow
	err := tx.QueryRow(ctx, `
		SELECT t.run_id, t.step_id, t.attempt, t.cluster, t.tenant, t.task_tenant, t.task_namespace, t.task_name
		  FROM varroa.run_agent_tasks t WHERE `+taskAuditOwedSQL+`
		 ORDER BY t.ended_at LIMIT 1 FOR UPDATE SKIP LOCKED
	`).Scan(&row.key.runID, &row.key.stepID, &row.key.attempt,
		&row.cluster, &row.tenant, &row.taskTenant, &row.taskNamespace, &row.taskName)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read an owed audit event: %w", err)
	}
	return &row, nil
}

// writeTaskCancelAudit writes the audit event of row and marks the row in tx. It
// answers false when the row owes no event. The caller publishes the event after
// its commit.
//
// A reader of the task can read the event and not the build. So the event names
// the tenant of the build and holds no run id, no build number, no job path, and
// no session id. The message ends with a UUID of its own: two cancels in one
// microsecond stay two rows, and a live reader does not drop the second one.
func writeTaskCancelAudit(ctx context.Context, tx pgx.Tx, row taskAuditRow) (activity.Event, bool, error) {
	tag, err := tx.Exec(ctx, `
		UPDATE varroa.run_agent_tasks t SET cancel_audited_at = clock_timestamp()
		 WHERE t.run_id = $1 AND t.step_id = $2 AND t.attempt = $3 AND `+taskAuditOwedSQL,
		row.key.runID, row.key.stepID, row.key.attempt)
	if err != nil {
		return activity.Event{}, false, fmt.Errorf("mark the audit event of a cancel: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return activity.Event{}, false, nil
	}
	var out activityOutbox
	if err := insertActivityForPublish(ctx, tx, activity.Event{
		Timestamp: time.Now().UTC(), Type: taskAuditType, Reason: taskAuditReason, Severity: "info",
		Source: "recorder", Actor: "run:" + row.tenant,
		Cluster: row.cluster, Namespace: row.taskNamespace,
		Tenant: activity.PipelinesTenant(row.taskTenant), ItemPath: row.taskTenant,
		Message: fmt.Sprintf("A build cancelled a run of agent task %s/%s %s", row.taskNamespace, row.taskName, uuid.New()),
	}, &out); err != nil {
		return activity.Event{}, false, fmt.Errorf("write the audit event of a cancel: %w", err)
	}
	if len(out.events) != 1 {
		return activity.Event{}, false, errors.New("the audit event of a cancel has the key of another event")
	}
	return out.events[0], true, nil
}

// writeOwedAudits writes the audit event of each row that owes one.
func (w *TaskCancelWorker) writeOwedAudits(ctx context.Context) {
	if err := writeOwedTaskAudits(ctx, w.Pool, w.Activity); err != nil && ctx.Err() == nil {
		w.logger().Warn("agent task cancel: write an audit event failed", "error", err)
	}
}

// writeOwedTaskAudits writes each owed event in a transaction of its own. The
// cancel worker and the maintenance round use it, so an owed event also gets its
// row while the feature is off.
func writeOwedTaskAudits(ctx context.Context, db maintTxDB, publisher *activity.Publisher) error {
	for ctx.Err() == nil {
		if more, err := writeOwedTaskAudit(ctx, db, publisher); err != nil || !more {
			return err
		}
	}
	return ctx.Err()
}

// writeOwedTaskAudit writes one owed event and publishes it after the commit. It
// answers false when no row owes one.
func writeOwedTaskAudit(ctx context.Context, db maintTxDB, publisher *activity.Publisher) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, taskStoreTimeout)
	defer cancel()
	write := func() (out activityOutbox, err error) {
		err = inTaskTx(ctx, db, pgx.TxOptions{}, func(tx pgx.Tx) (bool, error) {
			row, err := nextTaskAudit(ctx, tx)
			if err != nil || row == nil {
				return false, err
			}
			event, wrote, err := writeTaskCancelAudit(ctx, tx, *row)
			if wrote {
				out.events = append(out.events, event)
			}
			return wrote, err
		})
		return out, err
	}
	out, err := write()
	if isNoActivityPartition(err) {
		if err := ensureActivityPartitionForTime(ctx, db, time.Now()); err != nil {
			return false, fmt.Errorf("create an activity partition: %w", err)
		}
		out, err = write()
	}
	if err != nil {
		return false, err
	}
	wrote := len(out.events) > 0
	publishActivityAfterCommit(publisher, &out)
	return wrote, nil
}
