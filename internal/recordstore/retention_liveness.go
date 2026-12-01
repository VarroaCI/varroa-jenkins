package recordstore

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// RunLiveness carries the fields a Liveness implementation needs to
// judge whether a run's owning cell is still alive. Cluster and Tenant
// name the tenant_placements row, and CellInstance names the run's
// owning instance in that row.
//
// HeartbeatReceivedAt is the recorder's own receive time, never the
// pod's occurred_at. Each implementation compares it with the
// recorder's now, so a pod clock would add the skew between two
// machines to the answer.
//
// Status is the run's stored status. GenerationZero is true when the claim
// granted the run's intent under placement generation 0, so a controller
// with no cell role owns the run. runLivenessReading reads both.
type RunLiveness struct {
	RunID               string
	Cluster             string
	Namespace           string
	Cell                string
	Tenant              string
	CellInstance        string
	Status              string
	GenerationZero      bool
	HeartbeatReceivedAt *time.Time
	StartedAt           *time.Time
}

// Liveness answers whether the cell that owns a run is gone. The
// log-finalization sweep calls it for a run whose status is not
// terminal. PlacementLiveness is the implementation the recorder wires.
type Liveness interface {
	CellGone(ctx context.Context, run RunLiveness) (bool, error)
}

// PlacementLiveness is the Liveness the recorder wires. It reads
// varroa.tenant_placements and applies runLivenessReading, the same
// reading the interrupted-run sweep uses, so the log-finalization sweep
// and the interrupted-run sweep never disagree about whether a cell is
// gone.
type PlacementLiveness struct {
	pool *pgxpool.Pool
	// grace is the confirmed-gone grace the confirmed reading applies.
	grace time.Duration
	// Now returns the reference time. A nil Now defaults to time.Now, so
	// a test can pin it to a fixed instant.
	Now func() time.Time
}

// NewPlacementLiveness returns a PlacementLiveness over pool, with grace
// as the confirmed-gone grace.
func NewPlacementLiveness(pool *pgxpool.Pool, grace time.Duration) *PlacementLiveness {
	return &PlacementLiveness{pool: pool, grace: grace}
}

// CellGone implements Liveness. It answers gone only when a
// tenant_placements row exists for run's cluster and tenant, and a
// cell-liveness reading confirms run's owning cell instance is absent
// for that reading's own window. A RUNNING run that a controller with no
// cell role owns is gone only when that controller is silent, because
// its next pod resumes the build and the log from the volume.
func (p *PlacementLiveness) CellGone(ctx context.Context, run RunLiveness) (bool, error) {
	now := time.Now
	if p.Now != nil {
		now = p.Now
	}
	t := now()

	var anchor *time.Time
	switch {
	case run.HeartbeatReceivedAt != nil:
		anchor = run.HeartbeatReceivedAt
	case run.StartedAt != nil:
		anchor = run.StartedAt
	default:
		return false, nil
	}

	row, exists, err := readTenantPlacementLivenessRow(ctx, p.pool, run.Cluster, run.Tenant)
	if err != nil {
		return false, err
	}
	// Every reading but livenessAlive answers gone. The finalize sweep
	// writes no interrupted reason, so the seam needs no reading name.
	return runLivenessReading(t, *anchor, run.CellInstance, run.Status, run.GenerationZero, row, exists,
		p.grace) != livenessAlive, nil
}
