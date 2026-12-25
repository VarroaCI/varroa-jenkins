package recordstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// crossTenantRunRecord is what the cross-tenant responder reads about
// one run to run the grant check and answer a build or a status reply.
// Tenant and JobPath come from run_intents, which always holds them from
// the claim onward. HasRuns, Status, Result, BuildNumber, StartedAt, and
// EndedAt come from runs, which holds nothing until the target cell's
// first run.started or run.heartbeat envelope lands. A run that failed to
// trigger holds no run_intents row, so its record comes from runs alone,
// with triggerReasonCode and triggerError from the row's payload. A run
// that a queued cancel or an interrupted mark ended before its first claim
// holds no run_intents row either, so its record comes from runs alone too.
type crossTenantRunRecord struct {
	tenant  string
	jobPath string
	// createdAt is the created_at of the row the record comes from. The
	// run fence (crossTenantRunFenced) reads it.
	createdAt         time.Time
	hasRuns           bool
	status            string
	result            *string
	buildNumber       *int64
	startedAt         *time.Time
	endedAt           *time.Time
	triggerReasonCode string
	triggerError      string
}

// noIntentOfRunSQL is true for a runs row r that no intent of its own tenant
// and cluster names, by its run identifier or by its intent key.
const noIntentOfRunSQL = `NOT EXISTS (
		      SELECT 1 FROM varroa.run_intents ri
		      WHERE ri.run_id = r.run_id
		         OR (ri.intent_key = r.intent_key AND ri.tenant = r.tenant AND ri.cluster = r.cluster))`

// readCrossTenantRunRecord reads runID's record through
// readCrossTenantRun. It answers found=false, with no error, when no
// run_intents row, no TRIGGER_FAILED runs row, and no runs row that a
// queued cancel or an interrupted mark ended name runID.
func readCrossTenantRunRecord(ctx context.Context, pool *pgxpool.Pool, runID string) (crossTenantRunRecord, bool, error) {
	_, rec, found, err := readCrossTenantRun(ctx, pool, func(alias string) string {
		return alias + ".run_id = $1"
	}, runID)
	return rec, found, err
}

// intentKeyOwner names one holder of an intent key. A key is unique for one
// tenant of one cluster, so two owners can hold the same key.
type intentKeyOwner struct {
	cluster string
	tenant  string
}

// readCrossTenantRunOfKey reads the run that owner holds under intentKey
// through readCrossTenantRun, and answers its run identifier.
func readCrossTenantRunOfKey(ctx context.Context, pool *pgxpool.Pool, owner intentKeyOwner, intentKey string) (string, crossTenantRunRecord, bool, error) {
	return readCrossTenantRun(ctx, pool, func(alias string) string {
		return alias + ".intent_key = $1 AND " + alias + ".tenant = $2 AND " + alias + ".cluster = $3"
	}, intentKey, owner.tenant, owner.cluster)
}

// readIntentKeyOwners answers the owners of the rows that readCrossTenantRun
// can read under intentKey, and at most two of them. Two answers mean that
// the key alone names no run.
func readIntentKeyOwners(ctx context.Context, pool *pgxpool.Pool, intentKey string) ([]intentKeyOwner, error) {
	rows, err := pool.Query(ctx, `
		SELECT cluster, tenant FROM varroa.run_intents WHERE intent_key = $1
		UNION
		SELECT r.cluster, r.tenant FROM varroa.runs r
		WHERE r.intent_key = $1 AND r.result = '`+ResultTriggerFailed+`'
		UNION
		SELECT r.cluster, r.tenant FROM varroa.runs r
		WHERE r.intent_key = $1 AND `+cancelledBeforeBuildRunSQL+`
		UNION
		SELECT r.cluster, r.tenant FROM varroa.runs r
		WHERE r.intent_key = $1 AND `+interruptedBeforeBuildRunSQL+`
		LIMIT 2
	`, intentKey)
	if err != nil {
		return nil, fmt.Errorf("read intent key owners: %w", err)
	}
	owners, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (intentKeyOwner, error) {
		var o intentKeyOwner
		err := row.Scan(&o.cluster, &o.tenant)
		return o, err
	})
	if err != nil {
		return nil, fmt.Errorf("read intent key owners: %w", err)
	}
	return owners, nil
}

