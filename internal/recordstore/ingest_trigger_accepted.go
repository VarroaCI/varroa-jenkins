package recordstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// RunTriggerAcceptedPayload is the part of a run.trigger_accepted
// envelope the recorder stores. The gateway also sends http_status; the
// row keeps no outcome field for an accepted trigger, so the recorder
// does not decode it.
type RunTriggerAcceptedPayload struct {
	Actor string `json:"actor"`
}

// applyTriggerAccepted writes the one runs row a run.trigger_accepted
// envelope produces, inside its own transaction. It writes run_intents
// never: an accepted trigger can arrive before any claim exists.
//
// It does read run_intents for the row's status. An intent key that
// already belongs to another run identifier means the claim for this one
// answers duplicate, so this trigger never builds and the row is
// terminal at once. The claim path marks the same row when it wins the
// race the other way. Both writes are needed: either order can happen,
// and the interrupted sweep leaves a QUEUED row alone while its
// accepting instance is alive.
//
// Such a row carries ended_at with its status. Retention reclaims a
// terminal run by ended_at, so a DUPLICATE row with none would sit until
// its partition expires.
//
// Such a row also carries the log summary {"finalized": true}, because a
// run that never builds has a complete log with no chunk. The log stream
// then sends end, and the log-finalization sweep never selects the row.
// The row keeps the accepted keys, so a late real run.started removes the
// summary with them (acceptedSupersedeKeysSQL). The conflict clause never
// writes that summary: it moves a QUEUED row, which can still build.
//
// created_at is the UUIDv7 time of the run identifier, not occurred_at. A
// real run's created_at holds that same moment, so one run identifier maps
// to one primary key whichever path writes it. The conflict clause alone
// then decides, and the store can hold no second row for that identifier.
//
// A forwarded build keeps its run identifier, so a second cell can accept
// a run that a first cell accepted. The conflict clause then moves the row
// to the new cell: it writes the cell, the namespace, and the accepted
// keys. It moves only a QUEUED row that still holds the accepted keys,
// because such a row records no build. It moves only for a newer accept
// on another cell, so a redelivered older accept never moves the row back.
func (g *Ingester) applyTriggerAccepted(ctx context.Context, env IngestEnvelope) (ApplyResult, error) {
	// The route runs before Apply's own uuid.Parse, so no other code checks
	// the identifier. An unchecked identifier lands in no partition, and the
	// consumer would then retry that message forever.
	runID, createdAt, err := parseRunUUIDv7(env.RunID)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("%w: %v", ErrMalformedEnvelope, err)
	}

	var payload RunTriggerAcceptedPayload
	if err := json.Unmarshal(env.Payload, &payload); err != nil {
		return ApplyResult{}, fmt.Errorf("%w: decode run.trigger_accepted payload: %v", ErrMalformedEnvelope, err)
	}

	tx, err := g.pool.Begin(ctx)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("begin ingest transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	// The statement answers the stored status, because the insert can
	// store DUPLICATE in place of QUEUED. A write the conflict clause
	// skips answers no row.
	var status string
	err = tx.QueryRow(ctx, `
		WITH taken AS (
			SELECT EXISTS (
				SELECT 1 FROM varroa.run_intents ri
				WHERE ri.intent_key = $3::text AND ri.tenant = $7::text AND ri.cluster = $4::text
				  AND ri.run_id <> $1::uuid
			) AS duplicate
		)
		INSERT INTO varroa.runs (
			run_id, created_at, intent_key, cluster, namespace, cell, tenant, job_path,
			status, ended_at, actor, payload
		)
		SELECT
			$1::uuid, $2::timestamptz, $3::text, $4::text, $5::text, $6::text, $7::text, $8::text,
			CASE WHEN taken.duplicate THEN 'DUPLICATE' ELSE 'QUEUED' END,
			CASE WHEN taken.duplicate THEN now() END,
			$9::text,
			jsonb_build_object('accepted_at', $10::timestamptz, 'accepted_instance', $11::text)
				|| CASE WHEN taken.duplicate THEN '{"log_summary": {"finalized": true}}'::jsonb ELSE '{}'::jsonb END
		FROM taken
		ON CONFLICT (created_at, run_id) DO UPDATE SET
			cell      = EXCLUDED.cell,
			namespace = EXCLUDED.namespace,
			payload   = runs.payload || (EXCLUDED.payload - 'log_summary')
		WHERE runs.status = 'QUEUED'
		  AND COALESCE(runs.payload ? 'accepted_at', false)
		  AND (runs.namespace, runs.cell) IS DISTINCT FROM (EXCLUDED.namespace, EXCLUDED.cell)
		  AND (runs.payload->>'accepted_at')::timestamptz < $10::timestamptz
		RETURNING status
	`,
		runID, createdAt, env.IntentKey, env.Cluster, env.Namespace, env.Cell, env.Tenant, env.JobPath,
		nullableString(payload.Actor),
		env.OccurredAt, env.CellInstance,
	).Scan(&status)
	stored := true
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		stored = false
	case err != nil:
		return ApplyResult{}, fmt.Errorf("insert accepted trigger run: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return ApplyResult{}, fmt.Errorf("commit ingest transaction: %w", err)
	}

	return ApplyResult{
		TriggerAcceptedStored: stored,
		RunDuplicate:          status == StatusDuplicate,
	}, nil
}
