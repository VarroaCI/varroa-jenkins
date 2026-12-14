package recordstore

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
)

// insertBranchTestRun inserts one runs row for jsTestCluster with the
// given tenant and job path, and answers its run id.
func insertBranchTestRun(t *testing.T, db *sql.DB, tenant, jobPath string) uuid.UUID {
	t.Helper()
	runID := uuid.New()
	if _, err := db.Exec(`
		INSERT INTO varroa.runs (run_id, created_at, intent_key, cluster, namespace, cell, tenant, job_path, status)
		VALUES ($1, now(), $2, $3, $4, $5, $6, $7, 'COMPLETED')
	`, runID, "manual:"+runID.String(), jsTestCluster, jsTestNS, jsTestCell, tenant, jobPath); err != nil {
		t.Fatalf("insert runs row: %v", err)
	}
	return runID
}

func TestGetJobBranches(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	reader := NewReader(pool)
	ctx := context.Background()

	if _, err := g.Apply(ctx, newJobBranchesEnvelope(t, jsTestCell, time.Now().UTC(), JobBranchesPayload{
		Hash: "h1", Projects: []JobBranchProjectInput{oneBranchProject("acme/app")},
	})); err != nil {
		t.Fatalf("apply job.branches: %v", err)
	}

	project, found, err := reader.GetJobBranches(ctx, jsTestCluster, "acme", "acme/app")
	if err != nil {
		t.Fatalf("get job branches: %v", err)
	}
	if !found {
		t.Fatalf("found = false, want the stored inventory")
	}
	if len(project.Heads) != 2 || project.Heads[1].ChangeRequest == nil || project.Heads[1].ChangeRequest.ID != "7" {
		t.Fatalf("heads = %+v, want the branch and the change request 7", project.Heads)
	}
	if !project.Heads[0].Primary || project.Heads[1].Primary {
		t.Fatalf("heads = %+v, want only the branch main primary", project.Heads)
	}
	if project.IndexedAt == nil || project.LastScan != nil {
		t.Fatalf("indexed_at = %v, last_scan = %v, want a time and no scan", project.IndexedAt, project.LastScan)
	}

	_, found, err = reader.GetJobBranches(ctx, jsTestCluster, "acme", "acme/none")
	if err != nil {
		t.Fatalf("get absent job branches: %v", err)
	}
	if found {
		t.Fatalf("found = true for a job with no row")
	}
}

// TestGetJobBranchesDecodesALegacyScan asserts a stored scan written before
// the head refs existed reads without error and carries no head refs.
func TestGetJobBranchesDecodesALegacyScan(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	reader := NewReader(pool)
	ctx := context.Background()

	if _, err := g.Apply(ctx, newJobBranchesEnvelope(t, jsTestCell, time.Now().UTC(), JobBranchesPayload{
		Hash: "h1", Projects: []JobBranchProjectInput{oneBranchProject("acme/app")},
	})); err != nil {
		t.Fatalf("apply job.branches: %v", err)
	}
	if _, err := db.Exec(`
		UPDATE varroa.job_branch_projects SET last_scan = '{"scan_id":"s","orphaned_heads":["x"]}'
	`); err != nil {
		t.Fatalf("write legacy scan: %v", err)
	}

	project, found, err := reader.GetJobBranches(ctx, jsTestCluster, "acme", "acme/app")
	if err != nil {
		t.Fatalf("get job branches: %v", err)
	}
	if !found || project.LastScan == nil {
		t.Fatalf("found = %v, last scan = %v, want the legacy scan", found, project.LastScan)
	}
	if project.LastScan.ScanID != "s" || len(project.LastScan.OrphanedHeadRefs) != 0 {
		t.Fatalf("legacy scan = %+v, want scan s with no head refs", project.LastScan)
	}
}

func TestLatestRunsForJobs(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	reader := NewReader(pool)
	ctx := context.Background()

	insertBranchTestRun(t, db, "acme", "acme/app")
	newest := insertBranchTestRun(t, db, "acme", "acme/app")
	insertBranchTestRun(t, db, "acme", "acme/other")

	runs, err := reader.LatestRunsForJobs(ctx, jsTestCluster, "acme", []string{"acme/app", "acme/none"}, time.Time{})
	if err != nil {
		t.Fatalf("latest runs: %v", err)
	}
	app, ok := runs["acme/app"]
	if !ok || app.RunID != newest.String() {
		t.Fatalf("acme/app latest = %v (ok=%v), want the newest run %s", app.RunID, ok, newest)
	}
	if _, ok := runs["acme/none"]; ok {
		t.Fatalf("acme/none has a run entry, want none")
	}
	if _, ok := runs["acme/other"]; ok {
		t.Fatalf("acme/other has a run entry, want none: it was not listed")
	}

	empty, err := reader.LatestRunsForJobs(ctx, jsTestCluster, "acme", nil, time.Time{})
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty list = %v, %v, want an empty map and no error", empty, err)
	}
}

// TestLatestRunsForJobsReadsHistoryRunsOnly asserts that the branch list
// answers the newest history run of each head. A DUPLICATE run, a failed
// trigger, and an accepted trigger with no build are never that run.
func TestLatestRunsForJobsReadsHistoryRunsOnly(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	base := time.Now().UTC()
	older := map[string]uuid.UUID{}
	seed := func(job string, offset time.Duration, status, result string) uuid.UUID {
		id := uuid.Must(uuid.NewV7())
		insertLinkedRun(t, db, id, base.Add(offset), "acme", job, status, result, "", "", "", int64(offset/time.Second)+1)
		return id
	}
	older["acme/dup"] = seed("acme/dup", 0, "COMPLETED", "FAILURE")
	seed("acme/dup", time.Second, "DUPLICATE", "ABORTED")
	older["acme/tf"] = seed("acme/tf", 0, "COMPLETED", "SUCCESS")
	seed("acme/tf", time.Second, "COMPLETED", "TRIGGER_FAILED")
	older["acme/acc"] = seed("acme/acc", 0, "COMPLETED", "SUCCESS")
	accepted := seed("acme/acc", time.Second, "QUEUED", "")
	if _, err := db.Exec(`UPDATE varroa.runs SET payload = jsonb_build_object('accepted_at', now()) WHERE run_id = $1`, accepted); err != nil {
		t.Fatalf("mark accepted run: %v", err)
	}
	seed("acme/onlydup", 0, "DUPLICATE", "ABORTED")

	paths := []string{"acme/dup", "acme/tf", "acme/acc", "acme/onlydup"}
	got, err := NewReader(pool).LatestRunsForJobs(context.Background(), testCluster, "acme", paths, time.Time{})
	if err != nil {
		t.Fatalf("LatestRunsForJobs: %v", err)
	}
	for _, job := range []string{"acme/dup", "acme/tf", "acme/acc"} {
		run, ok := got[job]
		if !ok || run.RunID != older[job].String() {
			t.Errorf("%s last run = %+v, want the older run %s", job, run, older[job])
		}
	}
	if _, ok := got["acme/onlydup"]; ok {
		t.Errorf("acme/onlydup has an entry, want none: its only run is a DUPLICATE run")
	}
}
