package starts

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
)

// dbNow reads the clock of the database.
func (f *fixture) dbNow(t *testing.T) time.Time {
	t.Helper()
	var now time.Time
	if err := f.pool.QueryRow(context.Background(), "SELECT clock_timestamp()").Scan(&now); err != nil {
		t.Fatal(err)
	}
	return now
}

func TestPipelineKeyForEver(t *testing.T) {
	t.Run("a repeat after 24 hours starts nothing", func(t *testing.T) {
		f := newPipeFixture(t)
		first := f.want(t, pipeAsk("r1"), Created, "")
		f.end(t, first)
		f.now = f.now.Add(90 * 24 * time.Hour)
		if got := f.want(t, pipeAsk("r1"), Existing, ""); got.ID != first.ID || got.State != agent.StateCompleted {
			t.Errorf("session = %s %s, want the first one", got.ID, got.State)
		}
		next := pipeAsk("r1")
		next.Caller.Attempt = 2
		f.want(t, next, Created, "")
	})
	t.Run("two asks at one time", func(t *testing.T) {
		f := newPipeFixture(t)
		release := f.hold(t, "ns-a")
		done := make(chan pipeResult, 2)
		for range 2 {
			go func() {
				got, err := f.StartPipeline(context.Background(), pipeAsk("r1"), f.pulls())
				done <- pipeResult{got, err}
			}()
		}
		f.waiters(t, 2)
		release()
		a, b := <-done, <-done
		if a.err != nil || b.err != nil || a.got.Session.ID != b.got.Session.ID {
			t.Fatalf("starts = %+v and %+v", a, b)
		}
		if out := map[Outcome]bool{a.got.Outcome: true, b.got.Outcome: true}; !out[Created] || !out[Existing] {
			t.Errorf("outcomes = %v, want created and existing", out)
		}
		if rows, _ := f.counts(t); rows != 1 {
			t.Errorf("%d rows, want 1", rows)
		}
	})
}

func TestSecondAttempt(t *testing.T) {
	attempt := func(n int) pipeapi.StartAsk {
		ask := pipeAsk("r1")
		ask.Caller.Attempt = n
		return ask
	}
	t.Run("a second attempt after a busy task", func(t *testing.T) {
		f := newPipeFixture(t)
		busy := f.want(t, pipeAsk("r0"), Created, "")
		first := f.want(t, attempt(1), Skipped, string(agent.SkipConcurrency))
		f.end(t, busy)
		second := f.want(t, attempt(2), Created, "")
		snap, err := snapshot.Read(second)
		if err != nil || !strings.HasSuffix(snap.Trigger.Key, ":s1:a2") || snap.Caller == nil || snap.Caller.Attempt != 2 {
			t.Fatalf("snapshot = %+v, %v; want the key and the caller of the attempt 2", snap, err)
		}
		// Each attempt keeps its one row.
		for n, want := range map[int]agent.Session{1: first, 2: second} {
			if got := f.want(t, attempt(n), Existing, ""); got.ID != want.ID || got.State != want.State {
				t.Errorf("a repeat of the attempt %d = %s %s, want %s %s", n, got.ID, got.State, want.ID, want.State)
			}
		}
	})
	t.Run("a new attempt after the task was disabled", func(t *testing.T) {
		f := newPipeFixture(t)
		f.ready = false
		first := f.want(t, attempt(1), Skipped, string(agent.SkipSandboxUnavailable))
		f.ready = true
		f.task(func(t *v1alpha1.AgentTask) { t.Spec.Enabled = new(bool) })
		f.want(t, attempt(2), Refused, pipeapi.ReasonTaskNotAvailable)
		if got := f.want(t, attempt(1), Existing, ""); got.ID != first.ID || got.State != agent.StateSkipped {
			t.Errorf("the attempt 1 = %s %s, want its skipped row", got.ID, got.State)
		}
	})
	t.Run("the skipped attempts do not count for the runs per day", func(t *testing.T) {
		f := newPipeFixture(t)
		f.task(func(t *v1alpha1.AgentTask) { t.Spec.Limits = &v1alpha1.AgentTaskLimits{Concurrency: 1, RunsPerDay: 2} })
		busy := f.want(t, pipeAsk("r0"), Created, "")
		for n := 1; n < 10; n++ {
			f.want(t, attempt(n), Skipped, string(agent.SkipConcurrency))
		}
		f.end(t, busy)
		f.end(t, f.want(t, attempt(10), Created, ""))
		f.want(t, pipeAsk("r2"), Skipped, string(agent.SkipRunsDay))
	})
}

