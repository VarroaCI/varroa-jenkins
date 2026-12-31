package recordstore

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
)

func answer(answers ...string) func(pipeapi.CancelAsk) (pipeapi.CancelReply, error) {
	return func(pipeapi.CancelAsk) (pipeapi.CancelReply, error) {
		next := answers[0]
		if len(answers) > 1 {
			answers = answers[1:]
		}
		return pipeapi.CancelReply{Answer: next}, nil
	}
}

func TestCancelWorker(t *testing.T) {
	t.Parallel()

	// asked gives a live task run whose build asked for its cancel.
	asked := func(t *testing.T) (*taskFixture, taskTestRun, uuid.UUID, *taskRunner, *TaskCancelWorker) {
		fx := newTaskFixture(t)
		run, step, session := fx.linked(t)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), taskAdmissionAccepted)
		runner := &taskRunner{}
		return fx, run, session, runner, fx.cancelWorker(runner)
	}
	due := func(t *testing.T, fx *taskFixture) {
		t.Helper()
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET next_check_at = now() - interval '1 second'`)
	}

	t.Run("A cancel ends the task run", func(t *testing.T) {
		fx, run, session, runner, w := asked(t)
		by := "run:acme/" + run.id.String()
		runner.onCancel = func(ask pipeapi.CancelAsk) (pipeapi.CancelReply, error) {
			fx.cancelledBy(t, session, ask.Canceller)
			return pipeapi.CancelReply{Answer: pipeapi.AnswerCancelled}, nil
		}
		if n := doJobs(w.next); n != 1 {
			t.Fatalf("requests = %d", n)
		}
		want := pipeapi.CancelAsk{SessionID: session.String(), Reason: "step_stopped", Canceller: by}
		if runner.cancels[0] != want {
			t.Errorf("request = %+v, want %+v", runner.cancels[0], want)
		}
		if row := fx.oneRow(t, run); row.State != "cancelled" || row.CancelledBy != by {
			t.Fatalf("row = %+v", row)
		}
		due(t, fx)
		if n := doJobs(w.next); n != 0 {
			t.Fatalf("%d requests after the end", n)
		}
	})
	t.Run("A person holds the approval", func(t *testing.T) {
		fx, run, session, runner, w := asked(t)
		runner.onCancel = answer(pipeapi.AnswerClaimed)
		doJobs(w.next)
		if row := fx.oneRow(t, run); row.State != "running" || row.CancelledBy != "" {
			t.Fatalf("row = %+v", row)
		}
		if n := doJobs(w.next); n != 0 {
			t.Fatalf("%d requests before the next time", n)
		}
		runner.onCancel = func(ask pipeapi.CancelAsk) (pipeapi.CancelReply, error) {
			fx.exec(t, `INSERT INTO varroa.agent_approvals (id, session_id, call_id, tool, arguments, target_kind, state, requested_at, expires_at, resolved_by, resolved_at)
				VALUES (gen_random_uuid(), $1, 'c', 'open_pull_request', '{}', 'none', 'denied', now(), now(), $2, now())`, session, ask.Canceller)
			fx.endSession(t, session, "cancelled")
			return pipeapi.CancelReply{Answer: pipeapi.AnswerCancelled}, nil
		}
		due(t, fx)
		doJobs(w.next)
		if row := fx.oneRow(t, run); row.State != "cancelled" || row.CancelledBy != "run:acme/"+run.id.String() {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("Each other answer asks again", func(t *testing.T) {
		fx, run, _, runner, w := asked(t)
		runner.onCancel = answer(pipeapi.AnswerDeferred, pipeapi.AnswerRetry, "new", "", pipeapi.AnswerEnded)
		for n := 1; n <= 5; n++ {
			due(t, fx)
			doJobs(w.next)
			if len(runner.cancels) != n {
				t.Fatalf("requests = %d, want %d", len(runner.cancels), n)
			}
		}
		// The last answer names an end that the session does not hold.
		if row := fx.oneRow(t, run); row.State != "running" || row.CancelRequestedAt == nil {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("A worker stops after it set the next time", func(t *testing.T) {
		fx, _, session, _, w := asked(t)
		ctx := context.Background()
		if ask, err := w.takeDue(ctx); err != nil || ask == nil {
			t.Fatalf("take: %v, %v", ask, err)
		}
		if ask, err := w.takeDue(ctx); err != nil || ask != nil {
			t.Fatalf("the row is due again at once: %+v, %v", ask, err)
		}
		due(t, fx)
		runner := &taskRunner{}
		doJobs(fx.cancelWorker(runner).next)
		if len(runner.cancels) != 1 || runner.cancels[0].SessionID != session.String() {
			t.Fatalf("requests = %+v", runner.cancels)
		}
	})
	t.Run("A request that ends after its limit", func(t *testing.T) {
		fx, run, session, runner, w := asked(t)
		held, release := make(chan struct{}), make(chan struct{})
		runner.onCancel = func(pipeapi.CancelAsk) (pipeapi.CancelReply, error) {
			close(held)
			<-release
			return pipeapi.CancelReply{}, errNoTaskAnswer
		}
		done := make(chan int)
		go func() { done <- doJobs(w.next) }()
		<-held
		// The task run ends while the request waits, and the limit then ends the
		// request.
		fx.cancelledBy(t, session, "run:acme/"+run.id.String())
		close(release)
		if n := <-done; n != 1 {
			t.Fatalf("requests = %d", n)
		}
		if row := fx.oneRow(t, run); row.State != "running" {
			t.Fatalf("row = %+v", row)
		}
		runner.onCancel = answer(pipeapi.AnswerEnded)
		due(t, fx)
		doJobs(w.next)
		if want := []time.Duration{5 * time.Second, 5 * time.Second}; !slices.Equal(runner.limits, want) {
			t.Errorf("limits = %v, want %v", runner.limits, want)
		}
		if row := fx.oneRow(t, run); row.State != "cancelled" || row.CancelledBy != "run:acme/"+run.id.String() {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("A person cancelled first", func(t *testing.T) {
		fx, run, session, runner, w := asked(t)
		fx.cancelledBy(t, session, "alice")
		runner.onCancel = answer(pipeapi.AnswerEnded)
		doJobs(w.next)
		if row := fx.oneRow(t, run); row.State != "cancelled" || row.CancelledBy != "alice" {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("Two replicas take one row", func(t *testing.T) {
		fx, _, _, runner, first := asked(t)
		workers := []*TaskCancelWorker{first, fx.cancelWorker(runner)}
		for turn := 1; turn <= 5; turn++ {
			var wg sync.WaitGroup
			for _, w := range workers {
				wg.Go(func() { doJobs(w.next) })
			}
			wg.Wait()
			if len(runner.cancels) != turn {
				t.Fatalf("%d requests in %d turns", len(runner.cancels), turn)
			}
			due(t, fx)
		}
	})
	t.Run("The time between two requests grows after one minute", func(t *testing.T) {
		fx, _, _, _, w := asked(t)
		wait := func() (seconds float64) {
			due(t, fx)
			doJobs(w.next)
			if err := fx.db.QueryRow(`SELECT extract(epoch FROM next_check_at - now()) FROM varroa.run_agent_tasks`).Scan(&seconds); err != nil {
				t.Fatal(err)
			}
			return seconds
		}
		if got := wait(); got > 6 {
			t.Errorf("the first wait is %v s, want 5 s", got)
		}
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET cancel_requested_at = now() - interval '2 minutes'`)
		if got := wait(); got < 20 {
			t.Errorf("a later wait is %v s, want 30 s", got)
		}
	})
	t.Run("A row with no session gets no request", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), taskAdmissionPending)
		w := fx.cancelWorker(&taskRunner{})
		if n := doJobs(w.next); n != 0 {
			t.Fatalf("%d requests before the link", n)
		}
		fx.linkSession(t, run, step, fx.buildSession(t, run, step, "running", nil))
		if n := doJobs(w.next); n != 1 {
			t.Fatalf("%d requests after the link", n)
		}
	})
}
