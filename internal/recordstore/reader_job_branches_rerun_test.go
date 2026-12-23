package recordstore

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

const rerunTestSHA = "0123456789abcdef0123456789abcdef01234567"

// applyRerunInventory stores one cell snapshot that holds a live change
// request, an orphaned change request, a branch head, and a second tenant
// that holds the same pull-request URL. One envelope carries the whole cell,
// because a later envelope replaces the cell's inventory.
func applyRerunInventory(t *testing.T, g *Ingester) {
	t.Helper()
	if _, err := g.Apply(context.Background(), newJobBranchesEnvelope(t, jsTestCell, time.Now().UTC(), JobBranchesPayload{
		Hash: "h1",
		Projects: []JobBranchProjectInput{
			{
				Tenant:              "acme",
				PlacementGeneration: 1,
				JobPath:             "acme/app",
				IndexedAt:           "2026-10-25T10:00:00Z",
				IndexResult:         "SUCCESS",
				Heads: []JobBranchHeadInput{
					{Name: "PR-7", JobPath: "acme/app/PR-7", Kind: "changeRequest",
						ChangeRequest: &ChangeRequestBranchInput{ID: "7", URL: "https://github.com/Acme/App/pull/7"}},
					{Name: "PR-8", JobPath: "acme/app/PR-8", Kind: "changeRequest", Orphaned: true,
						ChangeRequest: &ChangeRequestBranchInput{ID: "8", URL: "https://github.com/acme/app/pull/8"}},
					{Name: "main", JobPath: "acme/app/main", Kind: "branch", Revision: rerunTestSHA},
				},
			},
			{
				Tenant:              "beta",
				PlacementGeneration: 1,
				JobPath:             "beta/app",
				IndexedAt:           "2026-10-25T10:00:00Z",
				IndexResult:         "SUCCESS",
				Heads: []JobBranchHeadInput{
					{Name: "PR-7", JobPath: "beta/app/PR-7", Kind: "changeRequest",
						ChangeRequest: &ChangeRequestBranchInput{ID: "7", URL: "https://github.com/acme/app/pull/7"}},
				},
			},
		},
	})); err != nil {
		t.Fatalf("apply cell inventory: %v", err)
	}
}

