package recordstore

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
)

// fenceBoundsSeed holds two failed runs of one job, one before the bound
// and one after it, and the bound itself. Both runs carry one failed test
// case and one note, so every reader that the BFF fences has a row on each
// side of the bound.
type fenceBoundsSeed struct {
	jobPath     string
	bound       time.Time
	old, fresh  uuid.UUID
	oldAt, at   time.Time
	className   string
	testName    string
	failureText *string
}

// seedFenceBounds writes the two runs, their test cases, and their notes.
// The runs are inside the 24-hour window of the overview, the failing jobs,
// and the run groups, so only the bound can leave the old run out.
func seedFenceBounds(t *testing.T, db *sql.DB) fenceBoundsSeed {
	t.Helper()
	failure := "FAILURE"
	now := time.Now().UTC().Truncate(time.Millisecond)
	s := fenceBoundsSeed{
		jobPath:     testTenant + "/fenced",
		bound:       now.Add(-2 * time.Hour),
		oldAt:       now.Add(-3 * time.Hour),
		at:          now.Add(-time.Hour),
		className:   "com.example.FenceTest",
		testName:    "bound",
		failureText: &failure,
	}
	s.old = seedAcrossRun(t, db, testTenant, s.jobPath, s.oldAt, StatusCompleted, s.failureText)
	s.fresh = seedAcrossRun(t, db, testTenant, s.jobPath, s.at, StatusCompleted, s.failureText)
	for _, run := range []struct {
		id uuid.UUID
		at time.Time
	}{{s.old, s.oldAt}, {s.fresh, s.at}} {
		if _, err := db.Exec(`
			INSERT INTO varroa.run_test_cases (run_id, suite, class_name, name, cluster, tenant, job_path, status, created_at)
			VALUES ($1, 'suite-1', $2, $3, $4, $5, $6, 'FAILED', $7)
		`, run.id, s.className, s.testName, testCluster, testTenant, s.jobPath, run.at); err != nil {
			t.Fatalf("seed test case: %v", err)
		}
		if _, err := db.Exec(`
			INSERT INTO varroa.run_notes (id, run_id, run_created_at, cluster, tenant, job_path, principal, body, created_at)
			VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, 'user:a', 'a note', $2)
		`, run.id, run.at, testCluster, testTenant, s.jobPath); err != nil {
			t.Fatalf("seed note: %v", err)
		}
	}
	return s
}

