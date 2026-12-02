package recordstore

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestHandleRunDismissRefusesAMalformedRequest asserts a request with no
// valid run id or no actor answers invalid_request before any database
// call, so the test needs no Postgres.
func TestHandleRunDismissRefusesAMalformedRequest(t *testing.T) {
	t.Parallel()
	logger := slog.New(slog.DiscardHandler)
	for name, body := range map[string]string{
		"not json":    `{`,
		"bad run id":  `{"run_id":"nope","actor":"alice"}`,
		"no actor":    `{"run_id":"` + uuid.NewString() + `"}`,
		"empty input": `{}`,
	} {
		var resp RunDismissResponse
		if err := json.Unmarshal(handleRunDismiss(nil, nil, logger, []byte(body)), &resp); err != nil {
			t.Fatalf("%s: decode reply: %v", name, err)
		}
		if resp.Error != RunDismissErrInvalidRequest || resp.Changed {
			t.Errorf("%s: reply = %+v, want invalid_request and no change", name, resp)
		}
	}
}

// TestDismissRunKeepsTheFirstRecord asserts a dismiss writes the actor and a
// time on a FAILURE run, a repeat by another person changes nothing, and
// the run read carries the stored record.
func TestDismissRunKeepsTheFirstRecord(t *testing.T) {
	t.Parallel()
	pool, db := setupLedgerPool(t)
	ctx := context.Background()
	failure := "FAILURE"
	runID := seedAcrossRun(t, db, "pay", "pay/build", time.Now().UTC().Add(-time.Hour), "COMPLETED", &failure)

	first, err := DismissRun(ctx, pool, RunDismissRequest{RunID: runID.String(), Actor: "alice"})
	if err != nil {
		t.Fatalf("DismissRun: %v", err)
	}
	if !first.Changed || first.DismissedBy != "alice" || first.DismissedAt == nil || first.Error != "" {
		t.Fatalf("first dismiss = %+v, want a change by alice", first)
	}
	if first.Cluster != testCluster || first.Tenant != "pay" || first.JobPath != "pay/build" {
		t.Fatalf("first dismiss names %s/%s/%s, want the run's scope", first.Cluster, first.Tenant, first.JobPath)
	}

	repeat, err := DismissRun(ctx, pool, RunDismissRequest{RunID: runID.String(), Actor: "bob"})
	if err != nil {
		t.Fatalf("repeat DismissRun: %v", err)
	}
	if repeat.Changed || repeat.DismissedBy != "alice" || repeat.DismissedAt == nil || !repeat.DismissedAt.Equal(*first.DismissedAt) {
		t.Fatalf("repeat dismiss = %+v, want no change and alice's record", repeat)
	}

	run, _, err := NewReader(pool).GetRun(ctx, runID.String())
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if run.DismissedBy == nil || *run.DismissedBy != "alice" || run.DismissedAt == nil {
		t.Fatalf("run record = %v at %v, want alice and a time", run.DismissedBy, run.DismissedAt)
	}
}

// TestDismissRunRefusesARunThatDidNotFail asserts a dismiss of a run with
// another result writes nothing, and an unknown run answers not_found.
func TestDismissRunRefusesARunThatDidNotFail(t *testing.T) {
	t.Parallel()
	pool, db := setupLedgerPool(t)
	ctx := context.Background()
	success := "SUCCESS"
	runID := seedAcrossRun(t, db, "pay", "pay/build", time.Now().UTC().Add(-time.Hour), "COMPLETED", &success)
	running := seedAcrossRun(t, db, "pay", "pay/deploy", time.Now().UTC().Add(-time.Hour), "RUNNING", nil)

	for _, id := range []uuid.UUID{runID, running} {
		resp, err := DismissRun(ctx, pool, RunDismissRequest{RunID: id.String(), Actor: "alice"})
		if err != nil {
			t.Fatalf("DismissRun: %v", err)
		}
		if resp.Error != RunDismissErrNotFailed || resp.Changed || resp.DismissedAt != nil {
			t.Fatalf("dismiss of %s = %+v, want not_failed and no record", id, resp)
		}
	}
	var dismissed int
	if err := db.QueryRow(`SELECT count(*) FROM varroa.runs WHERE dismissed_at IS NOT NULL`).Scan(&dismissed); err != nil {
		t.Fatalf("count dismissed runs: %v", err)
	}
	if dismissed != 0 {
		t.Fatalf("dismissed rows = %d, want 0", dismissed)
	}

	missing, err := DismissRun(ctx, pool, RunDismissRequest{RunID: uuid.NewString(), Actor: "alice"})
	if err != nil {
		t.Fatalf("DismissRun of an unknown run: %v", err)
	}
	if missing.Error != RunDismissErrNotFound {
		t.Fatalf("unknown run = %+v, want not_found", missing)
	}
}

