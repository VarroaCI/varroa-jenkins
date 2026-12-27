package recordstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ErrIntentMissing means no run_intents row exists for an ingest
// envelope's run_id. The store is written before the cell learns of the
// build, so this is a NAK-class condition: the claim may still be
// moments away, or retention already deleted an expired intent.
var ErrIntentMissing = errors.New("run_intents row is missing for this run_id")

// intentRow is the subset of run_intents an ingest write needs. Every
// ingest write reads cluster, namespace, tenant, job_path, cell, and
// created_at from this row rather than the envelope, because the ledger
// wrote them first (design commitment "store before cell"). buildNumber
// is the number the ledger currently grants the run; a run.started that
// reports a lower number from another instance describes a superseded
// grant.
type intentRow struct {
	runID        uuid.UUID
	createdAt    time.Time
	intentKey    string
	cluster      string
	namespace    string
	tenant       string
	jobPath      string
	cell         *string
	cellInstance *string
	buildNumber  *int64
	// placementGeneration is the placement generation the claim fence
	// granted the run under. A cell tenant's generation starts at one. A
	// controller with no cell role always claims under zero.
	placementGeneration int64
	// incarnation is the tenant incarnation that owned the placement when
	// the claim granted the run. A webhook delivery is stamped from it.
	incarnation string
	// scriptReplaced is true when the run did not read its script from the
	// definition of its job.
	scriptReplaced bool
	// startMarkedAt is the time of the start mark. It is nil while the item
	// of the run waits in the queue.
	startMarkedAt *time.Time
}

// loadIntent reads the run_intents row for runID inside tx and locks
// it for the rest of the transaction. The lock makes an ingest write
// wait for a claim that refreshes the same intent, so the write compares
// against the refreshed number and never writes a stale one back. A
// claim locks the tenant's placement row first and the intent row
// second; an ingest write locks the intent row first and never locks
// the placement row, so the two orders cannot form a cycle. It returns
// ErrIntentMissing when the row is absent.
func loadIntent(ctx context.Context, tx pgx.Tx, runID uuid.UUID) (*intentRow, error) {
	return scanIntent(tx.QueryRow(ctx, intentRowQuery+" FOR UPDATE", runID), runID)
}

// readIntent answers the same row as loadIntent and takes no lock. A caller
// that writes uses loadIntent.
func readIntent(ctx context.Context, tx pgx.Tx, runID uuid.UUID) (*intentRow, error) {
	return scanIntent(tx.QueryRow(ctx, intentRowQuery, runID), runID)
}

// intentRowQuery is the column list of loadIntent and readIntent, in the order
// that scanIntent expects.
const intentRowQuery = `
	SELECT created_at, intent_key, cluster, namespace, tenant, job_path, cell, cell_instance, build_number,
	       placement_generation, incarnation, script_replaced, start_marked_at
	FROM varroa.run_intents
	WHERE run_id = $1`

// scanIntent scans one intentRowQuery row. It answers ErrIntentMissing for no
// row.
func scanIntent(found pgx.Row, runID uuid.UUID) (*intentRow, error) {
	row := &intentRow{runID: runID}
	err := found.Scan(&row.createdAt, &row.intentKey, &row.cluster, &row.namespace,
		&row.tenant, &row.jobPath, &row.cell, &row.cellInstance, &row.buildNumber,
		&row.placementGeneration, &row.incarnation, &row.scriptReplaced, &row.startMarkedAt)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, ErrIntentMissing
	case err != nil:
		return nil, fmt.Errorf("load run_intents: %w", err)
	}
	return row, nil
}

// cellValue returns the intent's cell, or an empty string when it is
// null. runs.cell is NOT NULL; a granted claim always names a cell.
func (r *intentRow) cellValue() string {
	if r.cell == nil {
		return ""
	}
	return *r.cell
}

// cellInstanceValue returns the instance that owns the run, or an empty
// string when the intent names none. The mesh moves this column on a
// resume dispatch, so it answers the run's current owner and not its
// first one.
func (r *intentRow) cellInstanceValue() string {
	if r.cellInstance == nil {
		return ""
	}
	return *r.cellInstance
}