func TestChangeRequestJobs_MatchesURLCaseInsensitiveAndSkipsOrphaned(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	reader := NewReader(pool)
	ctx := context.Background()
	applyRerunInventory(t, g)

	got, err := reader.ChangeRequestJobs(ctx, jsTestCluster, "acme", "https://github.com/acme/app/pull/7")
	if err != nil {
		t.Fatalf("change request jobs: %v", err)
	}
	if !slices.Equal(got, []string{"acme/app/PR-7"}) {
		t.Fatalf("jobs = %v, want the live PR-7 head", got)
	}

	got, err = reader.ChangeRequestJobs(ctx, jsTestCluster, "acme", "https://github.com/acme/app/pull/8")
	if err != nil {
		t.Fatalf("orphaned change request jobs: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("jobs = %v, want none for an orphaned head", got)
	}
}

func TestChangeRequestJobs_OtherTenantNotMatched(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	reader := NewReader(pool)
	ctx := context.Background()
	applyRerunInventory(t, g)

	got, err := reader.ChangeRequestJobs(ctx, jsTestCluster, "acme", "https://github.com/acme/app/pull/7")
	if err != nil {
		t.Fatalf("change request jobs: %v", err)
	}
	if slices.Contains(got, "beta/app/PR-7") {
		t.Fatalf("jobs = %v, the tenant beta head leaked into tenant acme", got)
	}
}

func TestRevisionJobs_MatchesBranchHeadOnly(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	reader := NewReader(pool)
	ctx := context.Background()
	applyRerunInventory(t, g)

	got, err := reader.RevisionJobs(ctx, jsTestCluster, "acme", rerunTestSHA, time.Time{})
	if err != nil {
		t.Fatalf("revision jobs: %v", err)
	}
	if !slices.Equal(got, []string{"acme/app/main"}) {
		t.Fatalf("jobs = %v, want the branch head only", got)
	}
}

func TestRevisionJobs_RejectsNonHexRevision(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	reader := NewReader(pool)
	for _, revision := range []string{"", "main", "0123", rerunTestSHA + "0"} {
		if _, err := reader.RevisionJobs(context.Background(), jsTestCluster, "acme", revision, time.Time{}); err == nil {
			t.Fatalf("revision %q: want an error", revision)
		}
	}
}

const rerunForkSHA = "89abcdef0123456789abcdef0123456789abcdef"

// changeRequestHead builds one live change-request head of the project acme/app
// that holds revision.
func changeRequestHead(name, id, revision string) JobBranchHeadInput {
	return JobBranchHeadInput{
		Name: name, JobPath: "acme/app/" + name, Kind: "changeRequest", Revision: revision,
		ChangeRequest: &ChangeRequestBranchInput{ID: id, URL: "https://github.com/acme/app/pull/" + id},
	}
}

func TestRevisionJobs_MatchesChangeRequestHeadThatNoBranchHolds(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	reader := NewReader(pool)
	orphaned := changeRequestHead("PR-6", "6", rerunForkSHA)
	orphaned.Orphaned = true
	if _, err := g.Apply(context.Background(), newJobBranchesEnvelope(t, jsTestCell, time.Now().UTC(), JobBranchesPayload{
		Hash: "h1",
		Projects: []JobBranchProjectInput{
			{Tenant: "acme", PlacementGeneration: 1, JobPath: "acme/app", Heads: []JobBranchHeadInput{
				// One source can build a pull request twice: its head and its merge result.
				changeRequestHead("PR-7-merge", "7", rerunForkSHA),
				changeRequestHead("PR-7-head", "7", rerunForkSHA),
				changeRequestHead("PR-8", "8", rerunTestSHA),
				orphaned,
				{Name: "main", JobPath: "acme/app/main", Kind: "branch", Revision: rerunTestSHA},
				{Name: "gone", JobPath: "acme/app/gone", Kind: "branch", Orphaned: true, Revision: rerunForkSHA},
				{Name: "v1", JobPath: "acme/app/v1", Kind: "tag", Revision: rerunForkSHA},
			}},
			{Tenant: "beta", PlacementGeneration: 1, JobPath: "beta/app", Heads: []JobBranchHeadInput{
				{Name: "topic", JobPath: "beta/app/topic", Kind: "branch", Revision: rerunForkSHA},
			}},
		},
	})); err != nil {
		t.Fatalf("apply cell inventory: %v", err)
	}

	got, err := reader.RevisionJobs(context.Background(), jsTestCluster, "acme", rerunForkSHA, time.Time{})
	if err != nil {
		t.Fatalf("revision jobs: %v", err)
	}
	if want := []string{"acme/app/PR-7-head", "acme/app/PR-7-merge"}; !slices.Equal(got, want) {
		t.Fatalf("jobs = %v, want the live pull-request jobs %v", got, want)
	}
}

func TestRevisionJobs_BranchHeadExcludesChangeRequestHead(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	reader := NewReader(pool)
	if _, err := g.Apply(context.Background(), newJobBranchesEnvelope(t, jsTestCell, time.Now().UTC(), JobBranchesPayload{
		Hash: "h1",
		Projects: []JobBranchProjectInput{
			{Tenant: "acme", PlacementGeneration: 1, JobPath: "acme/app", Heads: []JobBranchHeadInput{
				changeRequestHead("PR-7", "7", rerunTestSHA),
				{Name: "main", JobPath: "acme/app/main", Kind: "branch", Revision: rerunTestSHA},
				changeRequestHead("PR-9", "9", rerunForkSHA),
			}},
			// The branch of another project of the tenant counts too.
			{Tenant: "acme", PlacementGeneration: 1, JobPath: "acme/copy", Heads: []JobBranchHeadInput{
				{Name: "topic", JobPath: "acme/copy/topic", Kind: "branch", Revision: rerunForkSHA},
			}},
		},
	})); err != nil {
		t.Fatalf("apply cell inventory: %v", err)
	}

	for revision, want := range map[string]string{rerunTestSHA: "acme/app/main", rerunForkSHA: "acme/copy/topic"} {
		got, err := reader.RevisionJobs(context.Background(), jsTestCluster, "acme", revision, time.Time{})
		if err != nil {
			t.Fatalf("revision jobs: %v", err)
		}
		if !slices.Equal(got, []string{want}) {
			t.Fatalf("jobs of %s = %v, want the branch job %s only", revision, got, want)
		}
	}
}

// rerunStaleSHA is the head that the stored inventory holds, while a run
// already built another commit.
const rerunStaleSHA = "fedcba9876543210fedcba9876543210fedcba98"

// branchHead builds one live branch head of the project acme/app that holds
// revision.
func branchHead(name, revision string) JobBranchHeadInput {
	return JobBranchHeadInput{Name: name, JobPath: "acme/app/" + name, Kind: "branch", Revision: revision}
}

// applyRerunHeads stores one inventory of the project acme/app with heads.
func applyRerunHeads(t *testing.T, g *Ingester, heads ...JobBranchHeadInput) {
	t.Helper()
	if _, err := g.Apply(context.Background(), newJobBranchesEnvelope(t, jsTestCell, time.Now().UTC(), JobBranchesPayload{
		Hash:     "h1",
		Projects: []JobBranchProjectInput{{Tenant: "acme", PlacementGeneration: 1, JobPath: "acme/app", Heads: heads}},
	})); err != nil {
		t.Fatalf("apply cell inventory: %v", err)
	}
}

// insertRevisionRun inserts one run of jobPath that holds revision.
func insertRevisionRun(t *testing.T, db *sql.DB, tenant, jobPath, revision, status string, createdAt time.Time) {
	t.Helper()
	runID := uuid.New()
	if _, err := db.Exec(`
		INSERT INTO varroa.runs (run_id, created_at, intent_key, cluster, namespace, cell, tenant, job_path, scm_revision, status, result)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'FAILURE')
	`, runID, createdAt, "manual:"+runID.String(), jsTestCluster, jsTestNS, jsTestCell, tenant, jobPath, revision, status); err != nil {
		t.Fatalf("insert runs row: %v", err)
	}
}

// TestRevisionJobs_MatchesTheCommitThatARunBuilt asserts that a job matches
// through its run while the inventory still holds the head before it. The run
// arrives as the events of a cell, a push with the commit on run.started and a
// manual build with the commit on run.source.
func TestRevisionJobs_MatchesTheCommitThatARunBuilt(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		head JobBranchHeadInput
		kind string
	}{
		{"a branch, from run.started", branchHead("topic", rerunStaleSHA), KindRunStarted},
		{"a branch, from run.source", branchHead("topic", rerunStaleSHA), KindRunSource},
		{"a change request, from run.started", changeRequestHead("PR-7", "7", rerunStaleSHA), KindRunStarted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pool, _ := setupLedgerPool(t)
			g := NewIngester(pool, nil, nil)
			ctx := context.Background()
			applyRerunHeads(t, g, tc.head)

			req := newTestClaimRequest("manual:"+tc.head.Name, 0)
			req.JobPath = tc.head.JobPath
			runID := parseTestUUID(t, mustGrant(t, NewLedger(pool, nil), req).RunID)
			started := RunStartedPayload{}
			if tc.kind == KindRunStarted {
				started.SCMRevision = strPtr(rerunForkSHA)
			}
			envs := []IngestEnvelope{newTestEnvelope(t, runID, req.IntentKey, KindRunStarted, started)}
			if tc.kind == KindRunSource {
				envs = append(envs, newTestEnvelope(t, runID, req.IntentKey, KindRunSource, RunSourcePayload{Seq: 2, SCMRevision: strPtr(rerunForkSHA)}))
			}
			for _, env := range envs {
				env.JobPath = req.JobPath
				if _, err := g.Apply(ctx, env); err != nil {
					t.Fatalf("apply %s: %v", env.Kind, err)
				}
			}

			got, err := NewReader(pool).RevisionJobs(ctx, jsTestCluster, "acme", rerunForkSHA, time.Time{})
			if err != nil {
				t.Fatalf("revision jobs: %v", err)
			}
			if want := []string{tc.head.JobPath}; !slices.Equal(got, want) {
				t.Fatalf("jobs = %v, want %v, whose run built the commit", got, want)
			}
		})
	}
}

