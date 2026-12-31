package recordstore

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// partitionOf answers the partition of runs that holds run.
func (fx *taskFixture) partitionOf(t *testing.T, run taskTestRun) partitionInfo {
	t.Helper()
	var name string
	if err := fx.db.QueryRow(`SELECT c.relname FROM varroa.runs r JOIN pg_class c ON c.oid = r.tableoid WHERE r.run_id = $1`,
		run.id).Scan(&name); err != nil {
		t.Fatalf("read the partition of a run: %v", err)
	}
	partitions, err := listPartitions(context.Background(), fx.pool, "runs")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range partitions {
		if p.name == name {
			return p
		}
	}
	t.Fatalf("the partition %s is not in the list", name)
	return partitionInfo{}
}

func (fx *taskFixture) wantPartition(t *testing.T, p partitionInfo, want bool) {
	t.Helper()
	var exists bool
	if err := fx.db.QueryRow(`SELECT to_regclass('varroa.' || $1) IS NOT NULL`, p.name).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists != want {
		t.Fatalf("the partition exists = %v, want %v", exists, want)
	}
}

type dropOutcome struct {
	gone bool
	err  error
}

// drop drops the partition p. The answer arrives on the channel.
func (fx *taskFixture) drop(p partitionInfo) <-chan dropOutcome {
	done := make(chan dropOutcome, 1)
	go func() {
		gone, err := dropRunsPartition(context.Background(), fx.pool, p, testGrace, slog.New(slog.DiscardHandler))
		done <- dropOutcome{gone, err}
	}()
	return done
}

// finalRow gives a run that ended, with one final link row.
func (fx *taskFixture) finalRow(t *testing.T) taskTestRun {
	t.Helper()
	run, _, session := fx.linked(t)
	fx.endSession(t, session, "completed")
	fx.completeWith(t, run, "SUCCESS")
	fx.maintain(t, MaintenanceConfig{})
	fx.wantFinal(t, run, true)
	return run
}

