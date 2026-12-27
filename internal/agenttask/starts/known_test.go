package starts

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
)

// TestKnownAcceptsEveryState reads a row of the creator after each store write of its
// life. Each read passes the rule of snapshot.Known, and a skipped row passes it too.
func TestKnownAcceptsEveryState(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	known := func(step string, id uuid.UUID) {
		t.Helper()
		sess, err := f.PG.GetSession(ctx, id)
		if err != nil {
			t.Fatalf("%s: GetSession: %v", step, err)
		}
		if err := snapshot.Known(sess); err != nil {
			t.Fatalf("%s: a row of this version is not known: %v", step, err)
		}
	}
	must := func(step string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
	}

	// A run that a conflict of an update turns into a sandbox run also passes the rule.
	conflict, _, err := f.Create(ctx, request("cron:0"), Facts{})
	must("conflict create", err)
	ok, err := f.PG.TakeExpiredLease(ctx, conflict.ID, "pod-a", f.now, f.now.Add(time.Hour))
	must("conflict lease", err)
	if !ok {
		t.Fatal("conflict lease: the lease was refused")
	}
	pushing, err := f.PG.BeginPush(ctx, conflict.ID)
	must("conflict push mark", err)
	if !pushing {
		t.Fatal("conflict push mark: the push was not marked")
	}
	conflictOutcome, err := f.PG.UpdateConflict(ctx, conflict.ID, f.now)
	must("update conflict", err)
	if conflictOutcome != store.TaskConflict {
		t.Fatalf("update conflict outcome = %s, want %s", conflictOutcome, store.TaskConflict)
	}
	known("update conflict", conflict.ID)
	stopOutcome, err := f.PG.CancelTaskRun(ctx, conflict.ID, "ann", f.now)
	must("conflict cancel", err)
	if stopOutcome != store.TaskCancelled {
		t.Fatalf("conflict cancel outcome = %s, want %s", stopOutcome, store.TaskCancelled)
	}
	known("conflict cancel", conflict.ID)

	sess, outcome, err := f.Create(ctx, request("cron:1"), Facts{})
	must("create", err)
	if outcome != Created {
		t.Fatalf("create outcome = %s, want %s", outcome, Created)
	}
	run := sess.ID
	known("create", run)

	ok, err = f.PG.TakeExpiredLease(ctx, run, "pod-a", f.now, f.now.Add(time.Hour))
	must("take the lease", err)
	if !ok {
		t.Fatal("take the lease: the lease was refused")
	}
	marked, _, err := f.PG.MarkTaskStarted(ctx, run, "pod-a", "abc123")
	must("start", err)
	if !marked {
		t.Fatal("start: the start was not marked")
	}
	known("start", run)

	_, _, err = f.PG.AppendOutput(ctx, run, 1, "stdout", "hello", store.OutputLimit{Bytes: 1 << 20, Chunks: 100})
	must("output", err)
	known("output", run)

	taken, err := f.PG.TakeOutputSlot(ctx, run, "report", 10)
	must("output slot", err)
	if !taken {
		t.Fatal("output slot: the slot was refused")
	}
	known("output slot", run)

	_, err = f.PG.RecordStep(ctx, run, "pod-a", 10, 5)
	must("usage", err)
	known("usage", run)

	_, err = f.PG.SetExitCode(ctx, run, 0, f.now)
	must("exit code", err)
	known("exit code", run)

	must("result", f.PG.SetTaskContext(ctx, run, []string{agent.CtxReport, agent.ReportResultSet}, true))
	known("result", run)

	must("review", f.PG.SetTaskContext(ctx, run, []string{agent.CtxReport, agent.ReportReviewed}, true))
	known("review", run)

	must("bundle", f.PG.SetTaskContext(ctx, run, []string{agent.CtxReport, agent.ReportBundleStored}, true))
	known("bundle", run)

	first, err := f.PG.BeginPush(ctx, run)
	must("push mark", err)
	if !first {
		t.Fatal("push mark: the push was not marked")
	}
	known("push mark", run)

	outcome2, err := f.PG.CancelTaskRun(ctx, run, "ann", f.now)
	must("cancel mark", err)
	if outcome2 != store.TaskCancelDeferred {
		t.Fatalf("cancel mark outcome = %s, want %s", outcome2, store.TaskCancelDeferred)
	}
	known("cancel mark", run)

	rec := agent.PullRequest{Repository: "ns/repo", Number: 58, URL: "https://forge.example/ns/repo/pulls/58",
		Branch: "varroa/review", Base: "main", OpenedBy: run.String(), Head: "abc123"}
	must("pull request", f.PG.SetPullRequest(ctx, run, rec))
	known("pull request", run)

	// The concurrency limit of the task is one. The first run ends before a second one starts.
	end, err := agent.NewEvent(agent.EventDone, agent.DonePayload{State: agent.StateCancelled})
	must("end event", err)
	_, err = f.PG.EndSession(ctx, run, store.EndInput{
		From: []agent.SessionState{agent.StateRunning}, State: agent.StateCancelled, Events: []agent.EventInput{end},
	})
	must("end of the first run", err)
	known("end of the first run", run)

	// A second run waits for an approval and then ends with the stop.
	second, _, err := f.Create(ctx, request("cron:2"), Facts{})
	must("second create", err)
	ok, err = f.PG.TakeExpiredLease(ctx, second.ID, "pod-a", f.now, f.now.Add(time.Hour))
	must("second lease", err)
	if !ok {
		t.Fatal("second lease: the lease was refused")
	}
	_, _, err = f.PG.MarkTaskStarted(ctx, second.ID, "pod-a", "")
	must("second start", err)
	requested, err := agent.NewEvent(agent.EventApprovalRequested, map[string]any{"tool": "open_pull_request"})
	must("approval event", err)
	args, err := json.Marshal(map[string]any{"title": "review"})
	must("approval arguments", err)
	approval := agent.Approval{
		ID: uuid.New(), SessionID: second.ID, CallID: "call-1", Tool: "open_pull_request", Arguments: args,
		TargetKind: agent.TargetNone, State: agent.ApprovalPending, RequestedAt: f.now, ExpiresAt: f.now.Add(time.Hour),
	}
	approvalOutcome, err := f.PG.CreateTaskApproval(ctx, second.ID, approval, requested)
	must("approval", err)
	if approvalOutcome != store.TaskApprovalCreated {
		t.Fatalf("approval outcome = %s, want %s", approvalOutcome, store.TaskApprovalCreated)
	}
	known("approval", second.ID)

	stop, err := agent.NewEvent(agent.EventDone, agent.DonePayload{State: agent.StateCancelled})
	must("stop event", err)
	_, err = f.PG.EndSession(ctx, second.ID, store.EndInput{
		From: []agent.SessionState{agent.StateWaitingApproval}, State: agent.StateCancelled, Events: []agent.EventInput{stop},
	})
	must("stop", err)
	known("stop", second.ID)

	// A skipped row has no sandbox, and it passes the rule too.
	skipped, outcome, err := f.Create(ctx, request("cron:3"), Facts{Skip: agent.SkipConcurrency})
	must("skipped create", err)
	if outcome != Skipped {
		t.Fatalf("skipped outcome = %s, want %s", outcome, Skipped)
	}
	known("skipped", skipped.ID)
}
