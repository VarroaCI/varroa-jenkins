package recordstore

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
)

// duplicateLogSummary is the log summary that a duplicate mark of a run
// that never built writes: the log is final, complete, and holds no chunk.
var duplicateLogSummary = map[string]any{"finalized": true}

// requireDuplicateWithFinalLog fails the test unless the run of runID is
// DUPLICATE, holds an end time and the accepted keys, and holds exactly
// duplicateLogSummary as its log summary.
func requireDuplicateWithFinalLog(t *testing.T, db *sql.DB, runID string) {
	t.Helper()
	row := readCancelledRunRow(t, db, runID)
	if row.status != StatusDuplicate || !row.endedAt.Valid || !row.accepted {
		t.Fatalf("row = %+v, want DUPLICATE with an end time and the accepted keys", row)
	}
	requireLogSummary(t, row, duplicateLogSummary)
}

// TestDuplicateClaimFinalizesTheEmptyLog asserts the claim-side mark of a
// run that never builds writes a final, complete, and empty log summary.
func TestDuplicateClaimFinalizesTheEmptyLog(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	ledger := NewLedger(pool, nil)

	second := uuid.Must(uuid.NewV7())
	seedAcceptedTriggerRow(t, g, second, "upstream:dup-log-1:t0000")
	if row := readCancelledRunRow(t, db, second.String()); row.logSummary.Valid {
		t.Fatalf("queued accepted row log_summary = %s, want none", row.logSummary.String)
	}
	seedGrantedIntent(t, pool, "upstream:dup-log-1:t0000")

	req := newTestClaimRequest("upstream:dup-log-1:t0000", 0)
	req.RunID = second.String()
	if resp := ledger.Claim(context.Background(), req); resp.Decision != DecisionDuplicate {
		t.Fatalf("decision = %q, want duplicate", resp.Decision)
	}
	requireDuplicateWithFinalLog(t, db, second.String())
}

// TestDuplicateStartMarkFinalizesTheEmptyLog asserts the start mark of a
// run whose intent moved to another run writes the same log summary.
func TestDuplicateStartMarkFinalizesTheEmptyLog(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	ledger := NewLedger(pool, nil)

	req := newTestClaimRequest("manual:dup-log-mark", 1)
	mustGrant(t, ledger, req)
	seedAcceptedRunRow(t, db, req)
	mustGrant(t, ledger, repeatFrom(newTestClaimRequest(req.IntentKey, 2), "pod-b"))

	old := req
	old.PlacementGeneration = 2
	if resp := ledger.Claim(context.Background(), startMarkOf(old)); resp.Decision != DecisionDuplicate {
		t.Fatalf("want duplicate, got %+v", resp)
	}
	requireDuplicateWithFinalLog(t, db, req.RunID)
}

// TestAcceptedTriggerOfATakenKeyFinalizesTheEmptyLog asserts the accepted
// trigger that lands after another run took its intent key writes the
// same log summary, and a trigger of its own key writes none.
func TestAcceptedTriggerOfATakenKeyFinalizesTheEmptyLog(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)

	seedGrantedIntent(t, pool, "upstream:dup-log-2:t0000")
	second := uuid.Must(uuid.NewV7())
	seedAcceptedTriggerRow(t, g, second, "upstream:dup-log-2:t0000")
	requireDuplicateWithFinalLog(t, db, second.String())

	own := seedGrantedIntent(t, pool, "upstream:dup-log-3:t0000")
	seedAcceptedTriggerRow(t, g, own, "upstream:dup-log-3:t0000")
	row := readCancelledRunRow(t, db, own.String())
	if row.status != StatusQueued || row.logSummary.Valid {
		t.Fatalf("row = %+v, want QUEUED with no log summary", row)
	}
}

// TestNewerAcceptOfATakenKeyLeavesTheQueuedLogOpen asserts the conflict
// clause moves a QUEUED row to a newer accept and writes no log summary,
// also when another run already holds the intent key. The row can still
// build, so its log must stay open.
func TestNewerAcceptOfATakenKeyLeavesTheQueuedLogOpen(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	ctx := context.Background()
	key := "manual:dup-log-moved"

	runID := newTestUUIDv7String()
	first := newTriggerAcceptedEnvelope(t, runID, key)
	first.OccurredAt = first.OccurredAt.Add(-time.Minute)
	if _, err := g.Apply(ctx, first); err != nil {
		t.Fatalf("apply the first accept: %v", err)
	}
	seedGrantedIntent(t, pool, key)

	second := newTriggerAcceptedEnvelope(t, runID, key)
	second.Cell, second.CellInstance = "cell-b", "pod-b"
	if _, err := g.Apply(ctx, second); err != nil {
		t.Fatalf("apply the second accept: %v", err)
	}
	assertAcceptedRow(t, db, runID, "cell-b", "pod-b")
	if row := readCancelledRunRow(t, db, runID); row.logSummary.Valid || row.endedAt.Valid {
		t.Fatalf("row = %+v, want no log summary and no end time on a moved queued row", row)
	}
}

