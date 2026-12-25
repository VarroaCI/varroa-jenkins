package recordstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// upstreamTrigger is the trigger of one upstream intent key. Each trigger_run
// action under the key names the same child run and carries the same actor.
type upstreamTrigger struct {
	intentKey string
	cluster   string
	tenant    string
	// jobPath is the tenant-qualified job path that the claim stores in
	// run_intents.job_path.
	jobPath string
	runID   uuid.UUID
	actor   string
}

// recordUpstreamOrigin stores that the recorder publishes the trigger t. The
// caller writes the row before the action, so a trigger that no action
// carries yet is durable too. The row lets the run.started ingest stamp an
// upstream link from the key. A row that already exists keeps its tenant and
// its job. It takes the cluster of a later action for the same job, because a
// target tenant can move to another cluster before its cell claims the key.
// It loses its address until that action is published, because one cell name
// can exist on two clusters.
//
// It answers the run identifier that the action must carry. A row that
// already exists keeps its identifier, so a repeated action never names a
// second run. Jenkins folds a repeat of a queued run, and the ledger answers
// duplicate for a run that started. A failed write answers t's identifier.
func recordUpstreamOrigin(ctx context.Context, db DBTX, t upstreamTrigger) (uuid.UUID, error) {
	runID := t.runID
	err := db.QueryRow(ctx, `
		INSERT INTO varroa.upstream_origins (intent_key, cluster, tenant, job_path, run_id, actor)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (intent_key) DO UPDATE
		SET cluster = EXCLUDED.cluster, actor = EXCLUDED.actor, namespace = '', cell = '',
		    run_id = COALESCE(upstream_origins.run_id, EXCLUDED.run_id)
		WHERE upstream_origins.tenant = EXCLUDED.tenant AND upstream_origins.job_path = EXCLUDED.job_path
		RETURNING run_id
	`, t.intentKey, t.cluster, t.tenant, t.jobPath, t.runID, t.actor).Scan(&runID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return t.runID, fmt.Errorf("record upstream origin: %w", err)
	}
	return runID, nil
}

// storeUpstreamAddress stores the controller of the action that the recorder
// published under intentKey. The caller writes it after the publish. A lost
// write then only repeats the action.
func storeUpstreamAddress(ctx context.Context, db DBTX, intentKey, namespace, cell string) error {
	if _, err := db.Exec(ctx, `
		UPDATE varroa.upstream_origins SET namespace = $2, cell = $3 WHERE intent_key = $1
	`, intentKey, namespace, cell); err != nil {
		return fmt.Errorf("store upstream address: %w", err)
	}
	return nil
}

// upstreamOriginMatches reports whether the recorder wrote an origin row
// for intentKey that names the child run of cluster, tenant, and jobPath.
func upstreamOriginMatches(ctx context.Context, db livenessQuerier, intentKey, cluster, tenant, jobPath string) (bool, error) {
	var one int
	err := db.QueryRow(ctx, `
		SELECT 1 FROM varroa.upstream_origins
		WHERE intent_key = $1 AND cluster = $2 AND tenant = $3 AND job_path = $4
	`, intentKey, cluster, tenant, jobPath).Scan(&one)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("read upstream origin: %w", err)
	default:
		return true, nil
	}
}

// upstreamOrigin is the target of the last action that the recorder
// published under one upstream key.
type upstreamOrigin struct {
	intentKeyOwner
	jobPath string
	// runID is nil on a row that names no controller, because an earlier
	// version wrote it.
	runID *uuid.UUID
	// namespace and cell name the controller of that action. Both are empty
	// before the first publish.
	namespace, cell string
}

// sentTo reports whether the last action of the key went to the named
// controller of cluster.
func (o upstreamOrigin) sentTo(cluster, namespace, cell string) bool {
	return o.runID != nil && o.cluster == cluster && o.namespace == namespace && o.cell == cell
}