// readCrossTenantRun reads the run that match selects, and answers its run
// identifier. match renders the test of one row under the given table
// alias, over args, and holds no caller input. It answers found=false, with
// no error, when no row matches.
//
// The run_intents row comes first: it holds the tenant and job path from
// the claim onward, left-joined onto the runs row so a run the target
// cell has not started yet still answers found=true with hasRuns false.
// The join excludes a TRIGGER_FAILED row, so a run whose only row is
// synthetic reads as queued rather than completed. The operator can
// redeliver one trigger action, so an intent can arrive after a refused
// trigger under the same run identifier. The join keeps an accepted-only
// row on purpose: a caller polling this run reads it as queued while it
// waits, and as interrupted once the sweep marks it, through the ordinary
// status mapping below.
//
// A permanent claim veto and a failed trigger write a TRIGGER_FAILED runs
// row and no run_intents row. The second branch reads that row, only
// while no run_intents row names the run. A queued cancel of a run that
// never claimed ends its row with the result ABORTED and leaves no
// run_intents row either. The third branch reads that row on the same
// terms, so a caller that polls by intent key reads the run as completed
// and does not wait for its pending ceiling. The fourth branch does the
// same for a run that an interrupted mark ended before its first claim, as
// the join does for a marked run with an intent. One statement reads every
// branch from one snapshot, so an intent that a redelivered trigger
// writes between two reads never leaves a stale terminal answer. The
// literal result predicates let the intent-key read use
// runs_trigger_failed_intent_key_idx,
// runs_cancelled_queued_intent_key_idx, and
// runs_interrupted_queued_intent_key_idx.
func readCrossTenantRun(ctx context.Context, pool *pgxpool.Pool, match func(alias string) string, args ...any) (string, crossTenantRunRecord, bool, error) {
	var (
		rec         crossTenantRunRecord
		runID       uuid.UUID
		status      *string
		reasonCode  *string
		triggerText *string
		source      int
	)
	err := pool.QueryRow(ctx, `
		SELECT ri.run_id, ri.tenant, ri.job_path, r.status, r.result, r.build_number,
		       r.started_at, r.ended_at, NULL::text, NULL::text, 0 AS source, ri.created_at
		FROM varroa.run_intents ri
		LEFT JOIN varroa.runs r ON r.run_id = ri.run_id AND `+notTriggerFailedRunSQL+`
		WHERE `+match("ri")+`
		UNION ALL
		SELECT r.run_id, r.tenant, r.job_path, r.status, r.result, r.build_number,
		       r.started_at, r.ended_at, r.payload->>'trigger_reason_code',
		       r.payload->>'trigger_error', 1 AS source, r.created_at
		FROM varroa.runs r
		WHERE `+match("r")+` AND r.result = '`+ResultTriggerFailed+`'
		  AND `+noIntentOfRunSQL+`
		UNION ALL
		SELECT r.run_id, r.tenant, r.job_path, r.status, r.result, r.build_number,
		       r.started_at, r.ended_at, NULL::text, NULL::text, 1 AS source, r.created_at
		FROM varroa.runs r
		WHERE `+match("r")+` AND `+cancelledBeforeBuildRunSQL+`
		  AND `+noIntentOfRunSQL+`
		UNION ALL
		SELECT r.run_id, r.tenant, r.job_path, r.status, r.result, r.build_number,
		       r.started_at, r.ended_at, NULL::text, NULL::text, 1 AS source, r.created_at
		FROM varroa.runs r
		WHERE `+match("r")+` AND `+interruptedBeforeBuildRunSQL+`
		  AND `+noIntentOfRunSQL+`
		ORDER BY source, created_at DESC
		LIMIT 1
	`, args...).Scan(&runID, &rec.tenant, &rec.jobPath, &status, &rec.result, &rec.buildNumber,
		&rec.startedAt, &rec.endedAt, &reasonCode, &triggerText, &source, &rec.createdAt)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", crossTenantRunRecord{}, false, nil
	case err != nil:
		return "", crossTenantRunRecord{}, false, fmt.Errorf("read cross-tenant run record: %w", err)
	}
	if status != nil {
		rec.hasRuns = true
		rec.status = *status
	}
	if reasonCode != nil {
		rec.triggerReasonCode = *reasonCode
	}
	if triggerText != nil {
		rec.triggerError = *triggerText
	}
	return runID.String(), rec, true, nil
}

// crossTenantLastSuccessfulRun is what handleCrossTenantLastSuccessful
// reads for one job's newest successful run.
type crossTenantLastSuccessfulRun struct {
	runID       string
	buildNumber *int64
	result      *string
	startedAt   *time.Time
	endedAt     *time.Time
}

// readCrossTenantLastSuccessfulRun answers the newest COMPLETED,
// SUCCESS run of cluster/tenant/jobPath created at or after notBefore. A
// zero notBefore applies no bound. It answers found=false, with no error,
// when the job holds no such run.
func readCrossTenantLastSuccessfulRun(ctx context.Context, pool *pgxpool.Pool, cluster, tenant, jobPath string,
	notBefore time.Time) (crossTenantLastSuccessfulRun, bool, error) {
	var (
		run   crossTenantLastSuccessfulRun
		runID uuid.UUID
	)
	err := pool.QueryRow(ctx, `
		SELECT run_id, build_number, result, started_at, ended_at
		FROM varroa.runs
		WHERE cluster = $1 AND tenant = $2 AND job_path = $3
		  AND status = 'COMPLETED' AND result = 'SUCCESS'
		  AND ($4::timestamptz IS NULL OR created_at >= $4)
		ORDER BY created_at DESC
		LIMIT 1
	`, cluster, tenant, jobPath, nullableTime(notBefore)).Scan(&runID, &run.buildNumber, &run.result, &run.startedAt, &run.endedAt)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return crossTenantLastSuccessfulRun{}, false, nil
	case err != nil:
		return crossTenantLastSuccessfulRun{}, false, fmt.Errorf("read last successful run: %w", err)
	}
	run.runID = runID.String()
	return run, true, nil
}

// crossTenantRunState maps rec onto one of the six cross-tenant run
// states (design.md D1, D8). It never answers "pending": a caller only
// reaches this function once a run_intents row or a TRIGGER_FAILED runs
// row names the run, and "pending" names the absence of both.
//
// A DUPLICATE row answers "duplicate" whatever its result holds. The
// status is terminal. The owner completion of such a run stores its
// result, but the run never becomes an outcome. A caller that reads such
// a row as queued waits for a change that never comes.
func crossTenantRunState(rec crossTenantRunRecord) string {
	if !rec.hasRuns {
		return CrossTenantStateQueued
	}
	switch rec.status {
	case StatusRunning:
		return CrossTenantStateRunning
	case StatusCompleted:
		if rec.result != nil && *rec.result == "INTERRUPTED" {
			return CrossTenantStateInterrupted
		}
		return CrossTenantStateCompleted
	case StatusDuplicate:
		return CrossTenantStateDuplicate
	default:
		return CrossTenantStateQueued
	}
}