// TestRunStartedAfterADuplicateMarkOpensTheLogOfTheBuild asserts a real
// run.started for a DUPLICATE row that never built removes the final log
// summary with the accepted keys, so the log of the real build stays open.
// The accepted trigger lands while another run holds the key, and a claim
// at a higher generation then moves the key to this run.
func TestRunStartedAfterADuplicateMarkOpensTheLogOfTheBuild(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	ledger := NewLedger(pool, nil)
	ctx := context.Background()
	key := "manual:dup-log-started"

	mustGrant(t, ledger, newTestClaimRequest(key, 1))
	second := uuid.Must(uuid.NewV7())
	seedAcceptedTriggerRow(t, g, second, key)
	requireDuplicateWithFinalLog(t, db, second.String())

	transfer := newTestClaimRequest(key, 2)
	transfer.RunID = second.String()
	mustGrant(t, ledger, transfer)

	number := int64(1)
	if _, err := g.Apply(ctx, newTestEnvelope(t, second, key, KindRunStarted,
		RunStartedPayload{BuildNumber: &number})); err != nil {
		t.Fatalf("apply run.started: %v", err)
	}
	row := readCancelledRunRow(t, db, second.String())
	if row.status != StatusRunning || row.endedAt.Valid || row.accepted {
		t.Fatalf("row = %+v, want RUNNING with no end time and no accepted keys", row)
	}
	if row.logSummary.Valid {
		t.Fatalf("log_summary = %s, want none after the supersede", row.logSummary.String)
	}

	if _, err := g.Apply(ctx, newTestEnvelope(t, second, key, KindRunLog,
		map[string]any{"finalized": false, "chunk_count": 2})); err != nil {
		t.Fatalf("apply run.log: %v", err)
	}
	var finalized sql.NullString
	if err := db.QueryRow(`SELECT payload->'log_summary'->>'finalized' FROM varroa.runs WHERE run_id = $1::uuid`,
		second.String()).Scan(&finalized); err != nil {
		t.Fatalf("read finalized: %v", err)
	}
	if finalized.String == "true" {
		t.Fatal("the log of the real build reads finalized, want it open")
	}
}

// TestDuplicateBackstopKeepsTheLogOfTheBuildOpen asserts the duplicate
// backstop writes no log summary. Its run has a build, and that build's
// own log events finalize the log.
func TestDuplicateBackstopKeepsTheLogOfTheBuildOpen(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	ctx := context.Background()

	revision := "abc123"
	for i, key := range []string{"api:dup-log-a", "api:dup-log-b"} {
		runID := seedGrantedIntent(t, pool, key)
		number := int64(i + 1)
		if _, err := g.Apply(ctx, newTestEnvelope(t, runID, key, KindRunStarted,
			RunStartedPayload{BuildNumber: &number, SCMRevision: &revision})); err != nil {
			t.Fatalf("apply run.started %s: %v", key, err)
		}
		if i == 0 {
			continue
		}
		row := readCancelledRunRow(t, db, runID.String())
		if row.status != StatusDuplicate || row.accepted || row.logSummary.Valid {
			t.Fatalf("row = %+v, want DUPLICATE with no accepted keys and no log summary", row)
		}
	}
}

// TestFinalizeStaleLogsSkipsADuplicateRunThatNeverBuilt asserts the
// log-finalization sweep leaves the log summary of a DUPLICATE run that
// never built alone, long after the mark, so the run never reads
// not-finalized.
func TestFinalizeStaleLogsSkipsADuplicateRunThatNeverBuilt(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	ctx := context.Background()

	seedGrantedIntent(t, pool, "upstream:dup-log-4:t0000")
	second := uuid.Must(uuid.NewV7())
	seedAcceptedTriggerRow(t, g, second, "upstream:dup-log-4:t0000")

	n, err := finalizeStaleLogs(ctx, pool, HeartbeatLiveness{}, nil, time.Minute, time.Now().UTC().Add(2*time.Hour))
	if err != nil {
		t.Fatalf("finalizeStaleLogs: %v", err)
	}
	if n != 0 {
		t.Fatalf("finalizeStaleLogs finalized %d runs, want 0", n)
	}
	requireDuplicateWithFinalLog(t, db, second.String())
}