// readUpstreamOrigin answers the origin row of intentKey. It answers
// found=false, with no error, for a key with no origin row.
func readUpstreamOrigin(ctx context.Context, db *pgxpool.Pool, intentKey string) (origin upstreamOrigin, found bool, err error) {
	err = db.QueryRow(ctx, `
		SELECT cluster, tenant, job_path, run_id, namespace, cell
		FROM varroa.upstream_origins WHERE intent_key = $1
	`, intentKey).Scan(&origin.cluster, &origin.tenant, &origin.jobPath, &origin.runID, &origin.namespace, &origin.cell)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return upstreamOrigin{}, false, nil
	case err != nil:
		return upstreamOrigin{}, false, fmt.Errorf("read upstream origin: %w", err)
	default:
		return origin, true, nil
	}
}

// upstreamTriggerLost reports whether no build can start from the last action
// of intentKey. The action went to a controller that no longer holds the home
// slot of the job, and no runs row records it. The caller has read no run
// under the key.
//
// A command waits for its controller while that controller sleeps or rolls,
// so an unchanged home answers false. A tenant with no placement row answers
// false too: no home proves the loss.
func upstreamTriggerLost(ctx context.Context, db *pgxpool.Pool, intentKey string) (bool, error) {
	origin, found, err := readUpstreamOrigin(ctx, db, intentKey)
	if err != nil || !found || origin.runID == nil {
		return false, err
	}
	var recorded bool
	if err := db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM varroa.runs WHERE run_id = $1)
	`, *origin.runID).Scan(&recorded); err != nil {
		return false, fmt.Errorf("read the run of an upstream trigger: %w", err)
	}
	if recorded {
		return false, nil
	}
	home, err := resolveJobHome(ctx, db, origin.cluster, origin.tenant, origin.jobPath)
	if err != nil {
		return false, err
	}
	return home.Placed && !origin.sentTo(origin.cluster, home.Namespace, home.Cell), nil
}

// callerRunMatches compares the run that a caller names with the run's own
// intent row, because a cell can name any run. matches reports that the
// ledger granted callerRunID to cluster, tenant, and jobPath, so the recorder
// may write an origin for a key built from that run id. foreign reports that
// the ledger granted it to another tenant. Both are false for a run id that
// is not a UUIDv7, for a run with no intent row, and for a run of another job
// or cluster of the same tenant.
func callerRunMatches(ctx context.Context, db *pgxpool.Pool, callerRunID, cluster, tenant, jobPath string) (matches, foreign bool, err error) {
	id, _, err := parseRunUUIDv7(callerRunID)
	if err != nil {
		return false, false, nil //nolint:nilerr // a run id that is not a UUIDv7 names no granted run
	}
	var intentCluster, intentTenant, intentJob string
	err = db.QueryRow(ctx, `
		SELECT cluster, tenant, job_path FROM varroa.run_intents WHERE run_id = $1
	`, id).Scan(&intentCluster, &intentTenant, &intentJob)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, false, nil
	case err != nil:
		return false, false, fmt.Errorf("read caller run intent: %w", err)
	default:
		return intentCluster == cluster && intentTenant == tenant && intentJob == jobPath, intentTenant != tenant, nil
	}
}

// sweepUpstreamOrigins deletes the origin rows created before the lower
// bound of the oldest surviving runs partition. A child run that is older
// than that bound no longer exists, so its origin row is no longer read.
func sweepUpstreamOrigins(ctx context.Context, db maintDB) (int, error) {
	lowerBound, err := oldestRunsPartitionLowerBound(ctx, db)
	if err != nil {
		return 0, fmt.Errorf("resolve oldest runs partition: %w", err)
	}
	tag, err := db.Exec(ctx, `DELETE FROM varroa.upstream_origins WHERE created_at < $1`, lowerBound)
	if err != nil {
		return 0, fmt.Errorf("delete upstream origins older than the oldest runs partition: %w", err)
	}
	return int(tag.RowsAffected()), nil
}
