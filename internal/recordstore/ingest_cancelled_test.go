package recordstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// newRunCancelledEnvelope returns a run.cancelled envelope for the run of
// req, sent by the cell that seedAcceptedRunRow names.
func newRunCancelledEnvelope(t *testing.T, req ClaimRequest, actor string) IngestEnvelope {
	t.Helper()
	return newTestEnvelope(t, uuid.MustParse(req.RunID), "", KindRunCancelled, RunCancelledPayload{Actor: actor})
}

// cancelledRunRow is the part of a runs row a queued cancel writes.
type cancelledRunRow struct {
	status      string
	result      sql.NullString
	endedAt     sql.NullTime
	startedAt   sql.NullTime
	durationMs  sql.NullInt64
	buildNumber sql.NullInt64
	cancelledBy sql.NullString
	accepted    bool
	// logSummary is the text of payload->'log_summary', or NULL when the
	// row holds no summary.
	logSummary sql.NullString
}

// readCancelledRunRow reads the run of runID.
func readCancelledRunRow(t *testing.T, db *sql.DB, runID string) cancelledRunRow {
	t.Helper()
	var row cancelledRunRow
	if err := db.QueryRow(`
		SELECT status, result, ended_at, started_at, duration_ms, build_number, cancelled_by,
		       COALESCE(payload ? 'accepted_at', false), payload->'log_summary'
		FROM varroa.runs WHERE run_id = $1::uuid
	`, runID).Scan(&row.status, &row.result, &row.endedAt, &row.startedAt, &row.durationMs,
		&row.buildNumber, &row.cancelledBy, &row.accepted, &row.logSummary); err != nil {
		t.Fatalf("read run %s: %v", runID, err)
	}
	return row
}

// cancelledLogSummary is the log summary a queued cancel writes: the log
// is final, complete, and holds no chunk.
var cancelledLogSummary = map[string]any{"finalized": true}

