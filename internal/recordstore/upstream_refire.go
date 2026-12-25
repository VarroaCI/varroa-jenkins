package recordstore

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// upstreamRefireAge is the age at which a fan-out trigger expires. An
// imperative command that waits for its cell expires at the same age.
const upstreamRefireAge = 24 * time.Hour

// upstreamRefireDelay is the age at which a round first reads a fan-out
// trigger. The fan-out writes the origin row before its publish, so a
// younger row can still be in that publish.
const upstreamRefireDelay = time.Minute

// maxUpstreamRefires bounds the triggers that one round publishes.
const maxUpstreamRefires = 100

// waitingFanoutTrigger is one fan-out trigger that started no run, and the
// controller of its last action. namespace and cell are empty when no action
// was published.
type waitingFanoutTrigger struct {
	upstreamTrigger
	namespace, cell string
}

// refireFanoutTriggers publishes each fan-out trigger again whose last action
// can start no build: the job's home slot held no cell, the publish failed,
// or the home moved to another cell. It answers the number of triggers that
// it published.
//
// An unchanged home gets no second action. The first command waits for that
// cell while the cell sleeps or rolls. A repeated action carries the run
// identifier of the first one, and the ledger holds one intent for the key,
// so one trigger starts at most one build.
//
// The round reads neither the grant nor the subscription again, because the
// producer's run passed both when it completed.
func refireFanoutTriggers(ctx context.Context, pool *pgxpool.Pool, conn *bus.Conn, metrics *UpstreamFanoutMetrics,
	actionMetrics *ActionMetrics, now time.Time, logger *slog.Logger) (int, error) {
	triggers, err := listWaitingFanoutTriggers(ctx, pool, now)
	if err != nil {
		return 0, err
	}

	homes := newJobHomeCache()
	published := 0
	for _, t := range triggers {
		if published == maxUpstreamRefires {
			break
		}
		home, err := homes.resolve(ctx, pool, t.cluster, t.tenant, t.jobPath)
		if err != nil {
			logger.Warn("upstream re-fire home read failed", "subscriber_tenant", t.tenant, "subscriber_job", t.jobPath, "error", err)
			continue
		}
		if home.Cell == "" || (home.Namespace == t.namespace && home.Cell == t.cell) {
			continue
		}
		if err := publishFanoutTrigger(ctx, pool, conn, t.upstreamTrigger, home.Namespace, home.Cell, logger); err != nil {
			logger.Warn("upstream re-fire publish failed", "subscriber_tenant", t.tenant, "subscriber_job", t.jobPath, "error", err)
			continue
		}
		metrics.addPublished(ctx)
		actionMetrics.addPublished(ctx, LedgerActionTriggerRun)
		published++
	}
	return published, nil
}

// listWaitingFanoutTriggers reads each fan-out trigger that has not expired
// and that no intent and no runs row records, oldest first. A TRIGGER_FAILED
// row is an answer, so its trigger is not in the list. The "t" of the key's
// sequence names the fan-out. A varroa.build key carries an "s", and its
// parameters exist only in the step.
func listWaitingFanoutTriggers(ctx context.Context, pool *pgxpool.Pool, now time.Time) ([]waitingFanoutTrigger, error) {
	rows, err := pool.Query(ctx, `
		SELECT o.intent_key, o.cluster, o.tenant, o.job_path, o.run_id, o.actor, o.namespace, o.cell
		FROM varroa.upstream_origins o
		WHERE o.created_at > $1 AND o.created_at <= $2 AND o.run_id IS NOT NULL
		  AND split_part(o.intent_key, ':', 3) LIKE 't%'
		  AND NOT EXISTS (
		      SELECT 1 FROM varroa.run_intents ri
		      WHERE ri.intent_key = o.intent_key AND ri.tenant = o.tenant)
		  AND NOT EXISTS (SELECT 1 FROM varroa.runs r WHERE r.run_id = o.run_id)
		ORDER BY o.created_at, o.intent_key
	`, now.Add(-upstreamRefireAge), now.Add(-upstreamRefireDelay))
	if err != nil {
		return nil, fmt.Errorf("select waiting fan-out triggers: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (waitingFanoutTrigger, error) {
		var t waitingFanoutTrigger
		err := row.Scan(&t.intentKey, &t.cluster, &t.tenant, &t.jobPath, &t.runID, &t.actor, &t.namespace, &t.cell)
		return t, err
	})
	if err != nil {
		return nil, fmt.Errorf("select waiting fan-out triggers: %w", err)
	}
	return out, nil
}
