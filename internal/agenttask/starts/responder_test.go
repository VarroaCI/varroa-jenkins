package starts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/approval"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

func (f *pipeFixture) responder(logs *bytes.Buffer) *PipelineResponder {
	return &PipelineResponder{Creator: f.Creator, FollowUps: f.pulls(), Runs: f.PG, Now: f.Now, Logger: slog.New(slog.NewTextHandler(logs, nil))}
}

func rawJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestPipelineStartResponder(t *testing.T) {
	const secret = "value-of-the-input"
	t.Run("an ask gives the session in its reply", func(t *testing.T) {
		f := newPipeFixture(t)
		var logs bytes.Buffer
		conn := newStreamConn(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := f.responder(&logs).Subscribe(ctx, conn); err != nil {
			t.Fatal(err)
		}
		ask := pipeAsk("r1")
		ask.Inputs["ticket"] = secret
		msg, err := conn.Request(bus.AgentTasksPipelineStartSubject, rawJSON(t, ask), 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		raw := msg.Data
		var reply pipeapi.StartReply
		if err := json.Unmarshal(raw, &reply); err != nil {
			t.Fatal(err)
		}
		row, err := f.PG.GetSession(ctx, uuid.MustParse(reply.SessionID))
		if err != nil {
			t.Fatal(err)
		}
		if reply.Outcome != pipeapi.OutcomeCreated || reply.Namespace != "ns-a" || reply.TaskUID != "uid-1" ||
			!reply.StartedAt.Equal(row.StartedAt) || reply.Reason != "" || reply.SkipReason != "" {
			t.Errorf("reply = %+v", reply)
		}
		if strings.Contains(string(raw), secret) {
			t.Error("the reply holds an input")
		}
		if text := logs.String(); strings.Contains(text, secret) || !strings.Contains(text, bus.AgentTasksPipelineStartSubject) || !strings.Contains(text, bus.AgentTasksPipelineCancelSubject) {
			t.Errorf("log = %q; want the two subjects and no input", text)
		}
	})
	t.Run("skipped, existing, and refused", func(t *testing.T) {
		f := newPipeFixture(t)
		var logs bytes.Buffer
		r := f.responder(&logs)
		first, _ := r.Start(context.Background(), pipeAsk("r1"))
		again, _ := r.Start(context.Background(), pipeAsk("r1"))
		if again.Outcome != pipeapi.OutcomeExisting || again.SessionID != first.SessionID || !again.StartedAt.Equal(first.StartedAt) {
			t.Errorf("a repeat = %+v, want existing with %s", again, first.SessionID)
		}
		if got, ok := r.Start(context.Background(), pipeAsk("r2")); !ok || got.Outcome != pipeapi.OutcomeSkipped || got.SkipReason != string(agent.SkipConcurrency) || got.SessionID == "" {
			t.Errorf("a start at the limit = %+v, %t", got, ok)
		}
		other := pipeAsk("r3")
		other.Task = "other"
		if got, ok := r.Start(context.Background(), other); !ok || got != (pipeapi.StartReply{Outcome: pipeapi.OutcomeRefused, Reason: pipeapi.ReasonTaskNotAvailable}) {
			t.Errorf("a start of another task = %+v, %t", got, ok)
		}
	})
	t.Run("an older replica gets an ask with an unknown part", func(t *testing.T) {
		f := newPipeFixture(t)
		for part, edit := range map[string]func(m map[string]any){
			"priority": func(m map[string]any) { m["priority"] = secret },
			"trigger":  func(m map[string]any) { m["trigger"] = secret },
			"cause":    func(m map[string]any) { m["cause"] = secret },
		} {
			var m map[string]any
			if err := json.Unmarshal(rawJSON(t, pipeAsk("r-"+part)), &m); err != nil {
				t.Fatal(err)
			}
			edit(m)
			var logs bytes.Buffer
			before, _ := f.counts(t)
			reply := f.responder(&logs).handleStart(context.Background(), rawJSON(t, m))
			after, _ := f.counts(t)
			text := logs.String()
			if reply != nil || after != before || strings.Count(text, "level=WARN") != 1 || !strings.Contains(text, "part="+part) ||
				!strings.Contains(text, "task=review") || strings.Contains(text, secret) {
				t.Errorf("%s: reply %q, %d new rows, log %q", part, reply, after-before, text)
			}
		}
		// A newer replica gets the same reservation.
		f.want(t, pipeAsk("r-priority"), Created, "")
	})
	t.Run("a cache that has not synced gives no reply", func(t *testing.T) {
		f := newPipeFixture(t)
		f.Cache = &fakeCache{in: f.cache.in, unsynced: true}
		if reply := f.responder(&bytes.Buffer{}).handleStart(context.Background(), rawJSON(t, pipeAsk("r1"))); reply != nil {
			t.Errorf("reply = %s, want none", reply)
		}
	})
}

// changingRuns runs before one time, between the read of the run and its write.
type changingRuns struct {
	Runs
	reads  int
	before func(n int)
}

func (r *changingRuns) GetSession(ctx context.Context, id uuid.UUID) (agent.Session, error) {
	s, err := r.Runs.GetSession(ctx, id)
	r.reads++
	if r.before != nil {
		r.before(r.reads)
	}
	return s, err
}

func TestPipelineCancelResponder(t *testing.T) {
	const build = "run:tenant-a/r1"
	ctx := context.Background()
	type cancelFixture struct {
		*pipeFixture
		run  agent.Session
		runs *changingRuns
		r    *PipelineResponder
	}
	setup := func(t *testing.T) *cancelFixture {
		t.Helper()
		f := &cancelFixture{pipeFixture: newPipeFixture(t)}
		f.run = f.want(t, pipeAsk("r1"), Created, "")
		f.runs = &changingRuns{Runs: f.PG}
		f.r = f.responder(&bytes.Buffer{})
		f.r.Runs = f.runs
		return f
	}
	park := func(t *testing.T, f *cancelFixture) uuid.UUID {
		t.Helper()
		id := uuid.New()
		ev, err := agent.NewEvent(agent.EventApprovalRequested, agent.ApprovalRequestedPayload{ApprovalID: id.String()})
		if err != nil {
			t.Fatal(err)
		}
		if out, err := f.PG.CreateTaskApproval(ctx, f.run.ID, agent.Approval{
			ID: id, CallID: "c", Tool: approval.Tool, TargetKind: agent.TargetNone, Arguments: json.RawMessage(`{}`), ExpiresAt: f.now.Add(time.Hour),
		}, ev); err != nil || out != store.TaskApprovalCreated {
			t.Fatalf("approval = %s, %v", out, err)
		}
		return id
	}
	cancel := func(t *testing.T, f *cancelFixture, want pipeapi.CancelReply) {
		t.Helper()
		if got := f.r.Cancel(ctx, pipeapi.CancelAsk{SessionID: f.run.ID.String(), Reason: "the step ended", Canceller: build}); got != want {
			t.Errorf("cancel = %+v, want %+v", got, want)
		}
	}
	wantRun := func(t *testing.T, f *cancelFixture, state agent.SessionState, by string) {
		t.Helper()
		row, err := f.PG.GetSession(ctx, f.run.ID)
		if err != nil || row.State != state || row.TaskReport().CancelledBy != by {
			t.Errorf("run = %s, cancelled by %q, %v; want %s, %q", row.State, row.TaskReport().CancelledBy, err, state, by)
		}
	}
	wantApproval := func(t *testing.T, f *cancelFixture, id uuid.UUID, state agent.ApprovalState, by string) {
		t.Helper()
		if a, err := f.PG.GetApproval(ctx, id); err != nil || a.State != state || a.ResolvedBy != by {
			t.Errorf("approval = %s by %q, %v; want %s by %q", a.State, a.ResolvedBy, err, state, by)
		}
	}
	cancelled := pipeapi.CancelReply{Answer: pipeapi.AnswerCancelled}

	t.Run("a running run ends, and a repeated cancel changes nothing", func(t *testing.T) {
		f := setup(t)
		cancel(t, f, cancelled)
		wantRun(t, f, agent.StateCancelled, build)
		f.wantDone(t, f.run, agent.StateCancelled)
		cancel(t, f, pipeapi.CancelReply{Answer: pipeapi.AnswerEnded, State: "cancelled"})
		f.wantDone(t, f.run, agent.StateCancelled)
		wantRun(t, f, agent.StateCancelled, build)
	})
	t.Run("a build denies the approval of a waiting run", func(t *testing.T) {
		f := setup(t)
		id := park(t, f)
		cancel(t, f, cancelled)
		wantRun(t, f, agent.StateCancelled, "")
		wantApproval(t, f, id, agent.ApprovalDenied, build)
	})
	t.Run("a person holds the approval", func(t *testing.T) {
		f := setup(t)
		id := park(t, f)
		if ok, err := f.PG.ClaimApproval(ctx, id, f.now); !ok || err != nil {
			t.Fatalf("claim = %t, %v", ok, err)
		}
		cancel(t, f, pipeapi.CancelReply{Answer: pipeapi.AnswerClaimed})
		wantRun(t, f, agent.StateWaitingApproval, "")
		wantApproval(t, f, id, agent.ApprovalPending, "")
		// The claim is over.
		f.now = f.now.Add(store.ClaimFor + time.Second)
		cancel(t, f, cancelled)
	})
	// TestBuildCancelDuringThePush of the supervisor covers the end of the push.
	t.Run("a push in progress defers the cancel", func(t *testing.T) {
		f := setup(t)
		if ok, err := f.PG.BeginPush(ctx, f.run.ID); !ok || err != nil {
			t.Fatalf("push = %t, %v", ok, err)
		}
		cancel(t, f, pipeapi.CancelReply{Answer: pipeapi.AnswerDeferred})
		wantRun(t, f, agent.StateRunning, "")
		f.end(t, f.run)
		cancel(t, f, pipeapi.CancelReply{Answer: pipeapi.AnswerEnded, State: "completed"})
		wantRun(t, f, agent.StateCompleted, "")
	})
	t.Run("the state changes between the read and the write", func(t *testing.T) {
		f := setup(t)
		var id uuid.UUID
		f.runs.before = func(n int) {
			if n == 1 {
				id = park(t, f)
			}
		}
		cancel(t, f, cancelled)
		wantApproval(t, f, id, agent.ApprovalDenied, build)
		if f.runs.reads != 2 {
			t.Errorf("%d reads, want 2", f.runs.reads)
		}
	})
	t.Run("a state that changes at each try", func(t *testing.T) {
		f := setup(t)
		f.r.Runs = &neverRunning{Runs: f.runs}
		cancel(t, f, pipeapi.CancelReply{Answer: pipeapi.AnswerRetry})
		if f.runs.reads != cancelReads {
			t.Errorf("%d reads, want %d", f.runs.reads, cancelReads)
		}
	})
	t.Run("a store fault", func(t *testing.T) {
		f := setup(t)
		f.r.Runs = &neverRunning{Runs: f.runs, err: errors.New("down")}
		cancel(t, f, pipeapi.CancelReply{Answer: pipeapi.AnswerRetry})
	})
	t.Run("a run that the build did not start", func(t *testing.T) {
		const waiting = "waiting"
		for name, tc := range map[string]struct {
			canceller string
			change    func(m map[string]any)
		}{
			"a run of another build":        {"run:tenant-a/r2", nil},
			"a run of another tenant":       {"run:tenant-b/r1", nil},
			"a person":                      {"ann", nil},
			"a run that a person started":   {build, func(m map[string]any) { delete(m, "caller") }},
			"a run of a person, a build id": {"run:/", func(m map[string]any) { delete(m, "caller") }},
		} {
			for _, state := range []string{"running", waiting, "ended"} {
				t.Run(name+", "+state, func(t *testing.T) {
					f := setup(t)
					if tc.change != nil {
						tc.change(f.run.Context)
						if _, err := f.pool.Exec(ctx, `UPDATE varroa.agent_sessions SET context = $2 WHERE id = $1`, f.run.ID, f.run.Context); err != nil {
							t.Fatal(err)
						}
					}
					want := agent.StateRunning
					var id uuid.UUID
					switch state {
					case waiting:
						want, id = agent.StateWaitingApproval, park(t, f)
					case "ended":
						want = agent.StateCompleted
						f.end(t, f.run)
					}
					got := f.r.Cancel(ctx, pipeapi.CancelAsk{SessionID: f.run.ID.String(), Canceller: tc.canceller})
					if got != (pipeapi.CancelReply{Answer: pipeapi.AnswerEnded}) {
						t.Errorf("cancel = %+v, want the answer for no such run", got)
					}
					wantRun(t, f, want, "")
					if state == waiting {
						wantApproval(t, f, id, agent.ApprovalPending, "")
					}
				})
			}
		}
	})
	t.Run("no such run", func(t *testing.T) {
		f := setup(t)
		for _, id := range []string{uuid.NewString(), "bad"} {
			if got := f.r.Cancel(ctx, pipeapi.CancelAsk{SessionID: id, Canceller: build}); got != (pipeapi.CancelReply{Answer: pipeapi.AnswerEnded}) {
				t.Errorf("cancel of %s = %+v, want ended", id, got)
			}
		}
	})
	t.Run("a cancel with an unknown part gets no reply", func(t *testing.T) {
		f := setup(t)
		var logs bytes.Buffer
		if raw := f.responder(&logs).handleCancel(ctx, []byte(`{"sessionID":"`+f.run.ID.String()+`","canceller":"`+build+`","force":"x"}`)); raw != nil {
			t.Errorf("reply = %s, want none", raw)
		}
		if !strings.Contains(logs.String(), "part=force") {
			t.Errorf("log = %q", logs.String())
		}
		wantRun(t, f, agent.StateRunning, "")
	})
}

// neverRunning answers that the state changed, or a fault.
type neverRunning struct {
	Runs
	err error
}

func (r *neverRunning) CancelTaskRun(context.Context, uuid.UUID, string, time.Time) (store.TaskOutcome, error) {
	return store.TaskNotRunning, r.err
}
