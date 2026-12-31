package recordstore

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func (fx *taskFixture) wantRun(t *testing.T, run taskTestRun, want bool) {
	t.Helper()
	if got := runExists(t, fx.pool, run.id); got != want {
		t.Fatalf("the run exists = %v, want %v", got, want)
	}
}

func (fx *taskFixture) deleteTenantRuns(t *testing.T, store ObjectDeleter) (int, error) {
	t.Helper()
	return deleteTenantExpiredRuns(context.Background(), fx.pool, store, time.Now().UTC().Add(40*testDay),
		storeWindow, testGrace, tenantRetentionRoundBudget)
}

func TestHeldRun(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	newFixture := func(t *testing.T) *taskFixture {
		fx := newTaskFixture(t)
		setTenantRetention(t, fx.pool, `{"retention":{"runs":"30d"}}`)
		return fx
	}
	// ended gives an expired run with one final row.
	ended := func(t *testing.T, fx *taskFixture) taskTestRun {
		run, _, session := fx.linked(t)
		fx.endSession(t, session, "completed")
		fx.completeWith(t, run, "SUCCESS")
		fx.maintain(t, MaintenanceConfig{})
		fx.wantFinal(t, run, true)
		return run
	}

	t.Run("An expired run with a live task run", func(t *testing.T) {
		fx := newFixture(t)
		run, _, session := fx.linked(t)
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET start_mode = 'started', waited = false WHERE run_id = $1`, run.id)
		fx.exec(t, `UPDATE varroa.agent_sessions SET state = 'waiting_approval' WHERE id = $1`, session)
		fx.completeWith(t, run, "SUCCESS")
		free := fx.newRun(t)
		fx.completeWith(t, free, "SUCCESS")
		fx.maintenanceRound(t, 40*testDay)
		fx.wantRun(t, run, true)
		fx.wantRows(t, run, 1)
		if countRows(t, fx.pool, "run_intents", run.id) != 1 {
			t.Error("the intent of the held run is gone")
		}
		fx.wantRun(t, free, false)
	})
	t.Run("Held runs do not stop the others", func(t *testing.T) {
		fx := newFixture(t)
		seed := func(first, count int) {
			fx.exec(t, `INSERT INTO varroa.runs
					(run_id, created_at, intent_key, cluster, namespace, cell, tenant, job_path, status, result)
				SELECT gen_random_uuid(), now() + n * interval '1 millisecond', 'manual:' || n, $1, $2, 'cell-a', $3, $4, 'COMPLETED', 'SUCCESS'
				  FROM generate_series($5::int, $6::int) AS n`, testCluster, testNamespace, testTenant, testJobPath, first, first+count-1)
		}
		held := tenantRetentionJobBatch + 1
		seed(1, held)
		fx.exec(t, `INSERT INTO varroa.run_agent_tasks
				(run_id, run_created_at, step_id, attempt, cluster, tenant, job_path, admission, start_mode)
			SELECT run_id, created_at, 'step', 1, cluster, tenant, job_path, 'accepted', 'started' FROM varroa.runs`)
		seed(held+1, 10)
		if n, err := fx.deleteTenantRuns(t, nil); err != nil || n != 10 {
			t.Fatalf("deleted = %d, %v, want 10", n, err)
		}
		var stay, rows int
		if err := fx.db.QueryRow(`SELECT count(*), count(t.run_id) FROM varroa.runs r
			LEFT JOIN varroa.run_agent_tasks t ON t.run_id = r.run_id`).Scan(&stay, &rows); err != nil {
			t.Fatal(err)
		}
		if stay != held || rows != held {
			t.Fatalf("%d runs with %d link rows stay, want %d", stay, rows, held)
		}
	})
	t.Run("A reservation arrives before the delete", func(t *testing.T) {
		fx := newFixture(t)
		run := fx.newRun(t)
		fx.completeWith(t, run, "SUCCESS")
		cutoff := time.Now().Add(testDay)
		ids, err := selectExpiredRunIDs(ctx, fx.pool, testCluster, testTenant, testJobPath, cutoff, testGrace, 10)
		if err != nil || len(ids) != 1 {
			t.Fatalf("expired = %v, %v", ids, err)
		}
		// The start holds the lock of its run, as each writer of a new row does. The
		// delete waits for it.
		tx, err := fx.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.Exec(`SELECT 1 FROM varroa.runs WHERE run_id = $1 FOR SHARE`, run.id); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO varroa.run_agent_tasks
				(run_id, run_created_at, step_id, attempt, cluster, tenant, job_path, admission, start_mode, waited)
			SELECT run_id, created_at, 'step', 1, cluster, tenant, job_path, 'pending', 'waited', true
			  FROM varroa.runs WHERE run_id = $1`, run.id); err != nil {
			t.Fatal(err)
		}
		type outcome struct {
			n   int
			err error
		}
		done := make(chan outcome, 1)
		go func() {
			n, err := purgeRunBatch(ctx, fx.pool, nil, ids, cutoff, testGrace)
			done <- outcome{n, err}
		}()
		fx.waitForLock(t, "FROM varroa.runs")
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if got := <-done; got.err != nil || got.n != 0 {
			t.Fatalf("deleted = %+v, want none", got)
		}
		fx.wantRun(t, run, true)
		fx.wantRows(t, run, 1)
	})
	t.Run("The tenant window ends a run", func(t *testing.T) {
		fx := newFixture(t)
		run := ended(t, fx)
		if n, err := fx.deleteTenantRuns(t, nil); err != nil || n != 1 {
			t.Fatalf("deleted = %d, %v", n, err)
		}
		fx.wantRun(t, run, false)
		fx.wantRows(t, run, 0)
	})
	t.Run("A failed delete keeps both", func(t *testing.T) {
		fx := newFixture(t)
		run := ended(t, fx)
		if _, err := fx.db.Exec(`
			CREATE FUNCTION varroa.refuse_delete() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'the test refuses the delete'; END $$;
			CREATE TRIGGER refuse_delete BEFORE DELETE ON varroa.runs
			FOR EACH ROW EXECUTE FUNCTION varroa.refuse_delete()`); err != nil {
			t.Fatal(err)
		}
		if _, err := fx.deleteTenantRuns(t, nil); err == nil || !strings.Contains(err.Error(), "refuses the delete") {
			t.Fatalf("the delete did not fail at the run: %v", err)
		}
		fx.wantRun(t, run, true)
		fx.wantRows(t, run, 1)
	})
	t.Run("The sweep of the intents", func(t *testing.T) {
		fx := newFixture(t)
		// The first intent is older than each partition. The second one has no build
		// record.
		old, _, session := fx.linked(t)
		fx.completeWith(t, old, "SUCCESS")
		fx.exec(t, `UPDATE varroa.run_intents SET created_at = '2020-01-01' WHERE run_id = $1`, old.id)
		bare, _, _ := fx.linked(t)
		fx.exec(t, `UPDATE varroa.run_intents SET state = 'GRANTED' WHERE run_id = $1`, bare.id)
		fx.exec(t, `UPDATE varroa.runs SET payload = COALESCE(payload, '{}') || '{"accepted_at":"2020-01-01T00:00:00Z"}' WHERE run_id = $1`, bare.id)
		sweep := func(wantOld, wantBare int) {
			t.Helper()
			if _, _, err := sweepIntents(ctx, fx.pool, time.Now().Add(10*testDay), testGrace); err != nil {
				t.Fatal(err)
			}
			if a, b := countRows(t, fx.pool, "run_intents", old.id), countRows(t, fx.pool, "run_intents", bare.id); a != wantOld || b != wantBare {
				t.Fatalf("intents = %d, %d, want %d, %d", a, b, wantOld, wantBare)
			}
		}
		sweep(1, 1)
		fx.endSession(t, session, "completed")
		fx.maintain(t, MaintenanceConfig{})
		fx.exec(t, `DELETE FROM varroa.run_agent_tasks WHERE run_id = $1`, bare.id)
		sweep(0, 0)
	})
}

