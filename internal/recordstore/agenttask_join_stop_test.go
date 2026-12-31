package recordstore

import (
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/google/uuid"
)

func TestStopOfAJoin(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	// free fails when the row holds a cancel request.
	free := func(t *testing.T, run taskTestRun, waited bool, joins ...taskJoin) {
		t.Helper()
		row := fx.oneRow(t, run)
		if row.CancelRequestedAt != nil || row.Waited != waited || !slices.Equal(row.Joins, joins) {
			t.Fatalf("row = %+v, want waited %v, the joins %v, and no cancel request", row, waited, joins)
		}
	}

	for _, name := range []string{"The stop of a join arrives before the join", "A stop that passes its join takes no effect"} {
		t.Run(name, func(t *testing.T) {
			run, step, _ := fx.started(t)
			fx.wantRefusal(t, stopRequest(run, step, joinA), ReasonNotWaited)
			fx.wantAdmission(t, joinRequest(run, step, joinA), taskAdmissionCancelled)
			free(t, run, false, taskJoin{joinA, taskJoinStopped})
		})
	}
	t.Run("A repeated stop does not touch a later join", func(t *testing.T) {
		run, step, _ := fx.started(t)
		stop := stopRequest(run, step, joinA)
		fx.wantRefusal(t, stop, ReasonNotWaited)
		fx.wantAdmission(t, joinRequest(run, step, joinB), taskAdmissionAccepted)
		before := fx.rows(t, run)
		fx.wantRefusal(t, stop, ReasonNotWaited)
		fx.wantSameRows(t, run, before)
		free(t, run, true, taskJoin{joinA, taskJoinStopped}, taskJoin{joinB, taskJoinEffective})
	})
	t.Run("Two joins of one handle in parallel branches", func(t *testing.T) {
		run, step, _ := fx.started(t)
		fx.wantAdmission(t, joinRequest(run, step, joinA), taskAdmissionAccepted)
		fx.wantRefusal(t, stopRequest(run, step, joinB), ReasonNotWaited)
		if got := fx.wantAdmission(t, joinRequest(run, step, joinA), taskAdmissionAccepted); got.State != "running" {
			t.Fatalf("answer = %+v, want the state", got)
		}
		free(t, run, true, taskJoin{joinA, taskJoinEffective}, taskJoin{joinB, taskJoinStopped})
	})
	for _, name := range []string{"The stop of an effective join", "A stop of an effective join cancels the task run"} {
		t.Run(name, func(t *testing.T) {
			run, step, session := fx.started(t)
			fx.wantAdmission(t, joinRequest(run, step, joinA), taskAdmissionAccepted)
			stop := stopRequest(run, step, joinA)
			fx.wantSent(t, run, 1, func() {
				if got := fx.wantAdmission(t, stop, taskAdmissionAccepted); got.State != "running" {
					t.Fatalf("answer = %+v", got)
				}
			})
			wantCancel(t, fx, run, step)
			before := fx.rows(t, run)
			fx.wantSent(t, run, 0, func() { fx.wantAdmission(t, stop, taskAdmissionAccepted) })
			fx.wantSameRows(t, run, before)
			runner := &taskRunner{}
			doJobs(fx.cancelWorker(runner).next)
			if len(runner.cancels) != 1 || runner.cancels[0].SessionID != session.String() {
				t.Fatalf("cancels = %+v, want one for %s", runner.cancels, session)
			}
			fx.endSession(t, session, "cancelled")
			fx.round(t, nil)
		})
	}
	for _, name := range []string{"The end state comes first", "The task run ended before the cancel of a join"} {
		t.Run(name, func(t *testing.T) {
			run, step, session := fx.started(t)
			fx.wantAdmission(t, joinRequest(run, step, joinA), taskAdmissionAccepted)
			fx.wantRefusal(t, stopRequest(run, step, joinB), ReasonNotWaited)
			fx.endSession(t, session, "completed")
			before := fx.rows(t, run)
			for _, id := range []string{joinA, joinB, uuid.NewString()} {
				if got := fx.wantAdmission(t, stopRequest(run, step, id), taskAdmissionAccepted); got.State != "completed" {
					t.Fatalf("answer = %+v, want the end state", got)
				}
			}
			fx.wantSameRows(t, run, before)
		})
	}
	for _, name := range []string{"A cancel of a failed admission with a `join_id` writes nothing", "A cancel of a join on a failed admission"} {
		t.Run(name, func(t *testing.T) {
			run, step := fx.newRun(t), uuid.NewString()
			fx.wantAdmission(t, startRequest(run, step), taskAdmissionPending)
			fx.exec(t, `UPDATE varroa.run_agent_tasks SET admission = 'refused', admission_reason = 'EXPIRED' WHERE run_id = $1`, run.id)
			before := fx.rows(t, run)
			if got := fx.wantAdmission(t, stopRequest(run, step, joinA), taskAdmissionRefused); got.AdmissionReason != ReasonExpired {
				t.Fatalf("answer = %+v", got)
			}
			fx.wantSameRows(t, run, before)
			free(t, run, false)
		})
	}
	t.Run("A stop at the limit writes nothing", func(t *testing.T) {
		run, step, _ := fx.fullRow(t)
		before, late := fx.rows(t, run), uuid.NewString()
		fx.wantRefusal(t, stopRequest(run, step, late), ReasonNotWaited)
		fx.wantRefusal(t, joinRequest(run, step, late), ReasonCapped)
		fx.wantSameRows(t, run, before)
	})
	t.Run("A stop for an unknown handle writes nothing", func(t *testing.T) {
		run := fx.newRun(t)
		fx.wantRefusal(t, stopRequest(run, uuid.NewString(), joinA), ReasonNotFound)
		fx.wantRows(t, run, 0)
	})
	t.Run("A stopped join publishes one time", func(t *testing.T) {
		run, step, _ := fx.started(t)
		stop := stopRequest(run, step, joinA)
		fx.wantSent(t, run, 1, func() {
			fx.wantRefusal(t, stop, ReasonNotWaited)
			fx.wantRefusal(t, stop, ReasonNotWaited)
		})
	})
}

