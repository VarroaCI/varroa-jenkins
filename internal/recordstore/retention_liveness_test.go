package recordstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"
)

// heartbeatGoneAfter is the heartbeat age at which HeartbeatLiveness
// reports a run's owning cell gone.
const heartbeatGoneAfter = 15 * time.Minute

// HeartbeatLiveness is a test double of Liveness that reads no
// tenant_placements row. A finalize sweep test passes it when the test
// needs a gone answer from heartbeat age alone. The cell is gone when
// HeartbeatReceivedAt is older than heartbeatGoneAfter, or when it is
// nil and StartedAt is older than heartbeatGoneAfter. It compares with
// time.Now.
type HeartbeatLiveness struct{}

// CellGone reports whether run's owning cell is gone, by heartbeat age
// alone.
func (HeartbeatLiveness) CellGone(_ context.Context, run RunLiveness) (bool, error) {
	cutoff := time.Now().Add(-heartbeatGoneAfter)

	if run.HeartbeatReceivedAt != nil {
		return run.HeartbeatReceivedAt.Before(cutoff), nil
	}
	if run.StartedAt != nil {
		return run.StartedAt.Before(cutoff), nil
	}
	return false, nil
}

// seedTenantPlacementLiveness inserts one tenant_placements row on
// testCluster/testTenant with the cell-liveness signal columns a
// PlacementLiveness test needs. It leaves the seed columns
// (rehydrated_instance, pending_jobs) at their defaults, because a
// liveness test never reads them.
func seedTenantPlacementLiveness(t *testing.T, db *sql.DB, cellInstance string,
	cellAlive bool, cellAliveAt, cellLastSeenAt *time.Time, dead []TenantSyncDeadInstance) {
	t.Helper()
	if dead == nil {
		dead = []TenantSyncDeadInstance{}
	}
	deadJSON, err := json.Marshal(dead)
	if err != nil {
		t.Fatalf("marshal dead instances: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO varroa.tenant_placements
			(cluster, tenant, cell_instance, cell_alive, cell_alive_at, cell_last_seen_at, dead_instances)
		VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb)
	`, testCluster, testTenant, cellInstance, cellAlive, cellAliveAt, cellLastSeenAt, string(deadJSON)); err != nil {
		t.Fatalf("seed tenant placement liveness row: %v", err)
	}
}

// TestPlacementLivenessDeadInstanceGone asserts CellGone answers true for
// a run whose owning instance appears in dead_instances with a
// last_seen_at past the moved window.
func TestPlacementLivenessDeadInstanceGone(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)

	past := time.Now().Add(-6 * time.Minute)
	seedTenantPlacementLiveness(t, db, "pod-new", true, nil, nil,
		[]TenantSyncDeadInstance{{Instance: "pod-old", LastSeenAt: past}})

	liveness := NewPlacementLiveness(pool, testGrace)
	oldHeartbeat := past
	gone, err := liveness.CellGone(context.Background(), RunLiveness{
		Cluster: testCluster, Tenant: testTenant, CellInstance: "pod-old", HeartbeatReceivedAt: &oldHeartbeat,
	})
	if err != nil {
		t.Fatalf("CellGone: %v", err)
	}
	if !gone {
		t.Fatal("want gone: the owning instance is confirmed dead past the moved window")
	}
}

// TestPlacementLivenessChangedInstanceAloneAnswersNotGone asserts CellGone
// answers false for a run whose instance changed but was never confirmed
// dead.
func TestPlacementLivenessChangedInstanceAloneAnswersNotGone(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)

	seedTenantPlacementLiveness(t, db, "pod-new", true, nil, nil, nil)

	liveness := NewPlacementLiveness(pool, testGrace)
	oldHeartbeat := time.Now().Add(-20 * time.Minute)
	gone, err := liveness.CellGone(context.Background(), RunLiveness{
		Cluster: testCluster, Tenant: testTenant, CellInstance: "pod-old", HeartbeatReceivedAt: &oldHeartbeat,
	})
	if err != nil {
		t.Fatalf("CellGone: %v", err)
	}
	if gone {
		t.Fatal("want not gone: a changed placement alone is not a reading")
	}
}

// TestFinalizeStaleLogsSeesPlacementLivenessAnswer asserts the
// log-finalization sweep, driven by PlacementLiveness, closes a RUNNING
// run whose placement row reports its owning cell instance dead. The
// interrupted-run sweep reaches the same answer.
func TestFinalizeStaleLogsSeesPlacementLivenessAnswer(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)

	runID := startRunForFinalize(t, pool, "manual:"+newTestUUIDv7String())
	// startRunForFinalize's claim runs on testCluster/testTenant/cell-a/pod-a
	// (newTestClaimRequest's fixed coordinates). 17 minutes clears both the
	// silent reading's 15-minute window and stays inside the 20-minute
	// cell_alive_at staleness bound, with margin either side for the time
	// PlacementLiveness's own time.Now() call takes to run.
	past := time.Now().Add(-17 * time.Minute)
	seedTenantPlacementLiveness(t, db, "pod-a", false, &past, &past, nil)
	if _, err := db.Exec(`UPDATE varroa.runs SET heartbeat_received_at = $1 WHERE run_id = $2`, past, runID); err != nil {
		t.Fatalf("stamp heartbeat_received_at: %v", err)
	}

	liveness := NewPlacementLiveness(pool, testGrace)
	finalized, err := finalizeStaleLogs(context.Background(), pool, liveness, nil, time.Minute, time.Now())
	if err != nil {
		t.Fatalf("finalizeStaleLogs: %v", err)
	}
	if finalized != 1 {
		t.Fatalf("want one run finalized, got %d", finalized)
	}

	found, isFinalized := readLogSummaryFinalized(t, db, runID)
	if !found || !isFinalized {
		t.Fatalf("want the run's log summary finalized, found=%v finalized=%v", found, isFinalized)
	}
}

// TestPlacementLivenessReadsTheReceiveStamp asserts the Liveness the
// recorder wires judges a run by the recorder's receive stamp,
// not by the pod's own occurred_at. The run's pod reports a heartbeat one
// minute old, and the recorder received nothing for 17 minutes.
func TestPlacementLivenessReadsTheReceiveStamp(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)

	now := time.Now()
	fresh := now.Add(-time.Minute)
	past := now.Add(-17 * time.Minute)
	seedTenantPlacementLiveness(t, db, "pod-a", false, &past, &past, nil)

	liveness := NewPlacementLiveness(pool, testGrace)
	gone, err := liveness.CellGone(context.Background(), RunLiveness{
		Cluster: testCluster, Tenant: testTenant, CellInstance: "pod-a",
		HeartbeatReceivedAt: &past, StartedAt: &fresh,
	})
	if err != nil {
		t.Fatalf("CellGone: %v", err)
	}
	if !gone {
		t.Fatal("CellGone = false for a receive stamp 17 minutes old, want true")
	}

	// The mirror case: the recorder heard from the cell a minute ago.
	gone, err = liveness.CellGone(context.Background(), RunLiveness{
		Cluster: testCluster, Tenant: testTenant, CellInstance: "pod-a",
		HeartbeatReceivedAt: &fresh, StartedAt: &past,
	})
	if err != nil {
		t.Fatalf("CellGone: %v", err)
	}
	if gone {
		t.Fatal("CellGone = true for a receive stamp one minute old, want false")
	}
}
