package recordstore

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
)

func TestSessionWithNoRow(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	runner := &taskRunner{}
	cancels := fx.cancelWorker(runner)
	deleteRow := func(t *testing.T, run taskTestRun) {
		t.Helper()
		fx.exec(t, `DELETE FROM varroa.run_agent_tasks WHERE run_id = $1`, run.id)
	}
	deleteRun := func(t *testing.T, run taskTestRun) {
		t.Helper()
		fx.exec(t, `DELETE FROM varroa.runs WHERE run_id = $1`, run.id)
		fx.exec(t, `DELETE FROM varroa.run_intents WHERE run_id = $1`, run.id)
	}

	t.Run("A row that is there gets its session", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		session := fx.buildSession(t, run, step, "running", nil)
		// The step runs alone here, so the scan by the key does not link first.
		conn, err := fx.pool.Acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		pass := &taskLinkPass{conn: conn}
		if err := pass.repairOrphans(context.Background()); err != nil {
			t.Fatal(err)
		}
		row := fx.oneRow(t, run)
		if row.Admission != "accepted" || row.SessionID != session.String() || row.CancelRequestedAt != nil || len(pass.changed) != 1 {
			t.Fatalf("row = %+v, changed %+v", row, pass.changed)
		}
	})
	t.Run("A row that the retention deleted", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		session := fx.buildSession(t, run, step, "running", nil)
		deleteRow(t, run)
		sent := fx.sent.count()
		fx.round(t, cancels)
		row := fx.oneRow(t, run)
		if row.Admission != "start_lost" || row.SessionID != session.String() || row.CancelReason != "late_start" ||
			row.CancelRequestedAt == nil || row.StartMode != "waited" || !row.Waited || row.TaskName != "review" ||
			row.TaskNamespace != "ns-acme" || row.State != "running" {
			t.Fatalf("row = %+v", row)
		}
		if got := fx.sent.count() - sent; got != 1 {
			t.Errorf("%d notifications for one new row", got)
		}
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStatus, run, step), taskAdmissionStartLost)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStart, run, step), taskAdmissionStartLost)
		if doJobs(cancels.next) != 1 || runner.cancels[len(runner.cancels)-1].SessionID != session.String() {
			t.Errorf("cancels = %+v", runner.cancels)
		}
	})
	t.Run("The run is gone too", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		session := fx.buildSession(t, run, step, "running", nil)
		deleteRow(t, run)
		deleteRun(t, run)
		want := pipeapi.CancelAsk{SessionID: session.String(), Reason: "late_start", Canceller: "run:acme/" + run.id.String()}
		runner.cancels = nil
		for pass := 1; pass <= 2; pass++ {
			fx.round(t, cancels)
			if len(runner.cancels) != pass-1 {
				t.Fatal("the pass itself sent a request")
			}
			doJobs(cancels.next)
			fx.wantRows(t, run, 0)
			if len(runner.cancels) != pass || runner.cancels[pass-1] != want {
				t.Fatalf("cancels after pass %d = %+v, want %+v", pass, runner.cancels, want)
			}
		}
		fx.endSession(t, session, "cancelled")
		fx.round(t, cancels)
		if n := doJobs(cancels.next); n != 0 {
			t.Fatalf("%d cancels of an ended session", n)
		}
	})
	t.Run("An ended session of an old build", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		fx.buildSession(t, run, step, "completed", nil)
		deleteRow(t, run)
		fx.round(t, cancels)
		fx.wantRows(t, run, 0)
		deleteRun(t, run)
		fx.round(t, cancels)
		fx.wantRows(t, run, 0)
		if n := doJobs(cancels.next); n != 0 {
			t.Fatalf("%d cancels", n)
		}
	})
	t.Run("A session of a person is no orphan", func(t *testing.T) {
		fx.seedSession(t, taskSession{state: "running", context: map[string]any{"trigger": map[string]any{"type": "manual", "key": "manual:1"}}})
		fx.round(t, cancels)
		if n := doJobs(cancels.next); n != 0 {
			t.Fatalf("%d cancels", n)
		}
	})
	t.Run("A caller with no key stops no other repair", func(t *testing.T) {
		bad := fx.seedSession(t, taskSession{state: "running", context: map[string]any{
			"trigger": map[string]any{"key": "pipeline:0:bad:a1"}, "caller": map[string]any{"runID": "x"}}})
		run := fx.newRun(t)
		session := fx.buildSession(t, run, uuid.NewString(), "running", nil)
		fx.round(t, cancels)
		if row := fx.oneRow(t, run); row.SessionID != session.String() {
			t.Fatalf("row = %+v", row)
		}
		fx.endSession(t, bad, "failed")
	})
	t.Run("The read uses the partial index", func(t *testing.T) {
		tx, err := fx.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.Exec(`SET LOCAL enable_seqscan = off`); err != nil {
			t.Fatal(err)
		}
		rows, err := tx.Query(`EXPLAIN `+taskOrphanSQL, "", 10)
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
		if rows.Err() != nil || !strings.Contains(plan.String(), "agent_sessions_pipeline_key_idx") {
			t.Fatalf("plan, %v:\n%s", rows.Err(), plan.String())
		}
	})
}
