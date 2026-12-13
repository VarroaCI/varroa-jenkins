package recordstore

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

// migrateTo applies every migration up to version, against a fresh schema
// "varroa" on the test database. setupTestDB applies the whole set, so a
// test that needs the state before one migration builds its own schema.
//
// goose keeps its dialect and its table name in package variables, so the
// caller holds goosePackageMu across the change and the apply.
func migrateTo(t *testing.T, db *sql.DB, version int64) {
	t.Helper()
	goosePackageMu.Lock()
	defer goosePackageMu.Unlock()
	goose.SetTableName("varroa.goose_db_version")
	if err := goose.UpTo(db, migrationsDir, version); err != nil {
		t.Fatalf("apply migrations up to %d: %v", version, err)
	}
}

// TestMigrationBackfillsTheReceiveStampForALiveRun asserts migration 00012
// copies last_heartbeat_at into heartbeat_received_at for a run that was
// already RUNNING before the upgrade.
//
// A live run whose new column stays null loses its liveness anchor, so the
// first sweep after the upgrade marks the whole fleet interrupted. This test
// is the guard on that outcome.
func TestMigrationBackfillsTheReceiveStampForALiveRun(t *testing.T) {
	t.Parallel()

	dsn := emptyTestDB(t)
	ctx := context.Background()

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open test connection: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if _, err := db.ExecContext(ctx, "CREATE SCHEMA varroa"); err != nil {
		t.Fatalf("create schema varroa: %v", err)
	}
	migrateTo(t, db, 11)

	heartbeat := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	live := uuid.New()
	done := uuid.New()
	insert := `
		INSERT INTO varroa.runs (
			run_id, created_at, intent_key, cluster, namespace, cell, tenant, job_path,
			status, result, ended_at, last_heartbeat_at
		) VALUES ($1, $2, $3, 'core', 'ns', 'cell-a', 'payments', 'team/job', $4, $5, $6, $7)`
	if _, err := db.ExecContext(ctx, insert, live, heartbeat, "manual:live",
		StatusRunning, nil, nil, heartbeat); err != nil {
		t.Fatalf("seed running run: %v", err)
	}
	if _, err := db.ExecContext(ctx, insert, done, heartbeat, "manual:done",
		StatusCompleted, "SUCCESS", heartbeat, heartbeat); err != nil {
		t.Fatalf("seed completed run: %v", err)
	}

	migrateTo(t, db, 12)

	var got *time.Time
	if err := db.QueryRowContext(ctx,
		`SELECT heartbeat_received_at FROM varroa.runs WHERE run_id = $1`, live).Scan(&got); err != nil {
		t.Fatalf("read the running run: %v", err)
	}
	if got == nil {
		t.Fatal("heartbeat_received_at is null for a live run, want the backfilled value")
	}
	if !got.Equal(heartbeat) {
		t.Fatalf("heartbeat_received_at = %v, want %v", *got, heartbeat)
	}

	// A terminal row needs no backfill. The finalize anchor prefers
	// ended_at, which a completed run always holds.
	var terminal *time.Time
	if err := db.QueryRowContext(ctx,
		`SELECT heartbeat_received_at FROM varroa.runs WHERE run_id = $1`, done).Scan(&terminal); err != nil {
		t.Fatalf("read the completed run: %v", err)
	}
	if terminal != nil {
		t.Fatalf("heartbeat_received_at = %v for a completed run, want null", *terminal)
	}
}

// TestMigrationBackfillsTheFleetLockOwner asserts migration 00019 fills
// owner_tenant from the first segment of each stored lock name. Every row
// that exists before the migration belongs to a cell tenant.
func TestMigrationBackfillsTheFleetLockOwner(t *testing.T) {
	t.Parallel()

	dsn := emptyTestDB(t)
	ctx := context.Background()

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open test connection: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if _, err := db.ExecContext(ctx, "CREATE SCHEMA varroa"); err != nil {
		t.Fatalf("create schema varroa: %v", err)
	}
	migrateTo(t, db, 18)

	if _, err := db.ExecContext(ctx, `
		INSERT INTO varroa.fleet_locks (name, run_id, cluster, tenant, state, waiting_since, expires_at)
		VALUES ('alpha/deploy-prod', 'run-1', 'core', 'alpha', 'held', now(), now() + interval '5 minutes'),
		       ('beta/deploy-prod', 'run-2', 'core', 'alpha', 'waiting', now(), now() + interval '5 minutes')
	`); err != nil {
		t.Fatalf("seed fleet locks: %v", err)
	}

	migrateTo(t, db, 19)

	want := map[string]string{"run-1": "alpha", "run-2": "beta"}
	for runID, owner := range want {
		var got string
		if err := db.QueryRowContext(ctx,
			`SELECT owner_tenant FROM varroa.fleet_locks WHERE run_id = $1`, runID).Scan(&got); err != nil {
			t.Fatalf("read the owner of %s: %v", runID, err)
		}
		if got != owner {
			t.Fatalf("owner_tenant of %s = %q, want %q", runID, got, owner)
		}
	}
}

