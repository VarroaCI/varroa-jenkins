package recordstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/bus/bustest"
)

func (fx *taskFixture) endedForGood(t *testing.T, run taskTestRun) bool {
	t.Helper()
	var ended bool
	if err := fx.pool.QueryRow(context.Background(), `
		SELECT `+runEndedForGoodSQL("$2::bigint * interval '1 millisecond'")+`
		  FROM varroa.runs AS runs JOIN varroa.run_intents AS run_intents ON run_intents.run_id = runs.run_id
		 WHERE runs.run_id = $1`, run.id, DefaultConfirmedGoneGrace.Milliseconds()).Scan(&ended); err != nil {
		t.Fatalf("read the condition: %v", err)
	}
	return ended
}

func ago(d time.Duration) *time.Time {
	at := time.Now().Add(-d)
	return &at
}

func TestRunEndedForGood(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, run taskTestRun)
		want bool
	}{
		{"A running run", func(*testing.T, taskTestRun) {}, false},
		{"An aborted build has ended for good", func(t *testing.T, run taskTestRun) { fx.completeWith(t, run, "ABORTED") }, true},
		{"A completion with no result", func(t *testing.T, run taskTestRun) { fx.setEnd(t, run, StatusCompleted, "", "") }, true},
		{"A duplicate run has ended for good", func(t *testing.T, run taskTestRun) { fx.setEnd(t, run, StatusDuplicate, "", "") }, true},
		{"A lost cell with no resume", func(t *testing.T, run taskTestRun) { fx.markEnd(t, run, ReasonCellLost) }, true},
		{"A silent run on a live owner", func(t *testing.T, run taskTestRun) { fx.markEnd(t, run, ReasonHeartbeatLost) }, false},
		{"The owner of a silent run is confirmed gone", func(t *testing.T, run taskTestRun) {
			fx.markEnd(t, run, ReasonHeartbeatLost)
			fx.ownerGone(t, ago(time.Minute))
		}, true},
		{"A confirmation that is younger than the grace", func(t *testing.T, run taskTestRun) {
			fx.markEnd(t, run, ReasonHeartbeatLost)
			fx.ownerGone(t, ago(5*time.Second))
		}, false},
		{"The owner of a start-lost run is confirmed gone", func(t *testing.T, run taskTestRun) {
			fx.setEnd(t, run, StatusCompleted, "INTERRUPTED", ReasonStartLost)
			fx.ownerGone(t, ago(time.Minute))
		}, true},
		{"An absent owner with no proof", func(t *testing.T, run taskTestRun) {
			fx.setEnd(t, run, StatusCompleted, "INTERRUPTED", ReasonStartLost)
			fx.ownerGone(t, nil)
		}, false},
		{"A running run of a gone owner", func(t *testing.T, _ taskTestRun) { fx.ownerGone(t, ago(time.Minute)) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx.exec(t, `UPDATE varroa.tenant_placements SET dead_instances = '[]'`)
			run := fx.newRun(t)
			tc.end(t, run)
			if got := fx.endedForGood(t, run); got != tc.want {
				t.Errorf("ended for good = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestConfirmedGoneSQL compares the SQL form with confirmedGone.
func TestConfirmedGoneSQL(t *testing.T) {
	t.Parallel()

	_, db := setupLedgerPool(t)
	const grace = 30 * time.Second
	lists := map[string][]TenantSyncDeadInstance{
		"no entry":        nil,
		"no proof":        {{Instance: "pod-a", LastSeenAt: *ago(time.Hour)}},
		"old proof":       {{Instance: "pod-a", ConfirmedGoneAt: ago(time.Minute)}},
		"young proof":     {{Instance: "pod-a", ConfirmedGoneAt: ago(10 * time.Second)}},
		"other pod":       {{Instance: "pod-b", ConfirmedGoneAt: ago(time.Minute)}},
		"empty pod":       {{Instance: "", ConfirmedGoneAt: ago(time.Minute)}},
		"the second pod":  {{Instance: "pod-b"}, {Instance: "pod-a", ConfirmedGoneAt: ago(time.Minute)}},
		"a repeated pod ": {{Instance: "pod-a"}, {Instance: "pod-a", ConfirmedGoneAt: ago(time.Minute)}},
	}
	for name, dead := range lists {
		raw, err := json.Marshal(dead)
		if err != nil {
			t.Fatal(err)
		}
		for _, instance := range []any{"pod-a", "", nil} {
			want := false
			if id, _ := instance.(string); id != "" {
				for _, d := range dead {
					want = want || (d.Instance == id && confirmedGone(d, time.Now(), grace))
				}
			}
			var got sql.NullBool
			if err := db.QueryRow(`SELECT `+confirmedGoneSQL("d.dead", "d.instance", "interval '30 seconds'")+
				` FROM (SELECT $1::jsonb AS dead, $2::text AS instance) AS d`, string(raw), instance).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got.Bool != want {
				t.Errorf("%s, instance %v: %v, want %v", name, instance, got.Bool, want)
			}
		}
	}
}

// final answers taskRowFinalSQL for the only link row of run. A null value fails
// the test, because each user of the condition negates it.
func (fx *taskFixture) final(t *testing.T, run taskTestRun) bool {
	t.Helper()
	fx.wantRows(t, run, 1)
	var final sql.NullBool
	if err := fx.db.QueryRow(`SELECT `+taskRowFinalSQL(DefaultConfirmedGoneGrace)+`
		FROM varroa.run_agent_tasks t WHERE t.run_id = $1`, run.id).Scan(&final); err != nil {
		t.Fatalf("read the finality: %v", err)
	}
	if !final.Valid {
		t.Fatal("the finality is null")
	}
	return final.Bool
}

func (fx *taskFixture) wantFinal(t *testing.T, run taskTestRun, want bool) {
	t.Helper()
	if got := fx.final(t, run); got != want {
		t.Fatalf("final = %v, want %v: %+v", got, want, fx.oneRow(t, run))
	}
}

// failedStart gives a run that ended, with a row that failed at its deadline. The
// deadline is age ago, and no scan read the row.
func (fx *taskFixture) failedStart(t *testing.T, age time.Duration) (taskTestRun, string) {
	t.Helper()
	run := fx.newRun(t)
	step := fx.reserve(t, run)
	fx.exec(t, `UPDATE varroa.run_agent_tasks SET admission = 'start_lost',
		ask_deadline = now() - $2::bigint * interval '1 millisecond' WHERE run_id = $1`, run.id, age.Milliseconds())
	fx.completeWith(t, run, "FAILURE")
	return run, step
}

func TestTaskRowFinal(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	t.Run("A live task run of an ended build", func(t *testing.T) {
		run, _, _ := fx.linked(t)
		fx.completeWith(t, run, "SUCCESS")
		fx.wantFinal(t, run, false)
	})
	t.Run("An ended task run of a live build", func(t *testing.T) {
		run, _, session := fx.linked(t)
		fx.endSession(t, session, "completed")
		fx.round(t, nil)
		fx.wantFinal(t, run, false)
		fx.completeWith(t, run, "SUCCESS")
		fx.wantFinal(t, run, true)
	})
	t.Run("An end that the row does not hold yet", func(t *testing.T) {
		run, _, session := fx.linked(t)
		fx.completeWith(t, run, "SUCCESS")
		fx.endSession(t, session, "completed")
		fx.wantFinal(t, run, false)
	})
	t.Run("A task run ended before the poll", func(t *testing.T) {
		run, step, session := fx.linked(t)
		fx.markEnd(t, run, ReasonHeartbeatLost)
		fx.event(t, session, "result", `{"result":[1]}`)
		fx.endSession(t, session, "completed")
		fx.round(t, nil)
		fx.wantFinal(t, run, false)
		got := fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStatus, run, step), taskAdmissionAccepted)
		if got.State != "completed" || string(got.Result) != "[1]" {
			t.Fatalf("answer = %+v", got)
		}
		fx.ownerGone(t, ago(time.Minute))
		fx.wantFinal(t, run, true)
		fx.exec(t, `UPDATE varroa.tenant_placements SET dead_instances = '[]'`)
	})
	t.Run("A failed row waits for its scan", func(t *testing.T) {
		run, _ := fx.failedStart(t, 24*time.Hour)
		fx.wantFinal(t, run, false)
		// A scan in the hour after the deadline is no proof: a late session can follow.
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET key_scanned_at = ask_deadline + interval '59 minutes' WHERE run_id = $1`, run.id)
		fx.wantFinal(t, run, false)
	})
	t.Run("A failed row after its scan", func(t *testing.T) {
		run, _ := fx.failedStart(t, 24*time.Hour)
		fx.maintain(t, MaintenanceConfig{})
		fx.wantFinal(t, run, true)
	})
	t.Run("A marker row counts from its creation", func(t *testing.T) {
		run := fx.newRun(t)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, uuid.NewString()), taskAdmissionCancelled)
		fx.completeWith(t, run, "ABORTED")
		fx.maintain(t, MaintenanceConfig{})
		fx.wantFinal(t, run, false)
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET created_at = now() - interval '2 hours' WHERE run_id = $1`, run.id)
		fx.maintain(t, MaintenanceConfig{})
		fx.wantFinal(t, run, true)
	})
	t.Run("An owed event holds the row", func(t *testing.T) {
		run, _ := fx.cancelledRun(t)
		fx.completeWith(t, run, "ABORTED")
		fx.wantFinal(t, run, false)
		fx.cancelWorker(&taskRunner{}).writeOwedAudits(context.Background())
		fx.wantFinal(t, run, true)
	})
	t.Run("A cancel of another person owes no event", func(t *testing.T) {
		for _, by := range []string{"alice", ""} {
			run, _, session := fx.linked(t)
			fx.cancelledBy(t, session, by)
			fx.round(t, nil)
			fx.completeWith(t, run, "ABORTED")
			fx.wantFinal(t, run, true)
		}
	})
}

func TestRoundCancel(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	wantCancel := func(t *testing.T, run taskTestRun, want string) {
		t.Helper()
		fx.round(t, nil)
		row := fx.oneRow(t, run)
		if row.CancelReason != want || (row.CancelRequestedAt != nil) != (want != "") {
			t.Fatalf("cancel request = %q at %v, want %q", row.CancelReason, row.CancelRequestedAt, want)
		}
	}
	each := func(name string, fn func(t *testing.T, run taskTestRun, step string, session uuid.UUID)) {
		t.Run(name, func(t *testing.T) {
			fx.exec(t, `UPDATE varroa.tenant_placements SET dead_instances = '[]'`)
			run, step, session := fx.linked(t)
			fn(t, run, step, session)
		})
	}

	each("A failed build cancels its waited task run", func(t *testing.T, run taskTestRun, _ string, _ uuid.UUID) {
		wantCancel(t, run, "")
		fx.completeWith(t, run, "FAILURE")
		wantCancel(t, run, "build_ended")
		before := fx.wantRows(t, run, 1)
		fx.round(t, nil)
		fx.wantSameRows(t, run, before)
	})
	each("A started task run outlives its build", func(t *testing.T, run taskTestRun, _ string, _ uuid.UUID) {
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET start_mode = 'started', waited = false WHERE run_id = $1`, run.id)
		fx.completeWith(t, run, "ABORTED")
		wantCancel(t, run, "")
		wantCancel(t, run, "")
	})
	each("A joined task run ends with its build", func(t *testing.T, run taskTestRun, _ string, _ uuid.UUID) {
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET start_mode = 'started', waited = true WHERE run_id = $1`, run.id)
		fx.completeWith(t, run, "ABORTED")
		wantCancel(t, run, "build_ended")
	})
	each("A provisional mark leaves the task run alone", func(t *testing.T, run taskTestRun, _ string, session uuid.UUID) {
		fx.markEnd(t, run, ReasonHeartbeatLost)
		wantCancel(t, run, "")
		wantCancel(t, run, "")
		if row := fx.oneRow(t, run); row.State != "running" || row.SessionID != session.String() {
			t.Fatalf("row = %+v", row)
		}
	})
	each("The owner completes after the mark", func(t *testing.T, run taskTestRun, _ string, _ uuid.UUID) {
		fx.markEnd(t, run, ReasonHeartbeatLost)
		wantCancel(t, run, "")
		fx.completeWith(t, run, "FAILURE")
		wantCancel(t, run, "build_ended")
	})
	each("The owner speaks again after the mark", func(t *testing.T, run taskTestRun, step string, session uuid.UUID) {
		fx.setEnd(t, run, StatusCompleted, "INTERRUPTED", ReasonStartLost)
		wantCancel(t, run, "")
		started := newTestEnvelope(t, run.id, run.key, KindRunStarted, RunStartedPayload{})
		started.CellInstance = runningOwnerInstance
		mustApply(t, fx.g, started)
		var status string
		if err := fx.db.QueryRow(`SELECT status FROM varroa.runs WHERE run_id = $1`, run.id).Scan(&status); err != nil || status != StatusRunning {
			t.Fatalf("status = %q, %v", status, err)
		}
		wantCancel(t, run, "")
		fx.endSession(t, session, "completed")
		wantCancel(t, run, "")
		if got := fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStatus, run, step), taskAdmissionAccepted); got.State != "completed" {
			t.Fatalf("state = %q", got.State)
		}
	})
	each("A cell is lost and no resume is possible", func(t *testing.T, run taskTestRun, _ string, _ uuid.UUID) {
		fx.markEnd(t, run, ReasonCellLost)
		wantCancel(t, run, "build_ended")
	})
	each("Jenkins kills the build before the recorder answers", func(t *testing.T, run taskTestRun, _ string, _ uuid.UUID) {
		// No task_cancel arrived. The end of the run is then enough.
		fx.completeWith(t, run, "ABORTED")
		wantCancel(t, run, "build_ended")
	})
	each("The request of a step keeps its time and its reason", func(t *testing.T, run taskTestRun, step string, _ uuid.UUID) {
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), taskAdmissionAccepted)
		fx.completeWith(t, run, "ABORTED")
		before := fx.wantRows(t, run, 1)
		wantCancel(t, run, "step_stopped")
		fx.wantSameRows(t, run, before)
	})
	each("An ended task run gets no request", func(t *testing.T, run taskTestRun, _ string, session uuid.UUID) {
		fx.endSession(t, session, "completed")
		fx.completeWith(t, run, "FAILURE")
		wantCancel(t, run, "")
	})
	t.Run("A failed admission gets no request", func(t *testing.T) {
		run := fx.newRun(t)
		fx.reserve(t, run)
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET admission = 'refused' WHERE run_id = $1`, run.id)
		fx.completeWith(t, run, "FAILURE")
		wantCancel(t, run, "")
	})
	t.Run("A pending start gets the request before its session", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		fx.completeWith(t, run, "FAILURE")
		wantCancel(t, run, "build_ended")
		fx.linkSession(t, run, step, fx.buildSession(t, run, step, "running", nil))
		if row := fx.oneRow(t, run); row.Admission != "accepted" || row.CancelReason != "build_ended" {
			t.Fatalf("row = %+v", row)
		}
	})
}

// TestRoundLeavesAMovedBuild moves a waiting build to another cell.
func TestRoundLeavesAMovedBuild(t *testing.T) {
	t.Parallel()

	t.Run("A build moves to another cell", func(t *testing.T) {
		fx := newUnplacedTaskFixture(t)
		seedMeshPlacement(t, fx.db, meshResumeTarget, meshResumeTarget)
		fx.exec(t, `UPDATE varroa.tenant_placements SET cell = $2 WHERE tenant = $1`, testTenant, taskTestCell)
		claim := newTestClaimRequest("manual:"+newTestUUIDv7String(), cellRunGeneration)
		claim.CellInstance = meshDeadInstance
		run := taskTestRun{seedRaceRun(t, fx, claim), claim.IntentKey}
		step := uuid.NewString()
		start := taskRequestOf(CrossTenantKindTaskStart, run, step)
		start.CallerInstance = meshDeadInstance
		fx.wantAdmission(t, start, taskAdmissionPending)
		session := fx.buildSession(t, run, step, "running", nil)
		fx.linkSession(t, run, step, session)

		conn := newTestActionConn(t)
		moved, err := TakeOverLostRuns(context.Background(), fx.pool, conn, nil, nil, nil, testCluster, testTenant, testGrace, time.Now(), nil)
		if err != nil || moved != 1 {
			t.Fatalf("moved = %d, %v", moved, err)
		}
		fx.round(t, nil)
		if row := fx.oneRow(t, run); row.CancelRequestedAt != nil || row.State != "running" {
			t.Fatalf("row = %+v", row)
		}
		fx.endSession(t, session, "completed")
		status := taskRequestOf(CrossTenantKindTaskStatus, run, step)
		status.CallerInstance = meshResumeTarget
		if got := fx.wantAdmission(t, status, taskAdmissionAccepted); got.State != "completed" || got.TaskRun != session.String() {
			t.Fatalf("answer = %+v", got)
		}
	})
}

// waitForLock waits until a backend of this database waits for a lock in a
// statement that holds fragment.
func (fx *taskFixture) waitForLock(t *testing.T, fragment string) {
	t.Helper()
	bustest.Eventually(t, "no statement waits for the lock", func() bool {
		var waits bool
		return fx.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%' || $1 || '%')`, fragment).Scan(&waits) == nil && waits
	})
}