func TestPartitionHold(t *testing.T) {
	t.Parallel()

	t.Run("A partition with one held run", func(t *testing.T) {
		fx := newTaskFixture(t)
		other := fx.finalRow(t)
		held, _, session := fx.linked(t)
		fx.completeWith(t, held, "SUCCESS")
		p := fx.partitionOf(t, held)
		if logs := fx.maintenanceRound(t, 100*testDay); !strings.Contains(logs, "level=INFO") || !strings.Contains(logs, p.name) {
			t.Errorf("the log does not name the kept partition: %s", logs)
		}
		fx.wantPartition(t, p, true)
		for _, run := range []taskTestRun{other, held} {
			fx.wantRun(t, run, true)
			fx.wantRows(t, run, 1)
			if countRows(t, fx.pool, "run_intents", run.id) != 1 {
				t.Error("an intent of the partition is gone")
			}
		}
		fx.endSession(t, session, "completed")
		fx.maintenanceRound(t, 100*testDay)
		fx.wantPartition(t, p, false)
		fx.wantRows(t, held, 0)
		if countRows(t, fx.pool, "run_intents", held.id) != 0 {
			t.Error("the intent stays after its run")
		}
	})
	t.Run("A reservation during the drop of a partition", func(t *testing.T) {
		fx := newTaskFixture(t)
		blocked, starting := fx.finalRow(t), fx.newRun(t)
		p := fx.partitionOf(t, starting)
		// The drop holds its table locks and waits on this row.
		tx, err := fx.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.Exec(`SELECT 1 FROM varroa.run_agent_tasks WHERE run_id = $1 FOR UPDATE`, blocked.id); err != nil {
			t.Fatal(err)
		}
		dropped := fx.drop(p)
		fx.waitForLock(t, "DELETE FROM varroa.run_agent_tasks")
		// The start reads its run through the parent table.
		answered := make(chan CrossTenantResponse, 1)
		go func() {
			answered <- dispatchCrossTenant(context.Background(), CrossTenantDeps{Pool: fx.pool, AgentTaskDeps: fx.deps},
				taskRequestOf(CrossTenantKindTaskStart, starting, uuid.NewString()))
		}()
		fx.waitForLock(t, "FROM varroa.runs")
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if got := <-dropped; got.err != nil || !got.gone {
			t.Fatalf("drop = %+v", got)
		}
		if got := <-answered; got.Error != "" || got.Task != nil || got.ReasonCode == "" {
			t.Fatalf("the start answers %+v, want a refusal", got)
		}
		fx.wantPartition(t, p, false)
		fx.wantRows(t, starting, 0)
	})
	t.Run("A reservation before the lock of the drop", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		p := fx.partitionOf(t, run)
		tx, err := fx.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.Exec(`SELECT 1 FROM varroa.runs WHERE run_id = $1 FOR SHARE`, run.id); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO varroa.run_agent_tasks
				(run_id, run_created_at, step_id, attempt, cluster, tenant, job_path, admission, start_mode)
			SELECT run_id, created_at, 'step', 1, cluster, tenant, job_path, 'pending', 'started'
			  FROM varroa.runs WHERE run_id = $1`, run.id); err != nil {
			t.Fatal(err)
		}
		dropped := fx.drop(p)
		fx.waitForLock(t, "LOCK TABLE ONLY varroa.runs")
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if got := <-dropped; got.err != nil || got.gone {
			t.Fatalf("drop = %+v, want the partition kept", got)
		}
		fx.wantPartition(t, p, true)
		fx.wantRun(t, run, true)
		fx.wantRows(t, run, 1)
	})
	t.Run("The test of the hold uses its index", func(t *testing.T) {
		fx := newTaskFixture(t)
		tx, err := fx.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		// The table of a test is too small for the planner to select an index alone.
		if _, err := tx.Exec(`SET LOCAL enable_seqscan = off`); err != nil {
			t.Fatal(err)
		}
		rows, err := tx.Query(`EXPLAIN `+runsPartitionHeldSQL(testGrace), time.Now(), time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		var plan strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan.WriteString(line + "\n")
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan.String(), "run_agent_tasks_run_created_idx") {
			t.Fatalf("the plan does not use the index:\n%s", plan.String())
		}
	})
}

func TestPartitionDropDeletesLinkRows(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	run := fx.finalRow(t)
	p := fx.partitionOf(t, run)
	// The view makes the drop of the table fail after the delete of the rows.
	if _, err := fx.db.Exec(`CREATE VIEW varroa.keeps_partition AS SELECT run_id FROM varroa.` + p.name); err != nil {
		t.Fatal(err)
	}
	if got := <-fx.drop(p); got.err == nil || !strings.Contains(got.err.Error(), "depend") || got.gone {
		t.Fatalf("drop = %+v, want the fault of the view", got)
	}
	fx.wantPartition(t, p, true)
	fx.wantRun(t, run, true)
	fx.wantRows(t, run, 1)

	if _, err := fx.db.Exec(`DROP VIEW varroa.keeps_partition`); err != nil {
		t.Fatal(err)
	}
	if got := <-fx.drop(p); got.err != nil || !got.gone {
		t.Fatalf("drop = %+v", got)
	}
	fx.wantPartition(t, p, false)
	fx.wantRows(t, run, 0)
}

func TestPartitionLockTimeout(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	run := fx.newRun(t)
	fx.completeWith(t, run, "SUCCESS")
	p := fx.partitionOf(t, run)
	session := fx.seedSession(t, taskSession{state: "completed"})
	// The first round makes the partitions of its time, which needs the parent.
	now := time.Now().UTC().Add(100 * testDay)
	if err := EnsurePartitions(context.Background(), fx.pool, now, 30*testDay); err != nil {
		t.Fatal(err)
	}
	reader, err := fx.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Rollback() }()
	if _, err := reader.Exec(`SELECT 1 FROM varroa.runs LIMIT 1`); err != nil {
		t.Fatal(err)
	}
	logs := fx.maintenanceRound(t, 100*testDay)
	fx.wantPartition(t, p, true)
	if !strings.Contains(logs, "level=INFO") || !strings.Contains(logs, p.name) || !strings.Contains(logs, lockNotAvailableCode) {
		t.Errorf("the log does not name the kept partition: %s", logs)
	}
	var stays bool
	if err := fx.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM varroa.agent_sessions WHERE id = $1)`, session).Scan(&stays); err != nil || stays {
		t.Errorf("a later step of the round did not run: %v, %v", stays, err)
	}
	if err := reader.Commit(); err != nil {
		t.Fatal(err)
	}
	fx.maintenanceRound(t, 100*testDay)
	fx.wantPartition(t, p, false)
}