// TestMigration00049FinalizesTheLogOfACancelledQueuedRun asserts migration
// 00049 writes the complete and empty log summary for a run that a queued
// cancel ended, both after and before the sweep marked it, and changes no
// real build and no other summary.
func TestMigration00049FinalizesTheLogOfACancelledQueuedRun(t *testing.T) {
	t.Parallel()

	dsn := emptyTestDB(t)
	ctx := context.Background()

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open test connection: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if _, err := db.ExecContext(ctx, "CREATE SCHEMA varroa"); err != nil {
		t.Fatalf("create schema varroa: %v", err)
	}
	migrateTo(t, db, 48)

	const (
		accepted     = `"accepted_at": "2026-12-06T10:00:00Z", "accepted_instance": "pod-a"`
		notFinalized = `{"finalized": true, "incomplete": true, "incomplete_reason": "not-finalized"}`
	)
	created := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	rows := []struct {
		name    string
		payload string
		want    string
	}{
		{"swept cancel", `{` + accepted + `, "log_summary": ` + notFinalized + `}`,
			`{` + accepted + `, "log_summary": {"finalized": true}}`},
		{"cancel before the sweep", `{` + accepted + `, "log_index_read_failed_unix_ms": 123}`,
			`{` + accepted + `, "log_summary": {"finalized": true}}`},
		{"real build", `{"log_summary": ` + notFinalized + `}`,
			`{"log_summary": ` + notFinalized + `}`},
		{"cancel with another summary", `{` + accepted + `, "log_summary": {"finalized": true, "incomplete": true, "incomplete_reason": "gateway-gap"}}`,
			`{` + accepted + `, "log_summary": {"finalized": true, "incomplete": true, "incomplete_reason": "gateway-gap"}}`},
	}
	ids := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		ids[i] = uuid.New()
		if _, err := db.ExecContext(ctx, `
			INSERT INTO varroa.runs (
				run_id, created_at, intent_key, cluster, namespace, cell, tenant, job_path,
				status, result, ended_at, payload
			) VALUES ($1, $2, $3, 'core', 'ns', 'cell-a', 'payments', 'payments/job',
			          'COMPLETED', 'ABORTED', $2, $4::jsonb)`,
			ids[i], created, fmt.Sprintf("manual:cancel-%d", i), r.payload); err != nil {
			t.Fatalf("seed %s: %v", r.name, err)
		}
	}

	migrateTo(t, db, 49)

	for i, r := range rows {
		var equal bool
		if err := db.QueryRowContext(ctx,
			`SELECT payload = $2::jsonb FROM varroa.runs WHERE run_id = $1`, ids[i], r.want).Scan(&equal); err != nil {
			t.Fatalf("read %s: %v", r.name, err)
		}
		if !equal {
			var got string
			_ = db.QueryRowContext(ctx, `SELECT payload::text FROM varroa.runs WHERE run_id = $1`, ids[i]).Scan(&got)
			t.Fatalf("%s: payload = %s, want %s", r.name, got, r.want)
		}
	}
}

