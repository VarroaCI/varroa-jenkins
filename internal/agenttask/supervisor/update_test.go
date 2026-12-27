package supervisor

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/followup"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

// updateSnapshot is a run of an update of pull request 58 that has no sandbox yet.
func updateSnapshot() snapshot.Snapshot {
	snap := testSnapshot()
	snap.Outputs.PullRequest = &v1alpha1.AgentTaskPullRequest{}
	snap.Cause = agent.CauseUpdate
	snap.PullRequest = &agent.PullRequest{
		Repository: "https://git.example.com/a/b", Number: 58, URL: pullURL, Branch: "varroa/review-0000000000000000",
		Base: "main", OpenedBy: "run-1", Head: "head-1", StartHead: "head-1", TargetHead: "target-1",
	}
	return snap
}

// newUpdateFixture has one running update and no other run.
func newUpdateFixture(t *testing.T, answer func() (forgeapi.PullUpdateReply, error)) *finishFixture {
	t.Helper()
	f := &finishFixture{fixture: newFixture(t), forge: &fakeForge{onUpdate: answer}, snap: updateSnapshot()}
	f.cancel()
	f.tick()
	f.relay.stops = nil
	f.run = f.addRun(f.snap)
	f.Supervisor = f.finisher("pod-a")
	return f
}

// updateReply answers one call of the operator: a refusal when code is set, and
// a result with the head otherwise.
func updateReply(code, result, head string) func() (forgeapi.PullUpdateReply, error) {
	return func() (forgeapi.PullUpdateReply, error) {
		return forgeapi.PullUpdateReply{Status: forgeapi.Status{OK: code == "", Code: code}, Result: result, Head: head}, nil
	}
}

// TestUpdateEnds gives each answer of the operator one call and one end. No sandbox
// starts, and no approval, bundle, or exit code is needed.
func TestUpdateEnds(t *testing.T) {
	cases := []struct {
		name    string
		answer  func() (forgeapi.PullUpdateReply, error)
		state   agent.SessionState
		code    agent.ErrorCode
		message string
	}{
		{name: "updated", answer: updateReply("", forgeapi.MergePushed, "head-2"), state: agent.StateCompleted},
		{name: "up_to_date", answer: updateReply("", forgeapi.MergeUpToDate, ""), state: agent.StateCompleted},
		{name: "tenant_changed", answer: updateReply("tenant_changed", "", ""), state: agent.StateCancelled},
		{name: "no_matching_credential", answer: updateReply("no_matching_credential", "", ""), state: agent.StateFailed, code: agent.CodeForgeFailed, message: "no_matching_credential"},
		{name: "forge_write_denied", answer: updateReply("forge_write_denied", "", ""), state: agent.StateFailed, code: agent.CodeForgeFailed, message: "forge_write_denied"},
		{name: "forge_unsupported", answer: updateReply("forge_unsupported", "", ""), state: agent.StateFailed, code: agent.CodeForgeFailed, message: "forge_unsupported"},
		{name: "not_found", answer: updateReply("not_found", "", ""), state: agent.StateFailed, code: agent.CodeForgeFailed, message: "not_found"},
		{name: "repository_too_large", answer: updateReply("repository_too_large", "", ""), state: agent.StateFailed, code: agent.CodeForgeFailed, message: "repository_too_large"},
		{name: "bundle_gone", answer: updateReply("bundle_gone", "", ""), state: agent.StateFailed, code: agent.CodeFinishFailed, message: "bundle_gone"},
		{name: "fork_run", answer: updateReply("fork_run", "", ""), state: agent.StateFailed, code: agent.CodeFinishFailed, message: "fork_run"},
		{name: "invalid_request", answer: updateReply("invalid_request", "", ""), state: agent.StateFailed, code: agent.CodeFinishFailed, message: "invalid_request"},
		{name: "repo_url_invalid", answer: updateReply("repo_url_invalid", "", ""), state: agent.StateFailed, code: agent.CodeFinishFailed, message: "repo_url_invalid"},
		{name: "branch_moved", answer: updateReply("branch_moved", "", ""), state: agent.StateFailed, code: agent.CodeBranchMoved, message: "Another person pushed"},
		{name: "base_changed", answer: updateReply("base_changed", "", ""), state: agent.StateFailed, code: agent.CodeBaseChanged, message: "another target branch"},
		{name: "branch_gone", answer: updateReply("branch_gone", "", ""), state: agent.StateFailed, code: agent.CodeBranchGone, message: "is gone"},
		{name: "pull_request_closed", answer: updateReply("pull_request_closed", "", ""), state: agent.StateFailed, code: agent.CodePullRequestClosed, message: "closed or merged"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newUpdateFixture(t, c.answer)
			f.tick()
			f.wantEnd(c.state, c.code, c.message)
			if len(f.forge.updates) != 1 || len(f.relay.starts) != 0 || len(f.approvals()) != 0 {
				t.Fatalf("updates = %d, starts = %d, approvals = %d; want one call, no start, no approval",
					len(f.forge.updates), len(f.relay.starts), len(f.approvals()))
			}
			req := f.forge.updates[0]
			if req.Start != "head-1" || req.Target != "target-1" || req.Number != 58 || req.Task != "review" || req.RunID != f.run.String() ||
				!req.StartedAt.Equal(f.row().StartedAt) {
				t.Errorf("request = %+v; want the start head, the target head, and the start time of the row", req)
			}
			got := recordOf(t, f.row())
			switch c.name {
			case "updated":
				if got.Head != "head-2" || got.StartHead != "head-1" {
					t.Errorf("record = %+v; want the new head and the start head kept", got)
				}
			case "up_to_date":
				if got != *f.snap.PullRequest {
					t.Errorf("record = %+v, want unchanged", got)
				}
			}
		})
	}
}