// TestRevisionJobs_RunRules asserts which runs count, and that the rules of the
// inventory hold for a job that matches through a run.
func TestRevisionJobs_RunRules(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	fence := now.Add(-time.Hour)
	const sha = rerunForkSHA
	type run struct {
		job    string
		tenant string
		status string
		at     time.Time
	}
	orphaned := branchHead("gone", rerunStaleSHA)
	orphaned.Orphaned = true
	closed := changeRequestHead("PR-6", "6", rerunStaleSHA)
	closed.Orphaned = true
	tag := JobBranchHeadInput{Name: "v1", JobPath: "acme/app/v1", Kind: "tag", Revision: sha}

	for _, tc := range []struct {
		name      string
		heads     []JobBranchHeadInput
		runs      []run
		notBefore time.Time
		want      []string
	}{
		{
			name:  "a tag never matches",
			heads: []JobBranchHeadInput{tag},
			runs:  []run{{job: "acme/app/v1"}},
		},
		{
			name:  "an orphaned job never matches",
			heads: []JobBranchHeadInput{orphaned, closed},
			runs:  []run{{job: "acme/app/gone"}, {job: "acme/app/PR-6"}},
		},
		{
			name:  "a job that the inventory does not hold never matches",
			heads: []JobBranchHeadInput{branchHead("main", rerunStaleSHA)},
			runs:  []run{{job: "acme/app/deleted"}, {job: "acme/nightly"}},
		},
		{
			name:  "a branch run excludes the head of a change request",
			heads: []JobBranchHeadInput{branchHead("main", rerunStaleSHA), changeRequestHead("PR-7", "7", sha)},
			runs:  []run{{job: "acme/app/main"}, {job: "acme/app/PR-7"}},
			want:  []string{"acme/app/main"},
		},
		{
			name:  "a branch head excludes the run of a change request",
			heads: []JobBranchHeadInput{branchHead("main", sha), changeRequestHead("PR-7", "7", rerunStaleSHA)},
			runs:  []run{{job: "acme/app/PR-7"}},
			want:  []string{"acme/app/main"},
		},
		{
			name:  "the run of an orphaned branch excludes no change request",
			heads: []JobBranchHeadInput{orphaned, changeRequestHead("PR-7", "7", sha)},
			runs:  []run{{job: "acme/app/gone"}},
			want:  []string{"acme/app/PR-7"},
		},
		{
			name:  "a job that the head and two runs name matches one time",
			heads: []JobBranchHeadInput{branchHead("main", sha)},
			runs:  []run{{job: "acme/app/main"}, {job: "acme/app/main", at: now.Add(-time.Minute)}},
			want:  []string{"acme/app/main"},
		},
		{
			name:  "a present head comes before an earlier run",
			heads: []JobBranchHeadInput{branchHead("a", rerunStaleSHA), branchHead("b", rerunStaleSHA), branchHead("z", sha)},
			runs:  []run{{job: "acme/app/b"}, {job: "acme/app/a"}},
			want:  []string{"acme/app/z", "acme/app/a", "acme/app/b"},
		},
		{
			name:      "a run before the run fence does not count",
			heads:     []JobBranchHeadInput{branchHead("main", rerunStaleSHA), branchHead("topic", rerunStaleSHA)},
			runs:      []run{{job: "acme/app/main", at: fence.Add(-time.Millisecond)}, {job: "acme/app/topic", at: fence}},
			notBefore: fence,
			want:      []string{"acme/app/topic"},
		},
		{
			name:  "a duplicate run does not count",
			heads: []JobBranchHeadInput{branchHead("main", rerunStaleSHA)},
			runs:  []run{{job: "acme/app/main", status: StatusDuplicate}},
		},
		{
			name:  "a run of another tenant does not count",
			heads: []JobBranchHeadInput{branchHead("main", rerunStaleSHA)},
			runs:  []run{{job: "acme/app/main", tenant: "beta"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pool, db := setupLedgerPool(t)
			applyRerunHeads(t, NewIngester(pool, nil, nil), tc.heads...)
			for _, r := range tc.runs {
				if r.tenant == "" {
					r.tenant = "acme"
				}
				if r.status == "" {
					r.status = StatusCompleted
				}
				if r.at.IsZero() {
					r.at = now
				}
				insertRevisionRun(t, db, r.tenant, r.job, sha, r.status, r.at)
			}
			got, err := NewReader(pool).RevisionJobs(context.Background(), jsTestCluster, "acme", sha, tc.notBefore)
			if err != nil {
				t.Fatalf("revision jobs: %v", err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("jobs = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestRevisionJobs_RunWindow asserts that a run older than revisionRunWindow
// does not count, also when the run fence is older.
func TestRevisionJobs_RunWindow(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	applyRerunHeads(t, NewIngester(pool, nil, nil), branchHead("old", rerunStaleSHA), branchHead("recent", rerunStaleSHA))
	now := time.Now().UTC()
	for job, at := range map[string]time.Time{
		"acme/app/old":    now.Add(-revisionRunWindow - time.Hour),
		"acme/app/recent": now.Add(-revisionRunWindow + time.Hour),
	} {
		month := time.Date(at.Year(), at.Month(), 1, 0, 0, 0, 0, time.UTC)
		if err := createPartition(context.Background(), pool, "runs", month.Format("200601"), month, month.AddDate(0, 1, 0)); err != nil {
			t.Fatalf("create partition: %v", err)
		}
		insertRevisionRun(t, db, "acme", job, rerunForkSHA, StatusCompleted, at)
	}
	got, err := NewReader(pool).RevisionJobs(context.Background(), jsTestCluster, "acme", rerunForkSHA, now.AddDate(-1, 0, 0))
	if err != nil {
		t.Fatalf("revision jobs: %v", err)
	}
	if want := []string{"acme/app/recent"}; !slices.Equal(got, want) {
		t.Fatalf("jobs = %v, want %v", got, want)
	}
}
