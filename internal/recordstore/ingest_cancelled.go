package recordstore

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// applyRunCancelled ends one queued run whose queue item a cancel removed.
// The plugin removed the item before it answered, so no build exists, and
// no build event can end the run. The write sets status COMPLETED, result
// ABORTED, ended_at to the envelope time, and cancelled_by to the actor. It
// sets no duration, no start time, and no build number. In the same
// transaction it deletes the run's wait row, so a concurrency cap frees the
// place of the run at once.
//
// The guard admits only a QUEUED row that holds the accepted keys, so the
// row records no build. It also names the envelope's cluster, tenant, job
// path, namespace, and cell: only the cell that holds the row can end it.
// A row in any other state changes nothing, so the first terminal write
// wins. The claim expiry, the veto mark, and the duplicate mark each guard
// on the same QUEUED status, so none of them changes a cancelled row, and
// this write changes none of their rows.
//
// The write keeps the accepted keys. Every reader of a build's history then
// excludes the row, and a late run.started still supersedes it. The claim
// and the start mark answer duplicate for such a row
// (runCancelledBeforeBuild), so a later copy of its trigger cannot build.
//
// The write also merges finalized true into the log summary. No build
// exists, so the log is complete and holds no chunk. The log stream then
// sends end, and the log-finalization sweep never selects the row. A late
// run.started removes the summary with the accepted keys
// (acceptedSupersedeKeysSQL), so the log of the real build starts open.
func (g *Ingester) applyRunCancelled(ctx context.Context, env IngestEnvelope) (ApplyResult, error) {
	// The route runs before Apply's own uuid.Parse, so no other code checks
	// the identifier. An unchecked identifier lands in no partition, and the
	// consumer would then retry that message forever.
	runID, createdAt, err := parseRunUUIDv7(env.RunID)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("%w: %v", ErrMalformedEnvelope, err)
	}

	var payload RunCancelledPayload
	if err := json.Unmarshal(env.Payload, &payload); err != nil {
		return ApplyResult{}, fmt.Errorf("%w: decode run.cancelled payload: %v", ErrMalformedEnvelope, err)
	}
	if env.OccurredAt.IsZero() {
		return ApplyResult{}, fmt.Errorf("%w: run.cancelled carries no occurred_at", ErrMalformedEnvelope)
	}

	tx, err := g.pool.Begin(ctx)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("begin ingest transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	tag, err := tx.Exec(ctx, `
		UPDATE varroa.runs
		   SET status = 'COMPLETED', result = 'ABORTED', ended_at = $8,
		       cancelled_by = NULLIF($9::text, ''),
		       payload = COALESCE(payload, '{}'::jsonb) || jsonb_build_object('log_summary',
		           COALESCE(payload->'log_summary', '{}'::jsonb) || '{"finalized": true}'::jsonb)
		 WHERE run_id = $1 AND created_at = $2
		   AND cluster = $3 AND tenant = $4 AND job_path = $5
		   AND namespace = $6 AND cell = $7
		   AND status = 'QUEUED' AND build_number IS NULL
		   AND COALESCE(payload ? 'accepted_at', false)
	`, runID, createdAt, env.Cluster, env.Tenant, env.JobPath, env.Namespace, env.Cell,
		env.OccurredAt.UTC(), payload.Actor)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("end a cancelled queued run: %w", err)
	}
	res := ApplyResult{RunCancelledStored: tag.RowsAffected() == 1}

	if res.RunCancelledStored {
		waits, err := tx.Exec(ctx, `DELETE FROM varroa.run_waits WHERE run_id = $1`, runID)
		if err != nil {
			return ApplyResult{}, fmt.Errorf("clear the wait of a cancelled queued run: %w", err)
		}
		res.RunCancelledWaitCleared = waits.RowsAffected() > 0
	}

	if err := tx.Commit(ctx); err != nil {
		return ApplyResult{}, fmt.Errorf("commit ingest transaction: %w", err)
	}
	return res, nil
}

// runCancelledBeforeBuild reports whether a queued cancel ended runID
// before any build event arrived (cancelledBeforeBuildSQL). The claim and
// the start mark answer duplicate for such a run. A redelivered trigger, a
// re-fire, or a forward can each schedule the run again on a cell, and the
// duplicate answer makes that cell cancel the item.
//
// The read takes no lock. A queued cancel ends a run only after the plugin
// removed its item, so a claim that races the write comes from another copy
// of the trigger. Such a copy builds only when both its claim and its start
// mark commit before the write commits.
func runCancelledBeforeBuild(ctx context.Context, tx pgx.Tx, runID uuid.UUID, createdAt time.Time) (bool, error) {
	var cancelled bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM varroa.runs
			WHERE created_at = $1 AND run_id = $2 AND `+cancelledBeforeBuildSQL+`
		)
	`, createdAt, runID).Scan(&cancelled); err != nil {
		return false, fmt.Errorf("read the cancel of run %s: %w", runID, err)
	}
	return cancelled, nil
}