// TestUpdatePushEndsKeepTheText checks that a refusal of the four push codes ends the run
// with the text of followup.PushEnd.
func TestUpdatePushEndsKeepTheText(t *testing.T) {
	for _, code := range []string{"branch_moved", "base_changed", "branch_gone", "pull_request_closed"} {
		end, text, ok := followup.PushEnd(code)
		if !ok {
			t.Fatalf("PushEnd(%s) is not final", code)
		}
		f := newUpdateFixture(t, updateReply(code, "", ""))
		f.tick()
		f.wantEnd(agent.StateFailed, end, text)
	}
}

// TestUpdateLastCall checks the call that ends an update that gets no answer. The calls repeat
// with the same start time, and the last call is the first one after the start window.
func TestUpdateLastCall(t *testing.T) {
	t.Run("no answer", func(t *testing.T) {
		f := newUpdateFixture(t, func() (forgeapi.PullUpdateReply, error) { return forgeapi.PullUpdateReply{}, errors.New("no answer") })
		f.tick()
		f.wantRunning()
		f.advance(9 * time.Minute)
		f.tick()
		f.wantRunning()
		if len(f.forge.updates) != 2 {
			t.Fatalf("calls = %d, want two before the last call", len(f.forge.updates))
		}
		f.advance(2 * time.Minute)
		f.tick()
		f.wantEnd(agent.StateFailed, agent.CodeForgeFailed, updateUnknownText)
		if len(f.forge.updates) != 3 {
			t.Fatalf("calls = %d, want the last call", len(f.forge.updates))
		}
		for _, req := range f.forge.updates {
			if !req.StartedAt.Equal(f.forge.updates[0].StartedAt) {
				t.Errorf("start time = %v, want the same for every call", req.StartedAt)
			}
		}
	})
	t.Run("answer at the last call", func(t *testing.T) {
		calls := 0
		f := newUpdateFixture(t, func() (forgeapi.PullUpdateReply, error) {
			calls++
			if calls < 3 {
				return forgeapi.PullUpdateReply{}, errors.New("no answer")
			}
			return forgeapi.PullUpdateReply{Status: forgeapi.Status{OK: true}, Result: forgeapi.MergePushed, Head: "merge-1"}, nil
		})
		f.tick()
		f.advance(9 * time.Minute)
		f.tick()
		f.advance(2 * time.Minute)
		f.tick()
		f.wantEnd(agent.StateCompleted, "", "")
		if got := recordOf(t, f.row()); got.Head != "merge-1" {
			t.Errorf("record head = %s, want the merge commit", got.Head)
		}
	})
}

// TestUpdateRetries checks that a refusal that a repeat can change leaves the run running.
// The next tick ends it with the next answer.
func TestUpdateRetries(t *testing.T) {
	for _, code := range []string{"pull_request_busy", "forge_unreachable", "future_code"} {
		t.Run(code, func(t *testing.T) {
			calls := 0
			f := newUpdateFixture(t, func() (forgeapi.PullUpdateReply, error) {
				calls++
				if calls == 1 {
					return forgeapi.PullUpdateReply{Status: forgeapi.Status{Code: code, Error: "try later"}}, nil
				}
				return forgeapi.PullUpdateReply{Status: forgeapi.Status{OK: true}, Result: forgeapi.MergeUpToDate}, nil
			})
			f.tick()
			f.wantRunning()
			f.tick()
			f.wantEnd(agent.StateCompleted, "", "")
		})
	}
}

// TestUpdateConflictStartsTheSandbox checks that a conflict starts one sandbox in the same run,
// with no second call. The commits of that run then wait for an approval.
func TestUpdateConflictStartsTheSandbox(t *testing.T) {
	f := newUpdateFixture(t, updateReply("", forgeapi.MergeConflict, ""))
	f.tick()
	row := f.row()
	if row.State != agent.StateRunning || row.TaskReport().Pushing || len(f.relay.starts) != 0 {
		t.Fatalf("state = %s, pushing = %t, starts = %d; want running, not pushing, no start yet", row.State, row.TaskReport().Pushing, len(f.relay.starts))
	}
	if got, _ := snapshot.Read(row); got.Cause != agent.CauseConflict {
		t.Fatalf("cause = %q, want conflict", got.Cause)
	}
	f.tick()
	if len(f.relay.starts) != 1 || len(f.forge.updates) != 1 {
		t.Fatalf("starts = %d, updates = %d; want one start and one update call", len(f.relay.starts), len(f.forge.updates))
	}
	f.result(agent.BundlePayload{Size: 7, SHA256: "bundle-sha"})
	f.exit(0)
	f.tick()
	f.wantWaiting()
}

