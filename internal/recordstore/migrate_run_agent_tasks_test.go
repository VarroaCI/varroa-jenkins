package recordstore

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pressly/goose/v3"
)

// insertMarkerRow inserts one link row with only the columns that a marker
// row needs. The first placeholder is the run id.
const insertMarkerRow = `
	INSERT INTO varroa.run_agent_tasks
	  (run_id, run_created_at, step_id, attempt, cluster, tenant, job_path, admission)
	VALUES ($1, now(), 'step-1', 1, 'core', 'acme', 'acme/app', 'cancelled')`

// TestRunAgentTasksMigration applies migration 00058. The migration reads no
// feature setting, so the table exists on each install.
func TestRunAgentTasksMigration(t *testing.T) {
	t.Parallel()

	t.Run("A fresh database gains the table", func(t *testing.T) {
		db := setupTestDB(t)
		ctx := context.Background()
		var key string
		if err := db.QueryRowContext(ctx, `
			SELECT pg_get_constraintdef(oid) FROM pg_constraint
			WHERE conrelid = 'varroa.run_agent_tasks'::regclass AND contype = 'p'`).Scan(&key); err != nil {
			t.Fatalf("read the primary key: %v", err)
		}
		if key != "PRIMARY KEY (run_id, step_id, attempt)" {
			t.Fatalf("primary key = %q", key)
		}
		assertInt(ctx, t, db, 0, `
			SELECT count(*) FROM pg_constraint
			WHERE conrelid = 'varroa.run_agent_tasks'::regclass AND contype = 'f'`, "foreign keys")
	})

	t.Run("The migration runs with the feature off", func(t *testing.T) {
		db := emptyVarroaDB(t)
		ctx := context.Background()
		migrateTo(t, db, 57)
		runID := insertPlainRun(t, db)

		migrateTo(t, db, 58)
		assertInt(ctx, t, db, 0, "SELECT count(*) FROM varroa.run_agent_tasks", "link rows")
		assertInt(ctx, t, db, 1, `
			SELECT count(*) FROM varroa.runs
			WHERE num_nonnulls(build_class, source_branch, revision_decision,
			                   trusted_repository, trusted_ref, trusted_commit) = 0`,
			"runs with six empty columns")

		if _, err := db.ExecContext(ctx, insertMarkerRow, runID); err != nil {
			t.Fatalf("insert a marker row: %v", err)
		}
		assertRejects(ctx, t, db, `
			INSERT INTO varroa.run_agent_tasks
			  (run_id, run_created_at, step_id, attempt, cluster, tenant, job_path, admission)
			VALUES ($1, now(), 'step-1', 1, 'core', 'acme', 'acme/app', 'lost')`, "an unknown admission")

		goosePackageMu.Lock()
		goose.SetTableName("varroa.goose_db_version")
		err := goose.DownTo(db, migrationsDir, 57)
		goosePackageMu.Unlock()
		if err != nil {
			t.Fatalf("reverse migration 00058: %v", err)
		}
		assertInt(ctx, t, db, 1, "SELECT count(*) FROM varroa.runs", "runs after the down step")
		assertInt(ctx, t, db, 0, `
			SELECT count(*) FROM information_schema.columns
			WHERE table_schema = 'varroa' AND (table_name = 'run_agent_tasks'
			   OR (table_name = 'runs' AND column_name IN ('build_class', 'source_branch', 'revision_decision',
			       'trusted_repository', 'trusted_ref', 'trusted_commit')))`,
			"columns of the migration after the down step")
		assertInt(ctx, t, db, 0, `
			SELECT count(*) FROM pg_indexes
			WHERE schemaname = 'varroa' AND indexname = 'agent_sessions_pipeline_key_idx'`,
			"unique index after the down step")
	})
}

