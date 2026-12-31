package recordstore

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

const (
	joinA = "018f2a00-0000-4000-8000-0000000000a1"
	joinB = "018f2a00-0000-4000-8000-0000000000b2"
)

// joinIDs gives n ids of join executions.
func joinIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = uuid.NewString()
	}
	return ids
}

// fullRow gives a started task run with 16 join entries. The first one is stopped,
// and each other one is effective.
func (fx *taskFixture) fullRow(t *testing.T) (taskTestRun, string, []string) {
	t.Helper()
	run, step, _ := fx.started(t)
	ids := joinIDs(taskJoinLimit)
	fx.wantRefusal(t, stopRequest(run, step, ids[0]), ReasonNotWaited)
	for _, id := range ids[1:] {
		fx.wantAdmission(t, joinRequest(run, step, id), taskAdmissionAccepted)
	}
	if n := len(fx.oneRow(t, run).Joins); n != taskJoinLimit {
		t.Fatalf("the row holds %d joins, want %d", n, taskJoinLimit)
	}
	return run, step, ids
}

func TestJoinRow(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)

	t.Run("A join makes the task run a waited one", func(t *testing.T) {
		run, step, session := fx.started(t)
		got := fx.wantAdmission(t, joinRequest(run, step, joinA), taskAdmissionAccepted)
		if got.State != "running" || got.TaskRun != session.String() {
			t.Fatalf("answer = %+v, want the running task run", got)
		}
		row := fx.oneRow(t, run)
		if !row.Waited || row.StartMode != taskStartModeStarted || len(row.Joins) != 1 ||
			row.Joins[0] != (taskJoin{joinA, taskJoinEffective}) {
			t.Fatalf("row = %+v, want one effective join", row)
		}
		// The end of the build now cancels the task run.
		fx.completeWith(t, run, "FAILURE")
		fx.round(t, nil)
		if row := fx.oneRow(t, run); row.CancelReason != taskCancelBuildEnded {
			t.Fatalf("row = %+v, want the cancel of an ended build", row)
		}
	})
	t.Run("A join of a pending start waits for its admission", func(t *testing.T) {
		run, step := fx.newRun(t), uuid.NewString()
		fx.wantAdmission(t, startRequest(run, step), taskAdmissionPending)
		fx.wantAdmission(t, joinRequest(run, step, joinA), taskAdmissionPending)
		if !fx.oneRow(t, run).Waited {
			t.Fatal("the join did not take effect")
		}
	})
	t.Run("A join of an ended task run returns its result", func(t *testing.T) {
		run, step, session := fx.started(t)
		fx.event(t, session, "result", `{"result":{"ok":true}}`)
		fx.endSession(t, session, "completed")
		check := func(joinID string) {
			t.Helper()
			got := fx.wantAdmission(t, joinRequest(run, step, joinID), taskAdmissionAccepted)
			if got.State != "completed" || string(got.Result) != `{"ok":true}` {
				t.Fatalf("answer = %+v, want the end and the result", got)
			}
		}
		check(joinA)
		fx.wantDeleted(t, 1)
		check(joinB)
		if row := fx.oneRow(t, run); !row.Waited || len(row.Joins) != 2 {
			t.Fatalf("row = %+v, want two joins", row)
		}
	})
	t.Run("A locked call waits for the retention", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		calls := map[string]func(run taskTestRun, step string) CrossTenantRequest{
			"join":  func(run taskTestRun, step string) CrossTenantRequest { return joinRequest(run, step, joinA) },
			"start": func(run taskTestRun, step string) CrossTenantRequest { return startRequest(run, step) },
			"cancel": func(run taskTestRun, step string) CrossTenantRequest {
				return taskRequestOf(CrossTenantKindTaskCancel, run, step)
			},
		}
		for name, request := range calls {
			run, step, session := fx.started(t)
			fx.event(t, session, "result", `{"result":{"ok":true}}`)
			fx.endSession(t, session, "completed")
			// The delete waits on the event. It holds the lock of the link row, with the copy.
			tx, err := fx.pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, `SELECT 1 FROM varroa.agent_session_events WHERE session_id = $1 FOR UPDATE`, session); err != nil {
				t.Fatalf("lock the event: %v", err)
			}
			deleted := make(chan error, 1)
			go func() {
				_, err := fx.deleteSessions(nil)
				deleted <- err
			}()
			fx.waitForLock(t, "DELETE FROM varroa.agent_session_events")

			var resp CrossTenantResponse
			done := make(chan struct{})
			go func() {
				defer close(done)
				resp = dispatchCrossTenant(ctx, CrossTenantDeps{Pool: fx.pool, AgentTaskDeps: fx.deps}, request(run, step))
			}()
			waitForLockWaiters(ctx, t, fx.db, 2, done)
			select {
			case <-done:
				t.Fatalf("%s: the call did not wait for the retention: %+v", name, resp)
			default:
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatalf("commit: %v", err)
			}
			<-done
			if err := <-deleted; err != nil {
				t.Fatalf("delete: %v", err)
			}
			if resp.Task == nil || resp.Task.State != "completed" || string(resp.Task.Result) != `{"ok":true}` {
				t.Errorf("%s: answer = %+v, want the end and the result", name, resp.Task)
			}
		}
	})
	t.Run("A join of a failed task run fails after the retention", func(t *testing.T) {
		for _, state := range []string{"failed", "expired", "cancelled"} {
			run, step, session := fx.started(t)
			if state == "failed" {
				fx.exec(t, `UPDATE varroa.agent_sessions SET exit_code = 3 WHERE id = $1`, session)
				fx.event(t, session, "error", `{"code":"exit_nonzero","message":"text"}`)
			}
			fx.endSession(t, session, state)
			fx.wantDeleted(t, 1)
			got := fx.wantAdmission(t, joinRequest(run, step, joinA), taskAdmissionAccepted)
			if got.State != state || got.EndedAt == nil {
				t.Fatalf("answer = %+v, want the state %s", got, state)
			}
			if state == "failed" && (got.ExitCode == nil || *got.ExitCode != 3 || got.ErrorCode != "exit_nonzero") {
				t.Fatalf("answer = %+v, want the cause of the failure", got)
			}
		}
	})
	t.Run("A lost answer of a join is a repeat", func(t *testing.T) {
		run, step, _ := fx.started(t)
		req := joinRequest(run, step, joinA)
		fx.wantAdmission(t, req, taskAdmissionAccepted)
		before := fx.rows(t, run)
		if got := fx.wantAdmission(t, req, taskAdmissionAccepted); got.State != "running" {
			t.Fatalf("answer = %+v", got)
		}
		fx.wantSameRows(t, run, before)
	})
	for _, name := range []string{"The seventeenth join is refused", "The seventeenth join"} {
		t.Run(name, func(t *testing.T) {
			run, step, ids := fx.fullRow(t)
			before := fx.rows(t, run)
			fx.wantRefusal(t, joinRequest(run, step, uuid.NewString()), ReasonCapped)
			for _, id := range ids[1:] {
				fx.wantAdmission(t, joinRequest(run, step, id), taskAdmissionAccepted)
			}
			fx.wantAdmission(t, joinRequest(run, step, ids[0]), taskAdmissionCancelled)
			fx.wantSameRows(t, run, before)
		})
	}
	t.Run("A join from another build changes nothing", func(t *testing.T) {
		victim, step, _ := fx.started(t)
		run := fx.newRun(t)
		before := fx.rows(t, victim)
		fx.wantRefusal(t, joinRequest(run, step, joinA), ReasonNotFound)
		fx.wantSameRows(t, victim, before)
		fx.wantRows(t, run, 0)
	})
	for _, name := range []string{"A join of a failed admission writes nothing", "A join on a failed admission"} {
		t.Run(name, func(t *testing.T) {
			for _, admission := range []string{taskAdmissionRefused, taskAdmissionStartLost, taskAdmissionCancelled} {
				run, step := fx.newRun(t), uuid.NewString()
				if admission == taskAdmissionCancelled {
					fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), taskAdmissionCancelled)
				} else {
					fx.wantAdmission(t, startRequest(run, step), taskAdmissionPending)
					fx.exec(t, `UPDATE varroa.run_agent_tasks SET admission = $2, admission_reason = 'EXPIRED' WHERE run_id = $1`, run.id, admission)
				}
				before := fx.rows(t, run)
				fx.wantSent(t, run, 0, func() {
					got := fx.wantAdmission(t, joinRequest(run, step, joinA), admission)
					if admission != taskAdmissionCancelled && got.AdmissionReason != ReasonExpired {
						t.Fatalf("answer = %+v, want the reason of the admission", got)
					}
				})
				fx.wantSameRows(t, run, before)
				if row := fx.oneRow(t, run); row.Waited || len(row.Joins) != 0 {
					t.Fatalf("row = %+v, want no join", row)
				}
			}
		})
	}
	t.Run("A join needs its checkpoint", func(t *testing.T) {
		run, step, _ := fx.started(t)
		before := fx.rows(t, run)
		late := joinRequest(run, step, joinA)
		late.StateGeneration++
		none := joinRequest(run, step, joinA)
		none.StateEpoch, none.StateGeneration = 0, 0
		fx.wantRefusal(t, late, ReasonNotReady)
		fx.wantRefusal(t, none, ReasonNotReady)
		fx.wantSameRows(t, run, before)
		fx.push(t, run, runningOwnerInstance, late.StateEpoch, late.StateGeneration)
		fx.wantAdmission(t, late, taskAdmissionAccepted)
	})
	t.Run("The build ends before the join", func(t *testing.T) {
		run, step, _ := fx.started(t)
		before := fx.rows(t, run)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		tx, err := fx.pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `UPDATE varroa.runs SET status = 'COMPLETED', result = 'SUCCESS', ended_at = now() WHERE run_id = $1`, run.id); err != nil {
			t.Fatalf("end the run: %v", err)
		}
		var resp CrossTenantResponse
		done := make(chan struct{})
		go func() {
			defer close(done)
			resp = dispatchCrossTenant(ctx, CrossTenantDeps{Pool: fx.pool, AgentTaskDeps: fx.deps}, joinRequest(run, step, joinA))
		}()
		waitForLockWaiters(ctx, t, fx.db, 1, done)
		select {
		case <-done:
			t.Fatalf("the join did not wait for the end of the run: %+v", resp)
		default:
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit: %v", err)
		}
		<-done
		if resp.ReasonCode != ReasonRunEnded || resp.Task != nil {
			t.Fatalf("answer = %+v, want RUN_ENDED", resp)
		}
		fx.wantSameRows(t, run, before)
		fx.round(t, nil)
		if row := fx.oneRow(t, run); row.Waited || row.CancelRequestedAt != nil {
			t.Fatalf("row = %+v, want a free task run", row)
		}
	})
}

