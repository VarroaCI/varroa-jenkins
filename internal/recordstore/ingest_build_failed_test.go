package recordstore

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
)

// TestRunCompletedPublishesBuildFailed checks one build.failed row per failed
// owner terminal write, none for a success or an interruption, and no second
// row when the same completion is delivered again.
func TestRunCompletedPublishesBuildFailed(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	count := func() int {
		t.Helper()
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM varroa.activity WHERE type = 'build.failed'`).Scan(&n); err != nil {
			t.Fatalf("count build.failed rows: %v", err)
		}
		return n
	}
	cases := []struct {
		result string
		want   int
	}{
		{"FAILURE", 1},
		{"UNSTABLE", 1},
		{"ABORTED", 1},
		{"SUCCESS", 0},
		{"INTERRUPTED", 0},
	}
	for _, c := range cases {
		t.Run(c.result, func(t *testing.T) {
			key := "manual:build-failed-" + c.result
			runID := seedGrantedIntent(t, pool, key)
			env := newTestEnvelope(t, runID, key, KindRunCompleted, RunCompletedPayload{Result: strPtr(c.result)})
			before := count()
			if _, err := NewIngester(pool, nil, nil).Apply(context.Background(), env); err != nil {
				t.Fatalf("apply run.completed: %v", err)
			}
			if got := count() - before; got != c.want {
				t.Fatalf("build.failed rows = %d, want %d", got, c.want)
			}
			if c.want > 0 {
				assertActivityTenant(t, db, activity.BuildFailedType, testTenant)
			}
			if _, err := NewIngester(pool, nil, nil).Apply(context.Background(), env); err != nil {
				t.Fatalf("redeliver run.completed: %v", err)
			}
			if got := count() - before; got != c.want {
				t.Fatalf("after redelivery build.failed rows = %d, want %d", got, c.want)
			}
		})
	}
}

// TestRunCompletedOutsideTheActivityPartitions checks a failed build whose end has
// no activity partition. The run always completes. Only a time in the activity
// window makes the partition and the build.failed row.
func TestRunCompletedOutsideTheActivityPartitions(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	month := 30 * 24 * time.Hour
	for _, c := range []struct {
		name      string
		months    int
		retention time.Duration
		want      int
	}{
		{"older than the window", -7, month, 0},
		{"after the window", 7, month, 0},
		{"in the window", -7, 12 * month, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := countActivityPartitions(t, db)
			key := "manual:no-partition-" + c.name
			runID := seedGrantedIntent(t, pool, key)
			ended := time.Now().UTC().AddDate(0, c.months, 0).Truncate(time.Microsecond)
			env := newTestEnvelope(t, runID, key, KindRunCompleted, RunCompletedPayload{Result: strPtr("FAILURE"), EndedAt: &ended})
			g := NewIngester(pool, nil, nil)
			g.SetActivityRetention(c.retention)
			for range 2 {
				if _, err := g.Apply(context.Background(), env); err != nil {
					t.Fatalf("apply run.completed: %v", err)
				}
			}
			var status string
			if err := db.QueryRow(`SELECT status FROM varroa.runs WHERE run_id = $1`, runID).Scan(&status); err != nil {
				t.Fatalf("read the run: %v", err)
			}
			var rows int
			if err := db.QueryRow(`SELECT count(*) FROM varroa.activity WHERE type = 'build.failed' AND ts = $1`, ended).Scan(&rows); err != nil {
				t.Fatalf("count build.failed rows: %v", err)
			}
			made := countActivityPartitions(t, db) - before
			if status != StatusCompleted || rows != c.want || made != c.want {
				t.Fatalf("status %q, %d build.failed rows, %d new partitions; want %q, %d, %d", status, rows, made, StatusCompleted, c.want, c.want)
			}
		})
	}
}

// countActivityPartitions counts the partitions of the activity table.
func countActivityPartitions(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM pg_inherits WHERE inhparent = 'varroa.activity'::regclass`).Scan(&n); err != nil {
		t.Fatalf("count activity partitions: %v", err)
	}
	return n
}