// insertPlainRun inserts one running run with no column of migration 00058.
func insertPlainRun(t *testing.T, db *sql.DB) uuid.UUID {
	t.Helper()
	runID := uuid.New()
	if _, err := db.Exec(`
		INSERT INTO varroa.runs
		  (run_id, created_at, intent_key, cluster, namespace, cell, tenant, job_path, status)
		VALUES ($1, now(), 'manual:before', 'core', 'jenkins', 'cell-a', 'acme', 'acme/app', 'RUNNING')`,
		runID); err != nil {
		t.Fatalf("insert a run: %v", err)
	}
	return runID
}

// TestRunAgentTasksMigrationBoundsItsLockWait holds a lock on runs that the
// migration needs. The migration gives up with its own lock timeout and leaves
// nothing behind, and the next run of the file applies it.
func TestRunAgentTasksMigrationBoundsItsLockWait(t *testing.T) {
	t.Parallel()

	db := emptyVarroaDB(t)
	ctx := context.Background()
	migrateTo(t, db, 57)
	insertPlainRun(t, db)

	reader, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin the reader: %v", err)
	}
	defer func() { _ = reader.Rollback() }()
	if _, err := reader.ExecContext(ctx, "SELECT count(*) FROM varroa.runs"); err != nil {
		t.Fatalf("read runs: %v", err)
	}

	goosePackageMu.Lock()
	goose.SetTableName("varroa.goose_db_version")
	upCtx, cancel := context.WithTimeout(ctx, time.Minute)
	err = goose.UpToContext(upCtx, db, migrationsDir, 58)
	cancel()
	goosePackageMu.Unlock()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("migration under a held lock: error = %v, want lock_not_available", err)
	}
	assertInt(ctx, t, db, 0, `
		SELECT count(*) FROM pg_class
		WHERE relname IN ('run_agent_tasks', 'agent_sessions_pipeline_key_idx')`, "objects of the stopped migration")

	if err := reader.Rollback(); err != nil {
		t.Fatalf("end the reader: %v", err)
	}
	migrateTo(t, db, 58)
	assertInt(ctx, t, db, 1, "SELECT count(*) FROM varroa.runs WHERE build_class IS NULL", "runs after the second try")
}

// emptyVarroaDB opens an empty database that holds only the schema "varroa".
func emptyVarroaDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgx", emptyTestDB(t))
	if err != nil {
		t.Fatalf("open test connection: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(context.Background(), "CREATE SCHEMA varroa"); err != nil {
		t.Fatalf("create schema varroa: %v", err)
	}
	return db
}

// TestPipelineKeyIsUnique proves that two sessions cannot have one trigger key
// of a pipeline start, and that another trigger key can repeat.
func TestPipelineKeyIsUnique(t *testing.T) {
	t.Parallel()

	db := setupTestDB(t)
	ctx := context.Background()
	insert := func(key string) error {
		_, err := db.ExecContext(ctx, `
			INSERT INTO varroa.agent_sessions
			  (id, kind, principal, cluster, provider, model, key_source, data_sharing, state, started_at, context)
			VALUES ($1, 'agent_task', 'p', 'core', '', '', 'tenant', 'none', 'completed', now(),
			        jsonb_build_object('trigger', jsonb_build_object('key', $2::text)))`, uuid.New(), key)
		return err
	}

	t.Run("The database refuses a second session of one key", func(t *testing.T) {
		if err := insert("pipeline:r1:s1:a1"); err != nil {
			t.Fatalf("insert the first session: %v", err)
		}
		err := insert("pipeline:r1:s1:a1")
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "agent_sessions_pipeline_key_idx" {
			t.Fatalf("second session: error = %v, want a violation of agent_sessions_pipeline_key_idx", err)
		}
		if err := insert("pipeline:r1:s1:a2"); err != nil {
			t.Fatalf("insert the second attempt: %v", err)
		}
	})

	t.Run("Another key can repeat after its window", func(t *testing.T) {
		for range 2 {
			if err := insert("cron:2026-01-01T00:00:00Z"); err != nil {
				t.Fatalf("insert a session with a cron key: %v", err)
			}
		}
	})
}