// TestFullRowWithNoCheckpoint proves that the entry and the limit come before the
// checkpoint. Only a join that writes needs one.
func TestFullRowWithNoCheckpoint(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	run, step, ids := fx.fullRow(t)
	before := fx.rows(t, run)
	bare := func(joinID string) CrossTenantRequest {
		req := joinRequest(run, step, joinID)
		req.StateEpoch, req.StateGeneration = 0, 0
		return req
	}
	fx.wantRefusal(t, bare(uuid.NewString()), ReasonCapped)
	if got := fx.wantAdmission(t, bare(ids[1]), taskAdmissionAccepted); got.State != "running" {
		t.Fatalf("answer = %+v, want the state", got)
	}
	fx.wantAdmission(t, bare(ids[0]), taskAdmissionCancelled)
	fx.wantSameRows(t, run, before)
}

func TestJoinNotification(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	t.Run("A join that changes no state still publishes", func(t *testing.T) {
		run, step, _ := fx.started(t)
		req := joinRequest(run, step, joinA)
		fx.wantSent(t, run, 1, func() { fx.wantAdmission(t, req, taskAdmissionAccepted) })
		fx.wantSent(t, run, 0, func() { fx.wantAdmission(t, req, taskAdmissionAccepted) })
		fx.wantSent(t, run, 1, func() { fx.wantAdmission(t, joinRequest(run, step, joinB), taskAdmissionAccepted) })
	})
	t.Run("A refused join publishes nothing", func(t *testing.T) {
		run, step, _ := fx.started(t)
		req := joinRequest(run, step, joinA)
		req.StateGeneration = 99
		fx.wantSent(t, run, 0, func() { fx.wantRefusal(t, req, ReasonNotReady) })
	})
}