// TestUpdateConflictHonorsCancel checks that a cancel during the call ends a conflict as
// cancelled, with no sandbox. After a conflict, a cancel ends the run at once.
func TestUpdateConflictHonorsCancel(t *testing.T) {
	t.Run("cancel during the call", func(t *testing.T) {
		f := newUpdateFixture(t, nil)
		f.forge.onUpdate = func() (forgeapi.PullUpdateReply, error) {
			if out, err := f.st.CancelTaskRun(context.Background(), f.run, "ann", f.clock()); err != nil || out != store.TaskCancelDeferred {
				t.Errorf("cancel during the call = %s, %v; want deferred", out, err)
			}
			return updateReply("", forgeapi.MergeConflict, "")()
		}
		f.tick()
		if got := f.row(); got.State != agent.StateCancelled || len(f.relay.starts) != 0 {
			t.Errorf("state = %s, starts = %d; want cancelled and no start", got.State, len(f.relay.starts))
		}
	})
	t.Run("cancel after the conflict", func(t *testing.T) {
		f := newUpdateFixture(t, updateReply("", forgeapi.MergeConflict, ""))
		f.tick()
		if out, err := f.st.CancelTaskRun(context.Background(), f.run, "ann", f.clock()); err != nil || out != store.TaskCancelled {
			t.Fatalf("cancel = %s, %v; want cancelled at once", out, err)
		}
		if got := f.row(); got.State != agent.StateCancelled {
			t.Errorf("state = %s, want cancelled", got.State)
		}
		f.tick()
		if len(f.relay.starts) != 0 {
			t.Errorf("starts = %d, want none after the cancel", len(f.relay.starts))
		}
	})
}

// TestUpdateCancelDuringACleanMerge checks that a clean merge completes when a cancel
// arrives during the call. A cancel before the first tick makes no call.
func TestUpdateCancelDuringACleanMerge(t *testing.T) {
	t.Run("cancel during the call", func(t *testing.T) {
		f := newUpdateFixture(t, nil)
		f.forge.onUpdate = func() (forgeapi.PullUpdateReply, error) {
			if out, err := f.st.CancelTaskRun(context.Background(), f.run, "ann", f.clock()); err != nil || out != store.TaskCancelDeferred {
				t.Errorf("cancel during the call = %s, %v; want deferred", out, err)
			}
			return updateReply("", forgeapi.MergePushed, "head-2")()
		}
		f.tick()
		f.wantEnd(agent.StateCompleted, "", "")
		if got := recordOf(t, f.row()); got.Head != "head-2" {
			t.Errorf("record head = %s, want head-2", got.Head)
		}
	})
	t.Run("cancel before the first tick", func(t *testing.T) {
		f := newUpdateFixture(t, nil)
		if out, err := f.st.CancelTaskRun(context.Background(), f.run, "ann", f.clock()); err != nil || out != store.TaskCancelled {
			t.Fatalf("cancel = %s, %v", out, err)
		}
		f.tick()
		if len(f.forge.updates) != 0 {
			t.Errorf("calls = %d, want none", len(f.forge.updates))
		}
	})
}

// TestUpdateLosesItsLease checks that a replica that lost the lease during the call writes no
// end. The other replica repeats the call and ends the run one time.
func TestUpdateLosesItsLease(t *testing.T) {
	f := newUpdateFixture(t, nil)
	f.forge.onUpdate = func() (forgeapi.PullUpdateReply, error) {
		f.advance(leaseFor + time.Second)
		ok, err := f.st.TakeExpiredLease(context.Background(), f.run, "pod-b", f.clock(), f.clock().Add(leaseFor))
		if err != nil || !ok {
			t.Errorf("pod-b takes the lease = %t, %v", ok, err)
		}
		return updateReply("", forgeapi.MergePushed, "head-2")()
	}
	f.tick()
	if got := f.row(); got.State != agent.StateRunning || got.LeaseOwner != "pod-b" {
		t.Fatalf("state = %s, lease = %s; want running under pod-b", got.State, got.LeaseOwner)
	}
	f.forge.onUpdate = updateReply("", forgeapi.MergeUpToDate, "")
	f.Supervisor = f.finisher("pod-b")
	f.tick()
	f.wantEnd(agent.StateCompleted, "", "")
	if len(f.forge.updates) != 2 {
		t.Errorf("calls = %d, want one call by each replica", len(f.forge.updates))
	}
	if n := doneEvents(f); n != 1 {
		t.Errorf("done events = %d, want one", n)
	}
}

// doneEvents counts the done events of the run.
func doneEvents(f *finishFixture) int {
	n := 0
	for _, ev := range f.events() {
		if ev.Type == agent.EventDone {
			n++
		}
	}
	return n
}