// TestPurgeLocksRunsInOrder proves that the purge locks its runs in the order of
// run_id, as the link round does. The run with the higher id is in the older
// partition, so a purge with no order locks it first.
func TestPurgeLocksRunsInOrder(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool, db := setupLedgerPool(t)
	partitions, err := listPartitions(ctx, pool, "runs")
	if err != nil || len(partitions) < 2 {
		t.Fatalf("partitions = %+v, %v", partitions, err)
	}
	slices.SortFunc(partitions, func(a, b partitionInfo) int { return a.lower.Compare(b.lower) })
	low, high := "00000000-0000-7000-8000-000000000001", "ffffffff-ffff-7fff-bfff-ffffffffffff"
	for id, created := range map[string]time.Time{high: partitions[0].lower, low: partitions[1].lower} {
		if _, err := db.Exec(`INSERT INTO varroa.runs
				(run_id, created_at, intent_key, cluster, namespace, cell, tenant, job_path, status, result)
			VALUES ($1::uuid, $2, 'manual:' || $1::text, $3, $4, 'cell-a', $5, $6, 'COMPLETED', 'SUCCESS')`,
			id, created, testCluster, testNamespace, testTenant, testJobPath); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`SELECT 1 FROM varroa.runs WHERE run_id = $1 FOR SHARE`, low); err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		n   int
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		n, err := purgeRunBatch(ctx, pool, nil, []string{high, low}, partitions[1].upper, testGrace)
		done <- outcome{n, err}
	}()
	(&taskFixture{pool: pool, db: db}).waitForLock(t, "FROM varroa.runs")
	// The purge waits for the lower id, so it must not hold the higher one.
	if _, err := tx.Exec(`SELECT 1 FROM varroa.runs WHERE run_id = $1 FOR SHARE NOWAIT`, high); err != nil {
		t.Errorf("the purge holds the higher id while it waits for the lower one: %v", err)
	}
	_ = tx.Rollback()
	if got := <-done; got.err != nil || got.n != 2 {
		t.Fatalf("deleted = %+v, want 2", got)
	}
}

// TestOrphanRepairWaitsForThePurge starts the repair of a lost link row while the
// retention deletes the run. The repair must not write a row without its run.
func TestOrphanRepairWaitsForThePurge(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	run := fx.newRun(t)
	fx.buildSession(t, run, uuid.NewString(), "running", nil)
	tx, err := fx.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM varroa.runs WHERE run_id = $1`, run.id); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- RunTaskLinkRound(context.Background(), fx.pool, TaskLinkConfig{Runs: fx.deps.Runs})
	}()
	fx.waitForLock(t, "FOR SHARE OF i, r")
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	fx.wantRows(t, run, 0)
}