// TestJoinEntriesNeverChange sends joins and stops of one task run in 200 random
// orders. Each entry keeps its place and its state, and waited never returns to
// false. One order of ten holds more joins than the row can hold.
func TestJoinEntriesNeverChange(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	for order := range uint64(200) {
		random := rand.New(rand.NewPCG(order, 1))
		run, step, _ := fx.started(t)
		n := 3
		if order%10 == 0 {
			n = taskJoinLimit + 2
		}
		calls := make([]CrossTenantRequest, 0, 4*n)
		for _, id := range joinIDs(n) {
			calls = append(calls, joinRequest(run, step, id), joinRequest(run, step, id), stopRequest(run, step, id), stopRequest(run, step, id))
		}
		random.Shuffle(len(calls), func(i, j int) { calls[i], calls[j] = calls[j], calls[i] })

		var want []taskJoin
		waited, cancelled := false, false
		for i, req := range calls {
			at := slices.IndexFunc(want, func(j taskJoin) bool { return j.ID == req.JoinID })
			state := ""
			if at >= 0 {
				state = want[at].State
			}
			resp := fx.call(t, req)
			answer := resp.ReasonCode
			if resp.Task != nil {
				answer = resp.Task.Admission
			}
			expect := taskAdmissionAccepted
			switch {
			case req.Join && state == taskJoinStopped:
				expect = taskAdmissionCancelled
			case req.Join && state == "" && len(want) == taskJoinLimit:
				expect = ReasonCapped
			case req.Join && state == "":
				want, waited = append(want, taskJoin{req.JoinID, taskJoinEffective}), true
			case !req.Join && state == taskJoinEffective:
				cancelled = true
			case !req.Join:
				expect = ReasonNotWaited
				if state == "" && len(want) < taskJoinLimit {
					want = append(want, taskJoin{req.JoinID, taskJoinStopped})
				}
			}
			row := fx.oneRow(t, run)
			if answer != expect || !slices.Equal(row.Joins, want) || row.Waited != waited || (row.CancelRequestedAt != nil) != cancelled {
				t.Fatalf("order %d, call %d (%s): answer %s, row %+v; want %s, the joins %v, waited %v, cancelled %v",
					order, i, req.Kind, answer, row, expect, want, waited, cancelled)
			}
		}
	}
}