func TestRoundCancelRace(t *testing.T) {
	t.Parallel()

	// hold runs a round while a transaction holds the change of query, and it commits
	// that transaction only when the cancel statement waits for it.
	hold := func(t *testing.T, fx *taskFixture, query string, args ...any) {
		t.Helper()
		tx, err := fx.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- RunTaskLinkRound(context.Background(), fx.pool, TaskLinkConfig{Runs: fx.deps.Runs})
		}()
		fx.waitForLock(t, "WITH ended AS MATERIALIZED")
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("round: %v", err)
		}
	}

	t.Run("The owner completes during the statement", func(t *testing.T) {
		fx := newTaskFixture(t)
		// The statement waits on the first run, and the owner of the second one
		// completes in that time.
		blocked, _, _ := fx.linked(t)
		run, _, _ := fx.linked(t)
		fx.completeWith(t, blocked, "FAILURE")
		tx, err := fx.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.Exec(`UPDATE varroa.runs SET status = status WHERE run_id = $1`, blocked.id); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- RunTaskLinkRound(context.Background(), fx.pool, TaskLinkConfig{Runs: fx.deps.Runs})
		}()
		fx.waitForLock(t, "WITH ended AS MATERIALIZED")
		fx.completeWith(t, run, "FAILURE")
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if row := fx.oneRow(t, blocked); row.CancelReason != "build_ended" {
			t.Fatalf("the ended run: %+v", row)
		}
		fx.round(t, nil)
		if row := fx.oneRow(t, run); row.CancelReason != "build_ended" {
			t.Fatalf("the run that ended during the statement: %+v", row)
		}
	})
	t.Run("The owner speaks during the statement", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, _, _ := fx.linked(t)
		fx.setEnd(t, run, StatusCompleted, "INTERRUPTED", ReasonStartLost)
		fx.ownerGone(t, ago(time.Minute))
		hold(t, fx, `UPDATE varroa.runs SET status = 'RUNNING', result = NULL, payload = payload - 'interrupted_reason' WHERE run_id = $1`, run.id)
		if row := fx.oneRow(t, run); row.CancelRequestedAt != nil {
			t.Fatalf("a build that lives again got a cancel: %+v", row)
		}
	})
	t.Run("A step cancels beside the statement", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, step, _ := fx.linked(t)
		fx.completeWith(t, run, "FAILURE")
		hold(t, fx, `UPDATE varroa.run_agent_tasks SET cancel_requested_at = '2020-01-01', cancel_reason = 'step_stopped' WHERE step_id = $1`, step)
		row := fx.oneRow(t, run)
		if row.CancelReason != "step_stopped" || row.CancelRequestedAt.Year() != 2020 {
			t.Fatalf("row = %+v, want the request of the step", row)
		}
	})
	t.Run("A step cancels after the statement", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, step, _ := fx.linked(t)
		fx.markEnd(t, run, ReasonHeartbeatLost)
		fx.ownerGone(t, ago(time.Minute))
		fx.round(t, nil)
		before := fx.wantRows(t, run, 1)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), taskAdmissionAccepted)
		fx.wantSameRows(t, run, before)
	})
}