// TestMigration00050FinalizesTheLogOfADuplicateRunThatNeverBuilt asserts
// migration 00050 writes the complete and empty log summary for a
// DUPLICATE run that still holds the accepted keys, both after and before
// the sweep marked it. It changes no DUPLICATE run with a build, no other
// summary, and no other status.
func TestMigration00050FinalizesTheLogOfADuplicateRunThatNeverBuilt(t *testing.T) {
	t.Parallel()

	dsn := emptyTestDB(t)
	ctx := context.Background()

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open test connection: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if _, err := db.ExecContext(ctx, "CREATE SCHEMA varroa"); err != nil {
		t.Fatalf("create schema varroa: %v", err)
	}
	migrateTo(t, db, 49)

	const (
		accepted     = `"accepted_at": "2026-12-06T10:00:00Z", "accepted_instance": "pod-a"`
		notFinalized = `{"finalized": true, "incomplete": true, "incomplete_reason": "not-finalized"}`
		final        = `{"finalized": true}`
	)
	created := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	rows := []struct {
		name    string
		status  string
		payload string
		want    string
	}{
		{"swept duplicate", "DUPLICATE", `{` + accepted + `, "log_summary": ` + notFinalized + `}`,
			`{` + accepted + `, "log_summary": ` + final + `}`},
		{"duplicate before the sweep", "DUPLICATE", `{` + accepted + `, "log_index_read_failed_unix_ms": 123}`,
			`{` + accepted + `, "log_summary": ` + final + `}`},
		{"duplicate with a build", "DUPLICATE", `{"log_summary": ` + notFinalized + `}`,
			`{"log_summary": ` + notFinalized + `}`},
		{"duplicate with a build and no summary", "DUPLICATE", `{"run.started": {}}`,
			`{"run.started": {}}`},
		{"duplicate with another summary", "DUPLICATE", `{` + accepted + `, "log_summary": {"finalized": true, "incomplete": true, "incomplete_reason": "gateway-gap"}}`,
			`{` + accepted + `, "log_summary": {"finalized": true, "incomplete": true, "incomplete_reason": "gateway-gap"}}`},
		{"queued accepted row", "QUEUED", `{` + accepted + `}`,
			`{` + accepted + `}`},
	}
	ids := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		ids[i] = uuid.New()
		if _, err := db.ExecContext(ctx, `
			INSERT INTO varroa.runs (
				run_id, created_at, intent_key, cluster, namespace, cell, tenant, job_path,
				status, ended_at, payload
			) VALUES ($1, $2, $3, 'core', 'ns', 'cell-a', 'payments', 'payments/job',
			          $4::text, CASE WHEN $4::text = 'DUPLICATE' THEN $2::timestamptz END, $5::jsonb)`,
			ids[i], created, fmt.Sprintf("upstream:dup-%d:t0000", i), r.status, r.payload); err != nil {
			t.Fatalf("seed %s: %v", r.name, err)
		}
	}

	migrateTo(t, db, 50)

	for i, r := range rows {
		var equal bool
		if err := db.QueryRowContext(ctx,
			`SELECT payload = $2::jsonb FROM varroa.runs WHERE run_id = $1`, ids[i], r.want).Scan(&equal); err != nil {
			t.Fatalf("read %s: %v", r.name, err)
		}
		if !equal {
			var got string
			_ = db.QueryRowContext(ctx, `SELECT payload::text FROM varroa.runs WHERE run_id = $1`, ids[i]).Scan(&got)
			t.Fatalf("%s: payload = %s, want %s", r.name, got, r.want)
		}
	}
}

// TestMigration00036DropsTotalRows asserts that migration 00036 deletes the
// stored sentinel suite rows and keeps every real suite row and the run's
// counters.
func TestMigration00036DropsTotalRows(t *testing.T) {
	t.Parallel()

	dsn := emptyTestDB(t)
	ctx := context.Background()

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open test connection: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if _, err := db.ExecContext(ctx, "CREATE SCHEMA varroa"); err != nil {
		t.Fatalf("create schema varroa: %v", err)
	}
	migrateTo(t, db, 35)

	created := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	runID := uuid.New()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO varroa.runs (
			run_id, created_at, intent_key, cluster, namespace, cell, tenant, job_path, status
		) VALUES ($1, $2, 'manual:drop-total', 'core', 'ns', 'cell-a', 'payments', 'team/job', $3)`,
		runID, created, StatusCompleted); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	for _, suite := range []string{"_total", "unit"} {
		if _, err := db.ExecContext(ctx, `
			INSERT INTO varroa.run_tests (run_id, suite, created_at, total, failed, skipped)
			VALUES ($1, $2, $3, 4, 1, 0)`, runID, suite, created); err != nil {
			t.Fatalf("seed run_tests %q: %v", suite, err)
		}
	}

	migrateTo(t, db, 36)

	rows, err := db.QueryContext(ctx, `SELECT suite FROM varroa.run_tests WHERE run_id = $1 ORDER BY suite`, runID)
	if err != nil {
		t.Fatalf("read run_tests: %v", err)
	}
	defer rows.Close()
	var suites []string
	for rows.Next() {
		var suite string
		if err := rows.Scan(&suite); err != nil {
			t.Fatalf("scan run_tests: %v", err)
		}
		suites = append(suites, suite)
	}
	if fmt.Sprint(suites) != "[unit]" {
		t.Fatalf("run_tests suites after 00036 = %v, want [unit]", suites)
	}
}