// TestRestoreRunClearsTheRecord asserts a restore clears a stored record,
// and a second restore changes nothing.
func TestRestoreRunClearsTheRecord(t *testing.T) {
	t.Parallel()
	pool, db := setupLedgerPool(t)
	ctx := context.Background()
	failure := "FAILURE"
	runID := seedAcrossRun(t, db, "pay", "pay/build", time.Now().UTC().Add(-time.Hour), "COMPLETED", &failure)

	if _, err := DismissRun(ctx, pool, RunDismissRequest{RunID: runID.String(), Actor: "alice"}); err != nil {
		t.Fatalf("DismissRun: %v", err)
	}
	restored, err := DismissRun(ctx, pool, RunDismissRequest{RunID: runID.String(), Actor: "bob", Restore: true})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if !restored.Changed || restored.DismissedBy != "" || restored.DismissedAt != nil {
		t.Fatalf("restore = %+v, want a change and no record", restored)
	}
	again, err := DismissRun(ctx, pool, RunDismissRequest{RunID: runID.String(), Actor: "bob", Restore: true})
	if err != nil {
		t.Fatalf("second restore: %v", err)
	}
	if again.Changed {
		t.Fatalf("second restore = %+v, want no change", again)
	}
	run, _, err := NewReader(pool).GetRun(ctx, runID.String())
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if run.DismissedBy != nil || run.DismissedAt != nil {
		t.Fatalf("run record = %v at %v, want none", run.DismissedBy, run.DismissedAt)
	}
}

// TestFailingJobsLeavesOutADismissedFailure asserts a job whose newest
// failure a person dismissed is not listed, and a newer failed run of the
// same job lists the job again with that run.
func TestFailingJobsLeavesOutADismissedFailure(t *testing.T) {
	t.Parallel()
	pool, db := setupLedgerPool(t)
	ctx := context.Background()
	r := NewReader(pool)
	now := time.Now().UTC()
	failure := "FAILURE"
	first := seedAcrossRun(t, db, "pay", "pay/build", now.Add(-2*time.Hour), "COMPLETED", &failure)
	if _, err := DismissRun(ctx, pool, RunDismissRequest{RunID: first.String(), Actor: "alice"}); err != nil {
		t.Fatalf("DismissRun: %v", err)
	}
	q := FailingJobsQuery{Scopes: failingScope, Since: now.Add(-FailingJobsWindow)}
	page, err := r.FailingJobs(ctx, q)
	if err != nil {
		t.Fatalf("FailingJobs: %v", err)
	}
	if len(page.Jobs) != 0 {
		t.Fatalf("jobs = %d, want the dismissed job left out", len(page.Jobs))
	}

	newer := seedAcrossRun(t, db, "pay", "pay/build", now.Add(-time.Hour), "COMPLETED", &failure)
	page, err = r.FailingJobs(ctx, q)
	if err != nil {
		t.Fatalf("FailingJobs after a newer failure: %v", err)
	}
	if len(page.Jobs) != 1 || page.Jobs[0].Failed.RunID != newer.String() {
		t.Fatalf("jobs = %+v, want the job with the newer failed run", page.Jobs)
	}
	if page.Jobs[0].FailuresSincePass != 2 {
		t.Fatalf("failures since pass = %d, want 2", page.Jobs[0].FailuresSincePass)
	}
}

// TestRunsOverviewFailedCountLeavesOutDismissedRuns asserts the scope's
// failed count leaves out a dismissed run, and the totals keep it.
func TestRunsOverviewFailedCountLeavesOutDismissedRuns(t *testing.T) {
	t.Parallel()
	pool, db := setupLedgerPool(t)
	ctx := context.Background()
	now := time.Now().UTC()
	failure := "FAILURE"
	dismissed := seedAcrossRun(t, db, "pay", "pay/build", now.Add(-2*time.Hour), "COMPLETED", &failure)
	seedAcrossRun(t, db, "pay", "pay/deploy", now.Add(-time.Hour), "COMPLETED", &failure)
	if _, err := DismissRun(ctx, pool, RunDismissRequest{RunID: dismissed.String(), Actor: "alice"}); err != nil {
		t.Fatalf("DismissRun: %v", err)
	}

	ov, err := NewReader(pool).RunsOverview(ctx, RunsOverviewQuery{Scopes: failingScope, Now: now})
	if err != nil {
		t.Fatalf("RunsOverview: %v", err)
	}
	if len(ov.Scopes) != 1 || ov.Scopes[0].Failed24h != 1 {
		t.Fatalf("scopes = %+v, want one scope with one failed run", ov.Scopes)
	}
	if ov.Totals.Failed != 2 {
		t.Fatalf("totals failed = %d, want 2", ov.Totals.Failed)
	}
}

// TestRunGroupsKeepsADismissedFailure asserts a dismissed newest failure is
// not held, so the day feed lists it in its job's group again.
func TestRunGroupsKeepsADismissedFailure(t *testing.T) {
	t.Parallel()
	pool, db := setupLedgerPool(t)
	ctx := context.Background()
	now := time.Now().UTC()
	success, failure := "SUCCESS", "FAILURE"
	seedAcrossRun(t, db, "pay", "pay/build", now.Add(-3*time.Hour), "COMPLETED", &success)
	failed := seedAcrossRun(t, db, "pay", "pay/build", now.Add(-time.Hour), "COMPLETED", &failure)
	if _, err := DismissRun(ctx, pool, RunDismissRequest{RunID: failed.String(), Actor: "alice"}); err != nil {
		t.Fatalf("DismissRun: %v", err)
	}

	since, end := groupsWindow(now)
	page, err := NewReader(pool).RunGroups(ctx, RunGroupsQuery{Scopes: failingScope, Since: since, Now: end})
	if err != nil {
		t.Fatalf("RunGroups: %v", err)
	}
	if page.Held != 0 || len(page.Groups) != 1 {
		t.Fatalf("held = %d, groups = %d, want no held run and one group", page.Held, len(page.Groups))
	}
	if g := page.Groups[0]; g.Runs != 2 || g.Failed != 1 || g.Newest.RunID != failed.String() {
		t.Fatalf("group = %+v, want both runs with the dismissed failure newest", g)
	}
}
