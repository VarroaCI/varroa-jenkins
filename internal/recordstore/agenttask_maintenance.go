package recordstore

import (
	"context"
	"errors"
	"fmt"
)

// runTaskMaintenance does the link work that needs no agent runner: it finds lost
// sessions, copies the state of each task run, ends each start after its deadline,
// and writes each owed audit event. The maintenance round runs it before its first
// delete, with the agent tasks feature on and off. So a feature that is off holds
// no run without an end.
//
// It sends no request. With the feature off, the cancel request that the link of a
// late session writes stays on its row until a cancel worker runs again.
//
// Each step takes only rows that still need it, so the round needs no lock against
// the task link round. A fault of one step does not stop the next one.
func runTaskMaintenance(ctx context.Context, db maintTxDB, cfg MaintenanceConfig) error {
	pass := &taskLinkPass{conn: db, cfg: TaskLinkConfig{Logger: cfg.logger()}}
	var err error
	for _, step := range []func(context.Context) error{pass.scanKeys, pass.follow, pass.loseStarts} {
		err = errors.Join(err, step(ctx))
	}
	notifyTaskRows(cfg.TaskNotifier, pass.changed)
	err = errors.Join(err, writeOwedTaskAudits(ctx, db, cfg.ActivityPublisher))
	if err != nil {
		return fmt.Errorf("agent task link work: %w", err)
	}
	return nil
}