// TestReaders_LeaveOutRunsBeforeTheBound asserts that every reader that the
// BFF passes the run fence to leaves out the run created before the bound,
// and that a zero bound keeps both runs.
func TestReaders_LeaveOutRunsBeforeTheBound(t *testing.T) {
	t.Parallel()
	pool, db := setupLedgerPool(t)
	s := seedFenceBounds(t, db)
	reader := NewReader(pool)
	ctx := context.Background()

	runIDs := func(runs []Run) []string {
		out := make([]string, 0, len(runs))
		for _, run := range runs {
			out = append(out, run.RunID)
		}
		return out
	}
	both := []string{s.fresh.String(), s.old.String()}
	freshOnly := []string{s.fresh.String()}

	t.Run("ListRuns", func(t *testing.T) {
		for _, tc := range []struct {
			since time.Time
			want  []string
		}{{time.Time{}, both}, {s.bound, freshOnly}} {
			page, err := reader.ListRuns(ctx, RunQuery{Cluster: testCluster, Tenant: testTenant, JobPath: s.jobPath, Since: tc.since})
			if err != nil {
				t.Fatalf("ListRuns: %v", err)
			}
			if got := runIDs(page.Runs); !sameStrings(got, tc.want) {
				t.Errorf("ListRuns(since %v) = %v, want %v", tc.since, got, tc.want)
			}
		}
	})

	scope := func(since time.Time) []RunScope {
		return []RunScope{{Cluster: testCluster, Tenant: testTenant, Since: since}}
	}

	t.Run("ListRunsAcross", func(t *testing.T) {
		for _, tc := range []struct {
			since time.Time
			want  []string
		}{{time.Time{}, both}, {s.bound, freshOnly}} {
			page, err := reader.ListRunsAcross(ctx, RunsAcrossQuery{Scopes: scope(tc.since), JobPath: s.jobPath})
			if err != nil {
				t.Fatalf("ListRunsAcross: %v", err)
			}
			if got := runIDs(page.Runs); !sameStrings(got, tc.want) {
				t.Errorf("ListRunsAcross(since %v) = %v, want %v", tc.since, got, tc.want)
			}
		}
	})

	t.Run("RunsOverview", func(t *testing.T) {
		for _, tc := range []struct {
			since time.Time
			want  int64
		}{{time.Time{}, 2}, {s.bound, 1}} {
			got, err := reader.RunsOverview(ctx, RunsOverviewQuery{Scopes: scope(tc.since)})
			if err != nil {
				t.Fatalf("RunsOverview: %v", err)
			}
			if got.Totals.Runs24h != tc.want || len(got.Scopes) != 1 || int64(len(got.Scopes[0].Recent)) != tc.want {
				t.Errorf("RunsOverview(since %v) = %+v, want %d runs and %d recent results", tc.since, got, tc.want, tc.want)
			}
		}
	})

	t.Run("FailingJobs", func(t *testing.T) {
		for _, tc := range []struct {
			since time.Time
			want  int64
		}{{time.Time{}, 2}, {s.bound, 1}} {
			page, err := reader.FailingJobs(ctx, FailingJobsQuery{Scopes: scope(tc.since), Since: time.Now().Add(-24 * time.Hour)})
			if err != nil {
				t.Fatalf("FailingJobs: %v", err)
			}
			if len(page.Jobs) != 1 || page.Jobs[0].Failed.RunID != s.fresh.String() || page.Jobs[0].FailuresSincePass != tc.want {
				t.Errorf("FailingJobs(since %v) = %+v, want the fresh run with %d failures", tc.since, page.Jobs, tc.want)
			}
		}
	})

	t.Run("RunGroups", func(t *testing.T) {
		// The held run is the newest failure, the fresh run. The group keeps
		// the rest of the window: the old run, unless the bound drops it.
		for _, tc := range []struct {
			since      time.Time
			wantGroups int
		}{{time.Time{}, 1}, {s.bound, 0}} {
			page, err := reader.RunGroups(ctx, RunGroupsQuery{Scopes: scope(tc.since), Since: time.Now().Add(-24 * time.Hour), Now: time.Now()})
			if err != nil {
				t.Fatalf("RunGroups: %v", err)
			}
			if len(page.Groups) != tc.wantGroups || page.Held != 1 {
				t.Errorf("RunGroups(since %v) = %+v, want %d groups and 1 held run", tc.since, page, tc.wantGroups)
			}
		}
	})

	t.Run("JobSummaries", func(t *testing.T) {
		for _, tc := range []struct {
			bound time.Time
			want  int
		}{{time.Time{}, 2}, {s.bound, 1}} {
			summary, err := reader.GetJobSummary(ctx, testCluster, testTenant, s.jobPath, tc.bound)
			if err != nil {
				t.Fatalf("GetJobSummary: %v", err)
			}
			if len(summary.RecentRuns) != tc.want || summary.LastRun == nil || summary.LastRun.RunID != s.fresh.String() {
				t.Errorf("GetJobSummary(bound %v) = %+v, want %d recent runs and the fresh last run", tc.bound, summary, tc.want)
			}
			list, err := reader.ListJobSummaries(ctx, testCluster, testTenant, time.Now().Add(-24*time.Hour), tc.bound)
			if err != nil {
				t.Fatalf("ListJobSummaries: %v", err)
			}
			if len(list) != 1 || len(list[0].RecentRuns) != tc.want {
				t.Errorf("ListJobSummaries(bound %v) = %+v, want one job with %d recent runs", tc.bound, list, tc.want)
			}
		}
		empty, err := reader.GetJobSummary(ctx, testCluster, testTenant, s.jobPath, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatalf("GetJobSummary: %v", err)
		}
		if empty.LastRun != nil || len(empty.RecentRuns) != 0 || len(empty.DurationTrendMs) != 0 {
			t.Errorf("GetJobSummary past every run = %+v, want no run", empty)
		}
	})

	t.Run("LatestRunsForJobs", func(t *testing.T) {
		got, err := reader.LatestRunsForJobs(ctx, testCluster, testTenant, []string{s.jobPath}, s.at.Add(time.Minute))
		if err != nil {
			t.Fatalf("LatestRunsForJobs: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("LatestRunsForJobs past every run = %+v, want no entry", got)
		}
		got, err = reader.LatestRunsForJobs(ctx, testCluster, testTenant, []string{s.jobPath}, s.bound)
		if err != nil {
			t.Fatalf("LatestRunsForJobs: %v", err)
		}
		if got[s.jobPath].RunID != s.fresh.String() {
			t.Errorf("LatestRunsForJobs(bound) = %+v, want the fresh run", got)
		}
	})

	t.Run("ListTestCaseHistory", func(t *testing.T) {
		for _, tc := range []struct {
			since time.Time
			want  int
		}{{time.Time{}, 2}, {s.bound, 1}} {
			got, err := reader.ListTestCaseHistory(ctx, TestCaseHistoryQuery{Cluster: testCluster, Tenant: testTenant, JobPath: s.jobPath,
				ClassName: s.className, Name: s.testName, Limit: 10, Since: tc.since})
			if err != nil {
				t.Fatalf("ListTestCaseHistory: %v", err)
			}
			if len(got) != tc.want || got[0].RunID != s.fresh.String() {
				t.Errorf("ListTestCaseHistory(since %v) = %+v, want %d outcomes, the fresh one first", tc.since, got, tc.want)
			}
		}
	})

	t.Run("ListJobNotes", func(t *testing.T) {
		for _, tc := range []struct {
			bound time.Time
			want  int
		}{{time.Time{}, 2}, {s.bound, 1}} {
			got, err := reader.ListJobNotes(ctx, testCluster, testTenant, s.jobPath, 10, tc.bound)
			if err != nil {
				t.Fatalf("ListJobNotes: %v", err)
			}
			if len(got) != tc.want || got[0].RunID == nil || *got[0].RunID != s.fresh {
				t.Errorf("ListJobNotes(bound %v) = %+v, want %d notes, the fresh one first", tc.bound, got, tc.want)
			}
		}
	})
}

// TestRunIDCreatedAt_AnswersTheStoredTime asserts that RunIDCreatedAt
// answers the created_at that the recorder stores for a UUIDv7 run id, and
// refuses any other value.
func TestRunIDCreatedAt_AnswersTheStoredTime(t *testing.T) {
	t.Parallel()
	id, err := uuid.NewV7()
	if err != nil {
		t.Fatalf("new UUIDv7: %v", err)
	}
	_, want, err := parseRunUUIDv7(id.String())
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got, ok := RunIDCreatedAt(id.String()); !ok || !got.Equal(want) {
		t.Errorf("RunIDCreatedAt(%s) = %v, %v; want %v, true", id, got, ok, want)
	}
	for _, bad := range []string{"", "r-1", uuid.New().String()} {
		if _, ok := RunIDCreatedAt(bad); ok {
			t.Errorf("RunIDCreatedAt(%q) answers a time, want none", bad)
		}
	}
}