// requireLogSummary fails the test unless row holds exactly want as its
// log summary.
func requireLogSummary(t *testing.T, row cancelledRunRow, want map[string]any) {
	t.Helper()
	if !row.logSummary.Valid {
		t.Fatalf("log_summary is absent, want %v", want)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(row.logSummary.String), &got); err != nil {
		t.Fatalf("decode log_summary %q: %v", row.logSummary.String, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("log_summary = %v, want %v", got, want)
	}
}

// seedWaitRow writes the wait row of req's run, as a capped claim does.
func seedWaitRow(t *testing.T, db *sql.DB, req ClaimRequest) {
	t.Helper()
	if _, err := db.Exec(`
		INSERT INTO varroa.run_waits
			(run_id, cluster, namespace, tenant, job_path, cell, cap_kind, cap_name, cap_max, running)
		VALUES ($1::uuid, $2, $3, $4, $5, 'cell-a', 'tenant', 'builds', 1, 1)
	`, req.RunID, testCluster, testNamespace, testTenant, testJobPath); err != nil {
		t.Fatalf("seed wait row: %v", err)
	}
}

// ageAcceptedRun moves the accepted time of req's run back by age, so the
// claim expiry can end it.
func ageAcceptedRun(t *testing.T, db *sql.DB, req ClaimRequest, age time.Duration) {
	t.Helper()
	if _, err := db.Exec(`
		UPDATE varroa.runs
		   SET payload = payload || jsonb_build_object('accepted_at', now() - make_interval(secs => $2))
		 WHERE run_id = $1::uuid
	`, req.RunID, age.Seconds()); err != nil {
		t.Fatalf("age accepted run: %v", err)
	}
}

// TestApplyRunCancelledEndsTheQueuedRun asserts a queued cancel ends the
// run at once as ABORTED, names the actor, writes no start, no duration,
// and no build number, keeps the accepted keys, finalizes an empty and
// complete log, and clears the wait row.
func TestApplyRunCancelledEndsTheQueuedRun(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	notifier, sent, _ := newCaptureNotifier(t)
	defer notifier.Close()
	g := NewIngester(pool, nil, nil)
	g.SetRunNotifier(notifier)
	req := newTestClaimRequest("manual:"+newTestUUIDv7String(), 0)
	seedAcceptedRunRow(t, db, req)
	seedWaitRow(t, db, req)

	env := newRunCancelledEnvelope(t, req, "alice")
	res, err := g.Apply(context.Background(), env)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !res.RunCancelledStored || !res.RunCancelledWaitCleared {
		t.Fatalf("result = %+v, want a stored end and a cleared wait", res)
	}

	row := readCancelledRunRow(t, db, req.RunID)
	if row.status != StatusCompleted || row.result.String != "ABORTED" {
		t.Fatalf("status/result = %s/%s, want COMPLETED/ABORTED", row.status, row.result.String)
	}
	if !row.endedAt.Valid || !row.endedAt.Time.Equal(env.OccurredAt) {
		t.Fatalf("ended_at = %v, want %v", row.endedAt, env.OccurredAt)
	}
	if row.startedAt.Valid || row.durationMs.Valid || row.buildNumber.Valid {
		t.Fatalf("a cancelled queued run must hold no start, duration, or build number: %+v", row)
	}
	if row.cancelledBy.String != "alice" {
		t.Fatalf("cancelled_by = %v, want alice", row.cancelledBy)
	}
	if !row.accepted {
		t.Fatal("the end must keep the accepted keys, so the row records no build")
	}
	requireLogSummary(t, row, cancelledLogSummary)
	if got := waitRowCount(t, db, req.RunID); got != 0 {
		t.Fatalf("wait rows = %d, want 0", got)
	}

	notifier.now = func() time.Time { return notifyClockStart.Add(2 * notifier.interval) }
	flushRun(notifier, env.RunID)
	var runs, waits int
	for i := 0; i < sent.count(); i++ {
		got := sent.payload(i)
		switch got.Kind {
		case "run":
			runs++
			if got.Status != StatusCompleted || got.Result != "ABORTED" {
				t.Fatalf("run notification = %+v, want COMPLETED ABORTED", got)
			}
		case "wait":
			waits++
			if got.State != WaitStateCleared {
				t.Fatalf("wait notification = %+v, want cleared", got)
			}
		}
	}
	if runs != 1 || waits != 1 {
		t.Fatalf("published %d run and %d wait notifications, want 1 and 1", runs, waits)
	}
}

// TestApplyRunCancelledWithNoActorStoresNoCanceller asserts an empty
// actor ends the run and stores a NULL canceller.
func TestApplyRunCancelledWithNoActorStoresNoCanceller(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	req := newTestClaimRequest("manual:"+newTestUUIDv7String(), 0)
	seedAcceptedRunRow(t, db, req)

	res, err := g.Apply(context.Background(), newRunCancelledEnvelope(t, req, ""))
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !res.RunCancelledStored || res.RunCancelledWaitCleared {
		t.Fatalf("result = %+v, want a stored end and no wait row", res)
	}
	row := readCancelledRunRow(t, db, req.RunID)
	if row.result.String != "ABORTED" || row.cancelledBy.Valid {
		t.Fatalf("result/cancelled_by = %v/%v, want ABORTED and NULL", row.result, row.cancelledBy)
	}
}

// TestApplyRunCancelledChangesNoOtherRow asserts the guard: an envelope
// from another cell, tenant, job, or cluster, and a row that is not a
// QUEUED row that records no build, each change nothing.
func TestApplyRunCancelledChangesNoOtherRow(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	ctx := context.Background()

	req := newTestClaimRequest("manual:"+newTestUUIDv7String(), 0)
	seedAcceptedRunRow(t, db, req)
	for name, mutate := range map[string]func(*IngestEnvelope){
		"cell":      func(e *IngestEnvelope) { e.Cell = "cell-b" },
		"namespace": func(e *IngestEnvelope) { e.Namespace = "other-namespace" },
		"tenant":    func(e *IngestEnvelope) { e.Tenant = "other-tenant" },
		"job":       func(e *IngestEnvelope) { e.JobPath = testTenant + "/other-job" },
		"cluster":   func(e *IngestEnvelope) { e.Cluster = "member-b" },
	} {
		env := newRunCancelledEnvelope(t, req, "mallory")
		mutate(&env)
		res, err := g.Apply(ctx, env)
		if err != nil {
			t.Fatalf("%s: Apply: %v", name, err)
		}
		if res.RunCancelledStored {
			t.Fatalf("%s: ended a run the envelope's cell does not hold", name)
		}
	}
	if row := readCancelledRunRow(t, db, req.RunID); row.status != StatusQueued {
		t.Fatalf("status = %s, want QUEUED", row.status)
	}

	running := newTestClaimRequest("manual:"+newTestUUIDv7String(), 0)
	seedRunningRun(t, pool, running)
	res, err := g.Apply(ctx, newRunCancelledEnvelope(t, running, "alice"))
	if err != nil {
		t.Fatalf("running: Apply: %v", err)
	}
	if res.RunCancelledStored {
		t.Fatal("a queued cancel ended a RUNNING run")
	}
	if row := readCancelledRunRow(t, db, running.RunID); row.status != StatusRunning || row.result.Valid {
		t.Fatalf("running run = %+v, want RUNNING with no result", row)
	}
}

// TestRunCancelledAndClaimExpiryKeepTheFirstTerminalWrite asserts the
// ordering rule in both orders: a claim-expired run stays TRIGGER_FAILED
// after a late queued cancel, and a cancelled run stays ABORTED after a
// later claim-expiry round.
func TestRunCancelledAndClaimExpiryKeepTheFirstTerminalWrite(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	ctx := context.Background()

	expired := newTestClaimRequest("manual:"+newTestUUIDv7String(), 0)
	seedAcceptedRunRow(t, db, expired)
	ageAcceptedRun(t, db, expired, 2*time.Hour)
	if marked, err := ExpireUnclaimedRuns(ctx, pool, nil, nil, nil, time.Now(), nil); err != nil || marked != 1 {
		t.Fatalf("ExpireUnclaimedRuns = %d, %v; want 1", marked, err)
	}
	res, err := g.Apply(ctx, newRunCancelledEnvelope(t, expired, "alice"))
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if res.RunCancelledStored {
		t.Fatal("a queued cancel overwrote a claim-expired run")
	}
	if row := readCancelledRunRow(t, db, expired.RunID); row.result.String != ResultTriggerFailed || row.cancelledBy.Valid {
		t.Fatalf("claim-expired run = %+v, want TRIGGER_FAILED with no canceller", row)
	}

	cancelled := newTestClaimRequest("manual:"+newTestUUIDv7String(), 0)
	seedAcceptedRunRow(t, db, cancelled)
	if res, err := g.Apply(ctx, newRunCancelledEnvelope(t, cancelled, "alice")); err != nil || !res.RunCancelledStored {
		t.Fatalf("Apply = %+v, %v; want a stored end", res, err)
	}
	ageAcceptedRun(t, db, cancelled, 2*time.Hour)
	if marked, err := ExpireUnclaimedRuns(ctx, pool, nil, nil, nil, time.Now(), nil); err != nil || marked != 0 {
		t.Fatalf("ExpireUnclaimedRuns = %d, %v; want 0", marked, err)
	}
	if row := readCancelledRunRow(t, db, cancelled.RunID); row.result.String != "ABORTED" {
		t.Fatalf("cancelled run = %+v, want ABORTED after the claim-expiry round", row)
	}
}

// TestRunCancelledRacesClaimExpiry runs a queued cancel and a claim-expiry
// round at the same time on one old queued run. Exactly one of the two
// ends it, and the row holds that writer's result.
func TestRunCancelledRacesClaimExpiry(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	ctx := context.Background()

	for i := 0; i < 10; i++ {
		req := newTestClaimRequest("manual:"+newTestUUIDv7String(), 0)
		seedAcceptedRunRow(t, db, req)
		ageAcceptedRun(t, db, req, 2*time.Hour)

		var (
			wg      sync.WaitGroup
			res     ApplyResult
			applyEr error
			marked  int
			markEr  error
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			res, applyEr = g.Apply(ctx, newRunCancelledEnvelope(t, req, "alice"))
		}()
		go func() {
			defer wg.Done()
			marked, markEr = ExpireUnclaimedRuns(ctx, pool, nil, nil, nil, time.Now(), nil)
		}()
		wg.Wait()
		if applyEr != nil || markEr != nil {
			t.Fatalf("round %d: Apply %v, ExpireUnclaimedRuns %v", i, applyEr, markEr)
		}
		if res.RunCancelledStored == (marked == 1) {
			t.Fatalf("round %d: cancel stored %v, expiry marked %d; want exactly one writer", i, res.RunCancelledStored, marked)
		}
		row := readCancelledRunRow(t, db, req.RunID)
		want := ResultTriggerFailed
		if res.RunCancelledStored {
			want = "ABORTED"
		}
		if row.status != StatusCompleted || row.result.String != want {
			t.Fatalf("round %d: row = %+v, want COMPLETED/%s", i, row, want)
		}
	}
}

// TestRunCancelledRacesRunStarted applies a queued cancel and the owner's
// run.started at the same time. Whatever the order, the row ends RUNNING
// with no result, no canceller, and no log summary, because a real start
// supersedes a row that records no build.
func TestRunCancelledRacesRunStarted(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	ledger := NewLedger(pool, nil)
	ctx := context.Background()

	for i := 0; i < 10; i++ {
		req := newTestClaimRequest("manual:"+newTestUUIDv7String(), 0)
		mustGrant(t, ledger, req)
		seedAcceptedRunRow(t, db, req)
		number := int64(i + 1)
		started := newTestEnvelope(t, uuid.MustParse(req.RunID), req.IntentKey, KindRunStarted,
			RunStartedPayload{BuildNumber: &number})

		var (
			wg               sync.WaitGroup
			cancelErr, stErr error
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, cancelErr = g.Apply(ctx, newRunCancelledEnvelope(t, req, "alice"))
		}()
		go func() {
			defer wg.Done()
			_, stErr = g.Apply(ctx, started)
		}()
		wg.Wait()
		if cancelErr != nil || stErr != nil {
			t.Fatalf("round %d: cancel %v, started %v", i, cancelErr, stErr)
		}
		row := readCancelledRunRow(t, db, req.RunID)
		if row.status != StatusRunning || row.result.Valid || row.endedAt.Valid || row.cancelledBy.Valid || row.accepted {
			t.Fatalf("round %d: row = %+v, want RUNNING with no result, end, canceller, or accepted keys", i, row)
		}
		if row.logSummary.Valid {
			t.Fatalf("round %d: log_summary = %s, want none for a build that started", i, row.logSummary.String)
		}
	}
}

// TestRunStartedAfterACancelOpensTheLogOfTheBuild asserts a run.started
// that arrives after a queued cancel removes the cancel's finalized log
// summary, so a later run.log of the real build leaves its log open.
func TestRunStartedAfterACancelOpensTheLogOfTheBuild(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	ledger := NewLedger(pool, nil)
	ctx := context.Background()

	req := newTestClaimRequest("manual:"+newTestUUIDv7String(), 0)
	mustGrant(t, ledger, req)
	seedAcceptedRunRow(t, db, req)
	if res, err := g.Apply(ctx, newRunCancelledEnvelope(t, req, "alice")); err != nil || !res.RunCancelledStored {
		t.Fatalf("Apply = %+v, %v; want a stored end", res, err)
	}
	requireLogSummary(t, readCancelledRunRow(t, db, req.RunID), cancelledLogSummary)

	runID := uuid.MustParse(req.RunID)
	number := int64(1)
	if _, err := g.Apply(ctx, newTestEnvelope(t, runID, req.IntentKey, KindRunStarted,
		RunStartedPayload{BuildNumber: &number})); err != nil {
		t.Fatalf("apply run.started: %v", err)
	}
	row := readCancelledRunRow(t, db, req.RunID)
	if row.status != StatusRunning || row.result.Valid || row.accepted {
		t.Fatalf("row = %+v, want RUNNING with no result and no accepted keys", row)
	}
	if row.logSummary.Valid {
		t.Fatalf("log_summary = %s, want none after the supersede", row.logSummary.String)
	}

	if _, err := g.Apply(ctx, newTestEnvelope(t, runID, req.IntentKey, KindRunLog,
		map[string]any{"finalized": false, "chunk_count": 2})); err != nil {
		t.Fatalf("apply run.log: %v", err)
	}
	var finalized sql.NullString
	if err := db.QueryRow(`SELECT payload->'log_summary'->>'finalized' FROM varroa.runs WHERE run_id = $1::uuid`,
		req.RunID).Scan(&finalized); err != nil {
		t.Fatalf("read finalized: %v", err)
	}
	if finalized.String == "true" {
		t.Fatal("the log of the real build reads finalized, want it open")
	}
}

// TestFinalizeStaleLogsSkipsACancelledQueuedRun asserts the
// log-finalization sweep leaves the log summary of a cancelled queued run
// alone, long after the cancel, so the run never reads not-finalized.
func TestFinalizeStaleLogsSkipsACancelledQueuedRun(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	ctx := context.Background()

	req := newTestClaimRequest("manual:"+newTestUUIDv7String(), 0)
	seedAcceptedRunRow(t, db, req)
	if res, err := g.Apply(ctx, newRunCancelledEnvelope(t, req, "alice")); err != nil || !res.RunCancelledStored {
		t.Fatalf("Apply = %+v, %v; want a stored end", res, err)
	}

	n, err := finalizeStaleLogs(ctx, pool, HeartbeatLiveness{}, nil, time.Minute, time.Now().UTC().Add(2*time.Hour))
	if err != nil {
		t.Fatalf("finalizeStaleLogs: %v", err)
	}
	if n != 0 {
		t.Fatalf("finalizeStaleLogs finalized %d runs, want 0", n)
	}
	requireLogSummary(t, readCancelledRunRow(t, db, req.RunID), cancelledLogSummary)
}

// TestClaimAndStartMarkOfACancelledRunAnswerDuplicate asserts the fence: a
// claim for a run that a queued cancel ended answers duplicate and writes
// no intent and no wait row, and a start mark of a granted intent of such
// a run answers duplicate and stores no mark.
func TestClaimAndStartMarkOfACancelledRunAnswerDuplicate(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	seedCapPolicy(t, db, capTenantLimitOne)
	g := NewIngester(pool, nil, nil)
	ledger := NewLedger(pool, nil)
	ctx := context.Background()

	unclaimed := newTestClaimRequest("manual:"+newTestUUIDv7String(), 0)
	seedAcceptedRunRow(t, db, unclaimed)
	if res, err := g.Apply(ctx, newRunCancelledEnvelope(t, unclaimed, "alice")); err != nil || !res.RunCancelledStored {
		t.Fatalf("Apply = %+v, %v; want a stored end", res, err)
	}
	resp := ledger.Claim(ctx, unclaimed)
	if resp.Decision != DecisionDuplicate || resp.RunID != unclaimed.RunID {
		t.Fatalf("claim = %+v, want duplicate for run %s", resp, unclaimed.RunID)
	}
	if n := intentCount(t, db, unclaimed.IntentKey); n != 0 {
		t.Fatalf("a claim of a cancelled run wrote %d intents, want 0", n)
	}
	if n := waitRowCount(t, db, unclaimed.RunID); n != 0 {
		t.Fatalf("a claim of a cancelled run wrote %d wait rows, want 0", n)
	}

	granted := newTestClaimRequest("manual:"+newTestUUIDv7String(), 0)
	mustGrant(t, ledger, granted)
	seedAcceptedRunRow(t, db, granted)
	if res, err := g.Apply(ctx, newRunCancelledEnvelope(t, granted, "alice")); err != nil || !res.RunCancelledStored {
		t.Fatalf("Apply = %+v, %v; want a stored end", res, err)
	}
	if resp := ledger.Claim(ctx, startMarkOf(granted)); resp.Decision != DecisionDuplicate {
		t.Fatalf("start mark = %+v, want duplicate", resp)
	}
	if at := readStartMarkedAt(t, db, granted.IntentKey); at != nil {
		t.Fatalf("start_marked_at = %v, want none", at)
	}
	if resp := ledger.Claim(ctx, granted); resp.Decision != DecisionDuplicate {
		t.Fatalf("repeat claim = %+v, want duplicate", resp)
	}
}

// TestRunCancelledRacesClaim runs a queued cancel and a claim of the same
// run at the same time. Whatever the order, the start mark that follows
// never answers granted, so the run never builds.
func TestRunCancelledRacesClaim(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	ledger := NewLedger(pool, nil)
	ctx := context.Background()

	for i := 0; i < 10; i++ {
		req := newTestClaimRequest("manual:"+newTestUUIDv7String(), 0)
		seedAcceptedRunRow(t, db, req)

		var (
			wg        sync.WaitGroup
			res       ApplyResult
			cancelErr error
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			res, cancelErr = g.Apply(ctx, newRunCancelledEnvelope(t, req, "alice"))
		}()
		go func() {
			defer wg.Done()
			_ = ledger.Claim(ctx, req)
		}()
		wg.Wait()
		if cancelErr != nil || !res.RunCancelledStored {
			t.Fatalf("round %d: cancel = %+v, %v; want a stored end", i, res, cancelErr)
		}
		if resp := ledger.Claim(ctx, startMarkOf(req)); resp.Decision == DecisionGranted {
			t.Fatalf("round %d: start mark of a cancelled run = %+v, want no grant", i, resp)
		}
	}
}

// TestCancelledRunHoldsNoCapSlot asserts a granted intent of a cancelled
// run frees its concurrency slot at once.
func TestCancelledRunHoldsNoCapSlot(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	seedCapPolicy(t, db, capTenantLimitOne)
	g := NewIngester(pool, nil, nil)
	ledger := NewLedger(pool, nil)
	ctx := context.Background()

	first := newTestClaimRequest("manual:"+newTestUUIDv7String(), 0)
	mustGrant(t, ledger, first)
	seedAcceptedRunRow(t, db, first)

	second := newTestClaimRequest("manual:"+newTestUUIDv7String(), 0)
	if resp := ledger.Claim(ctx, second); resp.ReasonCode != ReasonCapped {
		t.Fatalf("second claim = %+v, want CAPPED while the first run holds the slot", resp)
	}

	if res, err := g.Apply(ctx, newRunCancelledEnvelope(t, first, "alice")); err != nil || !res.RunCancelledStored {
		t.Fatalf("Apply = %+v, %v; want a stored end", res, err)
	}
	if resp := ledger.Claim(ctx, second); resp.Decision != DecisionGranted {
		t.Fatalf("second claim = %+v, want granted after the cancel", resp)
	}
}

// TestCrossTenantStatusReadsACancelledQueuedRun asserts a caller that polls
// by intent key reads a run that a queued cancel ended before its first
// claim as completed with the result ABORTED.
func TestCrossTenantStatusReadsACancelledQueuedRun(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	ctx := context.Background()

	req := newTestClaimRequest("upstream:"+newTestUUIDv7String()+":s1", 0)
	seedAcceptedRunRow(t, db, req)
	if _, _, found, err := readCrossTenantRunOfKey(ctx, pool, testKeyOwner, req.IntentKey); err != nil || found {
		t.Fatalf("read before the cancel: found %v, %v; want a pending run", found, err)
	}

	if res, err := g.Apply(ctx, newRunCancelledEnvelope(t, req, "alice")); err != nil || !res.RunCancelledStored {
		t.Fatalf("Apply = %+v, %v; want a stored end", res, err)
	}
	runID, rec, found, err := readCrossTenantRunOfKey(ctx, pool, testKeyOwner, req.IntentKey)
	if err != nil || !found || runID != req.RunID {
		t.Fatalf("read after the cancel = %s, %v, %v; want run %s", runID, found, err, req.RunID)
	}
	if got := crossTenantRunState(rec); got != CrossTenantStateCompleted || rec.result == nil || *rec.result != "ABORTED" {
		t.Fatalf("state %s result %v, want completed ABORTED", got, rec.result)
	}
	if rec.tenant != testTenant || rec.jobPath != testJobPath {
		t.Fatalf("tenant/job = %s/%s", rec.tenant, rec.jobPath)
	}
}