func TestAskDeadline(t *testing.T) {
	const expired = pipeapi.ReasonExpired
	t.Run("an ask waits for the lock past its deadline", func(t *testing.T) {
		f := newPipeFixture(t)
		ask := pipeAsk("r1")
		ask.Deadline = f.dbNow(t).Add(300 * time.Millisecond)
		got := f.during(t, ask, func() {
			// The margin is larger than a step of the clock of the host.
			for !f.dbNow(t).After(ask.Deadline.Add(3 * time.Second)) {
				time.Sleep(20 * time.Millisecond)
			}
		})
		wantRefused(t, got, expired)
		if rows, events := f.counts(t); rows != 0 || events != 0 {
			t.Errorf("%d rows and %d events after an expired ask", rows, events)
		}
	})
	t.Run("an expired ask at a limit writes no skipped row", func(t *testing.T) {
		f := newPipeFixture(t)
		f.want(t, pipeAsk("r1"), Created, "")
		ask := pipeAsk("r2")
		ask.Deadline = f.dbNow(t).Add(-time.Hour)
		f.want(t, ask, Refused, expired)
	})
	t.Run("an expired ask on a task branch writes no skipped row", func(t *testing.T) {
		f, ask := roundFixture(t)
		f.forge.pull.State = "closed"
		ask.Deadline = f.dbNow(t).Add(-time.Hour)
		f.want(t, ask, Refused, expired)
	})
	t.Run("the deadline ends the new tries of old facts", func(t *testing.T) {
		f, ask := roundFixture(t)
		ask.Deadline = f.dbNow(t).Add(-time.Hour)
		forge := &movingForge{fakeForge: f.forge}
		forge.after = func(int) { f.addRow(t, agent.StateCompleted) }
		pulls := f.pulls()
		pulls.Forge = forge
		got, err := f.StartPipeline(context.Background(), ask, pulls)
		if err != nil {
			t.Fatal(err)
		}
		wantRefused(t, got, expired)
	})
	t.Run("an expired ask still gets its first session", func(t *testing.T) {
		f := newPipeFixture(t)
		f.want(t, pipeAsk("r1"), Created, "")
		ask := pipeAsk("r1")
		ask.Deadline = f.dbNow(t).Add(-time.Hour)
		f.want(t, ask, Existing, "")
	})
	t.Run("a clock of a replica that is wrong has no effect", func(t *testing.T) {
		f := newPipeFixture(t)
		f.now = f.dbNow(t).Add(10 * 365 * 24 * time.Hour)
		f.want(t, pipeAsk("r1"), Created, "")
		f.now = f.dbNow(t).Add(-10 * 365 * 24 * time.Hour)
		ask := pipeAsk("r2")
		ask.Deadline = f.dbNow(t).Add(-time.Hour)
		f.want(t, ask, Refused, expired)
	})
}

func TestPipelinePolicy(t *testing.T) {
	replace := func(t *testing.T) *pipeFixture {
		f := newPipeFixture(t)
		f.task(func(t *v1alpha1.AgentTask) {
			t.Spec.Limits = &v1alpha1.AgentTaskLimits{Concurrency: 1, ConcurrencyPolicy: v1alpha1.AgentTaskConcurrencyReplace}
		})
		return f
	}
	t.Run("a build does not replace a run", func(t *testing.T) {
		f := replace(t)
		old := f.start(t, "cron:1", Facts{}, Created)
		f.want(t, pipeAsk("r1"), Skipped, string(agent.SkipConcurrency))
		if state := f.state(t, old); state != agent.StateRunning {
			t.Errorf("the first run is %s, want running", state)
		}
	})
	t.Run("a cron start replaces a run of a build", func(t *testing.T) {
		f := replace(t)
		old := f.want(t, pipeAsk("r1"), Created, "")
		f.start(t, "cron:1", Facts{}, Created)
		row, err := f.PG.GetSession(context.Background(), old.ID)
		if err != nil || row.State != agent.StateCancelled || row.TaskReport().CancelledBy != "" {
			t.Errorf("the run of the build = %s, cancelled by %q, %v; want cancelled by nobody", row.State, row.TaskReport().CancelledBy, err)
		}
	})
}

// TestForkCommentStillStarts checks that the pipeline trigger changes no rule of a comment.
func TestForkCommentStillStarts(t *testing.T) {
	f := newPipeFixture(t)
	f.task(func(t *v1alpha1.AgentTask) { t.Spec.Workspace = &v1alpha1.AgentTaskWorkspace{Repository: forgeRepo} })
	f.cache.in = f.objects.Snapshot()
	s, msg := f.deliver(t, f.forge, forgeRequest(t, startreq.ForgeInputs{Event: startreq.EventIssueCommentCreated, Number: 7, Sender: "ada", Prompt: "review it"}))
	snap, err := snapshot.Read(s)
	if err != nil || msg != (fakeMsg{acks: 1}) || s.State != agent.StateRunning || !snap.Fork || snap.Trigger.Type != "forge" {
		t.Errorf("run = %s, fork %t, %+v, %v; want a running run for the fork", s.State, snap.Fork, msg, err)
	}
}
