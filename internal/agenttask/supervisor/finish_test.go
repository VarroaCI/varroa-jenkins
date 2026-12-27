package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/approval"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/followup"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/starts"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskbundle"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

const pullURL = "https://git.example.com/a/b/pulls/1"

// fakeForge records the two requests of a bundle. Each hook runs inside its
// request, before the answer.
type fakeForge struct {
	checks   []forgeapi.BundleCheckRequest
	pulls    []forgeapi.PullRequestRequest
	updates  []forgeapi.PullUpdateRequest
	onCheck  func() (forgeapi.BundleCheckReply, error)
	onPull   func() (forgeapi.PullRequestReply, error)
	onUpdate func() (forgeapi.PullUpdateReply, error)
}

func (r *fakeForge) BundleCheck(_ context.Context, _ string, req forgeapi.BundleCheckRequest) (forgeapi.BundleCheckReply, error) {
	r.checks = append(r.checks, req)
	if r.onCheck != nil {
		return r.onCheck()
	}
	return goodCheck(), nil
}

func (r *fakeForge) PullRequest(_ context.Context, _ string, req forgeapi.PullRequestRequest) (forgeapi.PullRequestReply, error) {
	r.pulls = append(r.pulls, req)
	if r.onPull != nil {
		return r.onPull()
	}
	return forgeapi.PullRequestReply{Status: forgeapi.Status{OK: true}, URL: pullURL, Number: 1}, nil
}

// PullUpdate records the request. Without a hook, the target branch is up to date.
func (r *fakeForge) PullUpdate(_ context.Context, _ string, req forgeapi.PullUpdateRequest) (forgeapi.PullUpdateReply, error) {
	r.updates = append(r.updates, req)
	if r.onUpdate != nil {
		return r.onUpdate()
	}
	return forgeapi.PullUpdateReply{Status: forgeapi.Status{OK: true}, Result: forgeapi.MergeUpToDate}, nil
}

func goodCheck() forgeapi.BundleCheckReply {
	return forgeapi.BundleCheckReply{
		Status: forgeapi.Status{OK: true}, Head: "head-sha", Commits: []forgeapi.BundleCommit{{SHA: "head-sha", Subject: "fix"}},
		Files: []string{"a.go", "b.go"}, Insertions: 3, Deletions: 1,
	}
}

func failedPull() (forgeapi.PullRequestReply, error) {
	return forgeapi.PullRequestReply{Status: forgeapi.Status{Code: forgeapi.CodeForgeUnreachable, Error: "no"}}, nil
}

type finishFixture struct {
	*fixture
	forge *fakeForge
	snap  snapshot.Snapshot
}

// newFinishFixture has a started run with a stored bundle and the exit code 0.
func newFinishFixture(t *testing.T, change func(*snapshot.Snapshot)) *finishFixture {
	t.Helper()
	f := &finishFixture{fixture: newFixture(t), forge: &fakeForge{}, snap: testSnapshot()}
	f.cancel()
	f.tick()
	f.relay.stops = nil
	f.snap.Outputs.PullRequest = &v1alpha1.AgentTaskPullRequest{Base: "release"}
	if change != nil {
		change(&f.snap)
	}
	f.run = f.addRun(f.snap)
	f.Supervisor = f.finisher("pod-a")
	f.tick()
	f.result(agent.BundlePayload{Size: 7, SHA256: "bundle-sha"})
	f.exit(0)
	return f
}

func (f *finishFixture) finisher(owner string) *Supervisor {
	s := f.replica(owner)
	s.Forge, s.ApprovalExpiry = f.forge, func() time.Duration { return time.Hour }
	s.Finish = s.FinishPullRequest
	return s
}

func (f *finishFixture) result(payload any) {
	f.t.Helper()
	ev, err := agent.NewEvent(agent.EventResult, payload)
	f.must(err)
	if _, err := f.st.MarkOnce(context.Background(), f.run, uuid.NewString(), ev); err != nil {
		f.t.Fatal(err)
	}
}

func (f *finishFixture) approvals() []agent.Approval {
	f.t.Helper()
	page, err := f.st.ListApprovals(context.Background(), store.ApprovalQuery{SessionID: f.run})
	f.must(err)
	return page.Items
}

// wantWaiting checks that the run waits for one person with a stopped sandbox.
func (f *finishFixture) wantWaiting() approval.Arguments {
	f.t.Helper()
	row, all := f.row(), f.approvals()
	if row.State != agent.StateWaitingApproval || row.LeaseOwner != "" || !row.TaskReport().Stopped || f.relay.stopCount() != 1 {
		f.t.Fatalf("state = %s, lease %q, stopped %t, stops %d", row.State, row.LeaseOwner, row.TaskReport().Stopped, f.relay.stopCount())
	}
	if len(all) != 1 || all[0].State != agent.ApprovalPending || all[0].Tool != approval.ToolOf(f.snap) || all[0].TargetKind != agent.TargetNone ||
		!all[0].ExpiresAt.Equal(f.clock().Add(time.Hour)) {
		f.t.Fatalf("approvals = %+v, want one pending", all)
	}
	evs := f.events()
	if last := evs[len(evs)-1]; last.Type != agent.EventApprovalRequested || !strings.Contains(string(last.Payload), all[0].ID.String()) {
		f.t.Errorf("last event = %+v, want approval_requested", last)
	}
	snap, err := snapshot.Read(row)
	f.must(err)
	args, err := approval.Read(all[0], snap)
	f.must(err)
	return args
}

// deleteTask removes the task object, and replaceTenant puts another Tenant
// object under the name.
func (f *finishFixture) deleteTask()    { f.cache.in.Tasks = nil }
func (f *finishFixture) replaceTenant() { f.cache.in.Tenants[0].UID = "other-uid" }

func granted(s *snapshot.Snapshot) { s.Grants = []string{"pull_request"} }

func TestFinishAsksAPerson(t *testing.T) {
	f := newFinishFixture(t, nil)
	f.result(agent.ResultPayload{Result: map[string]any{"title": " Fix\nthe test ", "body": "why"}})
	f.tick()
	args := f.wantWaiting()
	short := taskbundle.ShortID(f.run.String())
	want := approval.Arguments{
		Repo: "https://git.example.com/a/b", Base: "release", Branch: "varroa/review/" + short, Title: "Fix the test", Body: "why",
		SHA256: "bundle-sha", Head: "head-sha", Commits: goodCheck().Commits, Files: goodCheck().Files, Insertions: 3, Deletions: 1,
	}
	if fmt.Sprint(args) != fmt.Sprint(want) {
		t.Errorf("arguments = %+v, want %+v", args, want)
	}
	wantCheck := forgeapi.BundleCheckRequest{
		Tenant: "tenant-a", TenantUID: "tenant-uid", Repo: want.Repo, RunID: f.run.String(), SHA256: "bundle-sha", BaseCommit: "abc",
	}
	if len(f.forge.checks) != 1 || f.forge.checks[0] != wantCheck || len(f.forge.pulls) != 0 {
		t.Errorf("checks = %+v, pulls = %d", f.forge.checks, len(f.forge.pulls))
	}
	f.advance(tickEvery)
	f.tick()
	if len(f.approvals()) != 1 || len(f.forge.checks) != 1 {
		t.Error("a later tick visited a waiting run")
	}
}

func TestFinishDefaultText(t *testing.T) {
	run := "0193e7c4-5a10-7c3e-9b1f-4d2a6c8e0f17"
	for name, result := range map[string]any{
		"none": nil, "a list": []any{"x"}, "no text": map[string]any{"title": 7}, "a blank title": map[string]any{"title": " \n"},
	} {
		if title, body := pullText(result, "review", run); title != "review: changes of run 4d2a6c8e0f17" || body != "" {
			t.Errorf("%s: %q, %q", name, title, body)
		}
	}
	title, body := pullText(map[string]any{"title": strings.Repeat("é", 300), "body": strings.Repeat("é", 8<<10)}, "review", run)
	if len([]rune(title)) != 200 || len(body) != 8<<10 {
		t.Errorf("title of %d runes, body of %d bytes", len([]rune(title)), len(body))
	}
}

func TestFinishWithNoBundle(t *testing.T) {
	f := newFixture(t)
	forge := &fakeForge{}
	f.Forge, f.Finish = forge, f.FinishPullRequest
	f.tick()
	f.exit(0)
	f.tick()
	f.wantEnd(agent.StateCompleted, "", "")
	if len(forge.checks) != 0 {
		t.Error("a run with no bundle sent a check")
	}
}

func TestFinishRefusedAndFailedCheck(t *testing.T) {
	f := newFinishFixture(t, nil)
	f.forge.onCheck = func() (forgeapi.BundleCheckReply, error) { return forgeapi.BundleCheckReply{}, errFault }
	f.tick()
	f.wantRunning()
	f.advance(finishWindow + tickEvery)
	f.tick()
	f.wantEnd(agent.StateFailed, agent.CodeFinishFailed, "check the bundle")

	f = newFinishFixture(t, nil)
	f.forge.onCheck = func() (forgeapi.BundleCheckReply, error) {
		return forgeapi.BundleCheckReply{Status: forgeapi.Status{Code: forgeapi.CodeBundleHistory, Error: "x"}}, nil
	}
	f.advance(tickEvery)
	f.tick()
	f.wantEnd(agent.StateFailed, agent.CodeBundleRefused, "bundle_history")
	if len(f.approvals()) != 0 {
		t.Error("a refused bundle has an approval")
	}
}

func TestGrantOpensThePullRequest(t *testing.T) {
	f := newFinishFixture(t, granted)
	f.tick()
	f.wantEnd(agent.StateCompleted, "", "")
	if len(f.approvals()) != 0 || f.row().TaskReport().PullRequestURL != pullURL {
		t.Errorf("approvals = %d, address = %q", len(f.approvals()), f.row().TaskReport().PullRequestURL)
	}
	if len(f.forge.pulls) != 1 {
		t.Fatalf("%d pull requests, want 1", len(f.forge.pulls))
	}
	req := f.forge.pulls[0]
	want := forgeapi.BundleRef{RunID: f.run.String(), SHA256: "bundle-sha", Head: "head-sha", BaseCommit: "abc", TenantUID: "tenant-uid"}
	if req.Bundle == nil || *req.Bundle != want || req.Task != "review" || req.Base != "release" || req.Tenant != "tenant-a" {
		t.Errorf("request = %+v, bundle %+v", req, req.Bundle)
	}

	// The reply holds no base, so the record takes the base of the task.
	row := f.row()
	if row.PullRequest == nil || *row.PullRequest != 1 {
		t.Fatalf("pull request column = %v, want 1", row.PullRequest)
	}
	raw, err := json.Marshal(row.Context[agent.CtxPullRequest])
	if err != nil {
		t.Fatal(err)
	}
	var rec agent.PullRequest
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Number != 1 || rec.URL != pullURL || rec.Base != "release" || rec.Head != "head-sha" ||
		rec.Repository != "https://git.example.com/a/b" || rec.OpenedBy != f.run.String() || rec.Branch == "" {
		t.Errorf("record = %+v", rec)
	}
}

// TestForkRunOpensNoPullRequest keeps the commits of a fork out of the branches of
// the repository, also with a grant and with a stored bundle.
func TestForkRunOpensNoPullRequest(t *testing.T) {
	for _, change := range []func(*snapshot.Snapshot){granted, func(*snapshot.Snapshot) {}} {
		f := newFinishFixture(t, func(s *snapshot.Snapshot) { change(s); s.Fork = true })
		f.tick()
		f.wantEnd(agent.StateCompleted, "", "")
		if len(f.forge.checks)+len(f.forge.pulls)+len(f.approvals()) != 0 || f.row().TaskReport().Pushing {
			t.Errorf("%d checks, %d pull requests, %d approvals; want none", len(f.forge.checks), len(f.forge.pulls), len(f.approvals()))
		}
		n := 0
		for _, ev := range f.events() {
			if strings.Contains(string(ev.Payload), agent.PhaseForkNoPullRequest) && strings.Contains(string(ev.Payload), "opens no pull request") {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%d events name the fork, want 1", n)
		}
	}
	f := newFinishFixture(t, func(s *snapshot.Snapshot) { s.Fork, s.Outputs.PullRequest = true, nil })
	f.tick()
	f.wantEnd(agent.StateCompleted, "", "")
	if evs := f.events(); strings.Contains(string(evs[len(evs)-2].Payload), agent.PhaseForkNoPullRequest) {
		t.Error("a task with no pull request output has the event")
	}
}

// TestCheckEndNamesTheCause covers each class of an answer: at once, and after the
// window of the repeats.
func TestCheckEndNamesTheCause(t *testing.T) {
	for code, want := range map[string]struct {
		state  agent.SessionState
		code   agent.ErrorCode
		repeat bool
	}{
		forgeapi.CodeBundleInvalid:        {agent.StateFailed, agent.CodeBundleRefused, false},
		forgeapi.CodeBundleFiles:          {agent.StateFailed, agent.CodeBundleRefused, false},
		forgeapi.CodeNoMatchingCredential: {agent.StateFailed, agent.CodeForgeFailed, false},
		forgeapi.CodeRepositoryTooLarge:   {agent.StateFailed, agent.CodeForgeFailed, false},
		forgeapi.CodeForgeAuthFailed:      {agent.StateFailed, agent.CodeForgeFailed, true},
		forgeapi.CodeForgeUnreachable:     {agent.StateFailed, agent.CodeForgeFailed, true},
		forgeapi.CodeInternal:             {agent.StateFailed, agent.CodeFinishFailed, true},
		forgeapi.CodeRequestExpired:       {agent.StateFailed, agent.CodeFinishFailed, true},
		"a code of a later version":       {agent.StateFailed, agent.CodeFinishFailed, true},
		forgeapi.CodeBundleGone:           {agent.StateFailed, agent.CodeFinishFailed, false},
		forgeapi.CodeTenantChanged:        {agent.StateCancelled, "", false},
	} {
		t.Run(code, func(t *testing.T) {
			f := newFinishFixture(t, nil)
			f.forge.onCheck = func() (forgeapi.BundleCheckReply, error) {
				return forgeapi.BundleCheckReply{Status: forgeapi.Status{Code: code, Error: "x"}}, nil
			}
			f.tick()
			if want.repeat {
				f.wantRunning()
				f.advance(finishWindow + tickEvery)
				f.tick()
			}
			message := code
			if want.code == "" {
				message = ""
			}
			f.wantEnd(want.state, want.code, message)
		})
	}
}

func TestFailedPushAsksAPerson(t *testing.T) {
	for name, pull := range map[string]func() (forgeapi.PullRequestReply, error){
		"a refusal": failedPull,
		"no answer": func() (forgeapi.PullRequestReply, error) { return forgeapi.PullRequestReply{}, errFault },
		"a conflict": func() (forgeapi.PullRequestReply, error) {
			return forgeapi.PullRequestReply{Status: forgeapi.Status{Code: forgeapi.CodeBranchExists}}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFinishFixture(t, granted)
			f.forge.onPull = pull
			f.tick()
			f.wantWaiting()
		})
	}
}

// TestBusyPushIsRepeated has another pull request of the Tenant in progress.
func TestBusyPushIsRepeated(t *testing.T) {
	f := newFinishFixture(t, granted)
	f.forge.onPull = func() (forgeapi.PullRequestReply, error) {
		return forgeapi.PullRequestReply{Status: forgeapi.Status{Code: forgeapi.CodePullRequestBusy}}, nil
	}
	f.tick()
	f.wantRunning()
	busy := f.forge.onPull
	f.forge.onPull = nil
	f.advance(tickEvery)
	f.tick()
	f.wantEnd(agent.StateCompleted, "", "")

	// A cancel ends the run, because this push did not start.
	f = newFinishFixture(t, granted)
	f.forge.onPull = func() (forgeapi.PullRequestReply, error) {
		if _, err := f.st.CancelTaskRun(context.Background(), f.run, "ann", f.clock()); err != nil {
			t.Error(err)
		}
		return busy()
	}
	f.tick()
	f.wantEnd(agent.StateCancelled, "", "")
}

// TestCancelDuringThePush checks that the answer of the push decides the end.
func TestCancelDuringThePush(t *testing.T) {
	f := newFinishFixture(t, granted)
	cancel := func() {
		if out, err := f.st.CancelTaskRun(context.Background(), f.run, "ann", f.clock()); err != nil || out != store.TaskCancelDeferred {
			t.Errorf("cancel = %s, %v", out, err)
		}
	}
	f.forge.onPull = func() (forgeapi.PullRequestReply, error) {
		cancel()
		return forgeapi.PullRequestReply{Status: forgeapi.Status{OK: true}, URL: pullURL}, nil
	}
	f.tick()
	f.wantEnd(agent.StateCompleted, "", "")
	if by := f.row().TaskReport().CancelledBy; by != "" {
		t.Errorf("a push that completed names the canceller %q", by)
	}

	f = newFinishFixture(t, granted)
	f.forge.onPull = func() (forgeapi.PullRequestReply, error) { cancel(); return failedPull() }
	f.tick()
	f.wantEnd(agent.StateCancelled, "", "")
	if len(f.approvals()) != 0 {
		t.Error("a cancelled run has an approval")
	}
}

// TestBuildCancelDuringThePush sends the cancel of the build while the forge works on the
// push. A push that completes wins, and the run keeps its pull request.
func TestBuildCancelDuringThePush(t *testing.T) {
	const build = "run:tenant-a/r1"
	for name, tc := range map[string]struct {
		reply func() (forgeapi.PullRequestReply, error)
		state agent.SessionState
		by    string
		url   string
	}{
		"the push completes": {func() (forgeapi.PullRequestReply, error) {
			return forgeapi.PullRequestReply{Status: forgeapi.Status{OK: true}, URL: pullURL, Number: 1}, nil
		}, agent.StateCompleted, "", pullURL},
		"the push fails": {failedPull, agent.StateCancelled, build, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFinishFixture(t, func(s *snapshot.Snapshot) {
				granted(s)
				s.Trigger.Type = v1alpha1.AgentTaskTriggerPipeline
				s.Caller = &snapshot.Caller{Cluster: "core", Tenant: "tenant-a", RunID: "r1", StepID: "s1", Attempt: 1, Wait: pipeapi.WaitWaited}
			})
			responder := &starts.PipelineResponder{Runs: f.st, Now: f.clock, Logger: slog.New(slog.DiscardHandler)}
			f.forge.onPull = func() (forgeapi.PullRequestReply, error) {
				got := responder.Cancel(context.Background(), pipeapi.CancelAsk{SessionID: f.run.String(), Canceller: build})
				if got != (pipeapi.CancelReply{Answer: pipeapi.AnswerDeferred}) {
					t.Errorf("cancel = %+v, want deferred", got)
				}
				return tc.reply()
			}
			f.tick()
			f.wantEnd(tc.state, "", "")
			if report := f.row().TaskReport(); report.CancelledBy != tc.by || report.PullRequestURL != tc.url {
				t.Errorf("report = %+v, want the canceller %q and the pull request %q", report, tc.by, tc.url)
			}
		})
	}
}

func TestTaskDeleteDuringThePush(t *testing.T) {
	f := newFinishFixture(t, granted)
	f.forge.onPull = func() (forgeapi.PullRequestReply, error) { f.deleteTask(); return failedPull() }
	f.tick()
	f.wantEnd(agent.StateCancelled, "", "")

	f = newFinishFixture(t, granted)
	f.forge.onPull = func() (forgeapi.PullRequestReply, error) {
		f.deleteTask()
		return forgeapi.PullRequestReply{Status: forgeapi.Status{OK: true}, URL: pullURL}, nil
	}
	f.tick()
	f.wantEnd(agent.StateCompleted, "", "")
}

// TestNoPushAfterAChange covers each change that arrives during the bundle check.
func TestNoPushAfterAChange(t *testing.T) {
	for name, change := range map[string]func(*finishFixture){
		"another Tenant object": (*finishFixture).replaceTenant,
		"a cancel":              func(f *finishFixture) { f.cancel() },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFinishFixture(t, granted)
			f.forge.onCheck = func() (forgeapi.BundleCheckReply, error) { change(f); return goodCheck(), nil }
			f.tick()
			if f.row().State != agent.StateCancelled || len(f.forge.pulls) != 0 {
				t.Errorf("state = %s, %d pull requests; want cancelled and none", f.row().State, len(f.forge.pulls))
			}
		})
	}
	f := newFinishFixture(t, granted)
	f.forge.onCheck = func() (forgeapi.BundleCheckReply, error) { f.pause = true; return goodCheck(), nil }
	f.tick()
	f.wantEnd(agent.StateCancelled, "", "")
	if len(f.forge.pulls) != 0 {
		t.Error("a paused platform pushed")
	}

	// The Tenant object changes before the finish starts.
	f = newFinishFixture(t, granted)
	f.replaceTenant()
	if handled, err := f.FinishPullRequest(context.Background(), f.row(), f.snap); !handled || err != nil || len(f.forge.checks) != 0 {
		t.Errorf("finish = %t, %v, %d checks; want handled with no forge request", handled, err, len(f.forge.checks))
	}
}

// TestPushRepeatsAfterACrash takes the run over from a replica that stopped
// during its push.
func TestPushRepeatsAfterACrash(t *testing.T) {
	f := newFinishFixture(t, granted)
	if ok, err := f.st.BeginPush(context.Background(), f.run); !ok || err != nil {
		t.Fatalf("push = %t, %v", ok, err)
	}
	f.advance(2 * leaseFor)
	f.Supervisor = f.finisher("pod-b")
	f.tick()
	f.wantEnd(agent.StateCompleted, "", "")

	// A cancel during the first push stops the second one, also when it arrives
	// during the check of the second one.
	for name, late := range map[string]bool{"before the check": false, "during the check": true} {
		f = newFinishFixture(t, granted)
		if ok, err := f.st.BeginPush(context.Background(), f.run); !ok || err != nil {
			t.Fatalf("push = %t, %v", ok, err)
		}
		cancel := func() {
			if out, err := f.st.CancelTaskRun(context.Background(), f.run, "ann", f.clock()); err != nil || out != store.TaskCancelDeferred {
				t.Errorf("%s: cancel = %s, %v", name, out, err)
			}
		}
		if late {
			f.forge.onCheck = func() (forgeapi.BundleCheckReply, error) { cancel(); return goodCheck(), nil }
		} else {
			cancel()
		}
		f.advance(2 * leaseFor)
		f.Supervisor = f.finisher("pod-b")
		f.tick()
		f.wantEnd(agent.StateCancelled, "", "")
		if by := f.row().TaskReport().CancelledBy; by != "ann" {
			t.Errorf("%s: cancelled by %q, want ann", name, by)
		}
		if len(f.forge.pulls) != 0 {
			t.Errorf("%s: a cancelled run pushed", name)
		}
		if !late && len(f.forge.checks) != 0 {
			t.Errorf("%s: a cancelled run sent a check", name)
		}
	}
}

func TestOrphansAreDenied(t *testing.T) {
	for name, change := range map[string]func(*finishFixture){
		"a deleted task": (*finishFixture).deleteTask, "a replaced Tenant": (*finishFixture).replaceTenant,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFinishFixture(t, nil)
			f.tick()
			f.wantWaiting()
			id := f.approvals()[0].ID
			change(f)

			// A live claim stays until its holder is done.
			if ok, err := f.st.ClaimApproval(context.Background(), id, f.clock()); !ok || err != nil {
				t.Fatalf("claim = %t, %v", ok, err)
			}
			f.advance(waitingEvery)
			f.tick()
			if got := f.row().State; got != agent.StateWaitingApproval {
				t.Fatalf("state during a claim = %s", got)
			}
			f.must(f.st.ClearClaim(context.Background(), id, f.clock().Add(-waitingEvery)))
			f.advance(waitingEvery)
			f.tick()
			f.wantEnd(agent.StateCancelled, "", "")
			if a := f.approvals()[0]; a.State != agent.ApprovalDenied || a.ResolvedBy != "system" {
				t.Errorf("approval = %+v", a)
			}
			evs := f.events()
			types := make([]agent.EventType, 0, len(evs))
			for _, ev := range evs {
				types = append(types, ev.Type)
			}
			if n := len(types); !slices.Equal(types[n-2:], []agent.EventType{agent.EventApprovalResolved, agent.EventDone}) {
				t.Errorf("events = %v", types)
			}
		})
	}
}

// TestResultsReadEachPage puts the record of the bundle behind a page of output,
// and a result file that imitates the record in front of it.
func TestResultsReadEachPage(t *testing.T) {
	f := newFixture(t)
	f.tick()
	ff := &finishFixture{fixture: f}
	ff.result(agent.ResultPayload{Result: json.RawMessage(`{"bundle_sha256":"fake","title":"T"}`)})
	for range eventPage {
		ff.result(map[string]any{"result": map[string]any{"bundle_sha256": "fake", "title": "T"}})
	}
	bundle, result, err := f.results(context.Background(), f.run)
	if err != nil || bundle.SHA256 != "" || result.(map[string]any)["title"] != "T" {
		t.Errorf("results = %+v, %v, %v; want no bundle", bundle, result, err)
	}
	ff.result(agent.BundlePayload{SHA256: "real"})
	if bundle, _, err := f.results(context.Background(), f.run); err != nil || bundle.SHA256 != "real" {
		t.Errorf("bundle = %+v, %v", bundle, err)
	}
}

// followUp makes the run a follow-up of pull request 58, which another run opened.
func followUp(s *snapshot.Snapshot) {
	s.Cause = agent.CauseRequest
	s.PullRequest = &agent.PullRequest{
		Repository: "https://git.example.com/a/b", Number: 58, URL: pullURL, Branch: "varroa/review/4d2a6c8e0f17", Base: "main",
		OpenedBy: "01980000-0000-7000-8000-4d2a6c8e0f17", Head: "head-1", StartHead: "head-1", TargetHead: "target-1",
	}
}

// recordOf reads the record of the pull request that the row holds.
func recordOf(t *testing.T, row agent.Session) agent.PullRequest {
	t.Helper()
	raw, err := json.Marshal(row.Context[agent.CtxPullRequest])
	if err != nil {
		t.Fatal(err)
	}
	var rec agent.PullRequest
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

// TestFinishFollowUpAsksAPerson checks the approval of a follow-up. The check gets the target
// head, and the approval names the pull request, its commits, and the files in conflict.
func TestFinishFollowUpAsksAPerson(t *testing.T) {
	f := newFinishFixture(t, followUp)
	f.forge.onCheck = func() (forgeapi.BundleCheckReply, error) {
		c := goodCheck()
		c.Commits = append(c.Commits, forgeapi.BundleCommit{SHA: "head-sha-2", Subject: "more"})
		c.Conflicts = []string{"c.go"}
		return c, nil
	}
	f.tick()
	args := f.wantWaiting()
	rec := *f.snap.PullRequest
	if len(f.forge.checks) != 1 || f.forge.checks[0].Target != "target-1" || len(f.forge.pulls) != 0 {
		t.Errorf("checks = %+v, pulls = %d; want one check with the target head and no push", f.forge.checks, len(f.forge.pulls))
	}
	if args.PullRequestNumber != 58 || args.PullRequestURL != rec.URL || args.Branch != rec.Branch || args.Title != "" || args.Body != "" ||
		len(args.Commits) != 2 || !slices.Equal(args.Conflicts, []string{"c.go"}) {
		t.Errorf("arguments = %+v", args)
	}
}

// TestFinishGrantedFollowUp checks the push of a granted follow-up. The request names the
// recorded branch by opened_by. The record keeps the start head.
func TestFinishGrantedFollowUp(t *testing.T) {
	f := newFinishFixture(t, func(s *snapshot.Snapshot) { followUp(s); granted(s) })
	rec := *f.snap.PullRequest
	f.tick()
	f.wantEnd(agent.StateCompleted, "", "")
	if len(f.approvals()) != 0 || len(f.forge.pulls) != 1 {
		t.Fatalf("approvals = %d, pushes = %d; want none and one push", len(f.approvals()), len(f.forge.pulls))
	}
	req := f.forge.pulls[0]
	if req.OpenedBy != rec.OpenedBy || req.Number != 58 || req.Title != "" || req.Body != "" {
		t.Errorf("request = %+v", req)
	}
	got := recordOf(t, f.row())
	if got.Head != "head-sha" || got.StartHead != "head-1" || got.OpenedBy != rec.OpenedBy || got.Round != rec.Round {
		t.Errorf("record = %+v, want the new head with the start head, opened_by, and round kept", got)
	}
}

// TestFinishFollowUpRefused checks that a refusal that a repeat cannot change ends the
// run with its code and text, and that no approval is asked.
func TestFinishFollowUpRefused(t *testing.T) {
	for _, code := range []string{forgeapi.CodeBranchMoved, forgeapi.CodeBaseChanged, forgeapi.CodeBranchGone, forgeapi.CodePullRequestClosed} {
		t.Run(code, func(t *testing.T) {
			end, text, ok := followup.PushEnd(code)
			if !ok {
				t.Fatalf("PushEnd(%s) is not final", code)
			}
			f := newFinishFixture(t, func(s *snapshot.Snapshot) { followUp(s); granted(s) })
			f.forge.onPull = func() (forgeapi.PullRequestReply, error) {
				return forgeapi.PullRequestReply{Status: forgeapi.Status{Code: code}}, nil
			}
			f.tick()
			f.wantEnd(agent.StateFailed, end, text)
			if len(f.approvals()) != 0 {
				t.Errorf("approvals = %d, want none", len(f.approvals()))
			}
		})
	}
	t.Run("another code asks a person", func(t *testing.T) {
		f := newFinishFixture(t, func(s *snapshot.Snapshot) { followUp(s); granted(s) })
		f.forge.onPull = func() (forgeapi.PullRequestReply, error) {
			return forgeapi.PullRequestReply{Status: forgeapi.Status{Code: forgeapi.CodeBranchExists}}, nil
		}
		f.tick()
		f.wantWaiting()
	})
}

// TestFinishFollowUpBundleRefused covers a merge of a target commit that is newer than the
// stored one. The operator refuses it as an invalid bundle.
func TestFinishFollowUpBundleRefused(t *testing.T) {
	f := newFinishFixture(t, followUp)
	f.forge.onCheck = func() (forgeapi.BundleCheckReply, error) {
		return forgeapi.BundleCheckReply{Status: forgeapi.Status{Code: forgeapi.CodeBundleInvalid, Error: "a parent is not known"}}, nil
	}
	f.tick()
	f.wantEnd(agent.StateFailed, agent.CodeBundleRefused, "bundle_invalid: a parent is not known")
	if len(f.approvals()) != 0 || len(f.forge.pulls) != 0 {
		t.Errorf("approvals = %d, pushes = %d; want none", len(f.approvals()), len(f.forge.pulls))
	}
}

// TestFinishFollowUpWithNoBundle checks that a follow-up with no bundle completes, sends no
// push, and keeps the record.
func TestFinishFollowUpWithNoBundle(t *testing.T) {
	f := &finishFixture{fixture: newFixture(t), forge: &fakeForge{}, snap: testSnapshot()}
	f.cancel()
	f.tick()
	f.relay.stops = nil
	followUp(&f.snap)
	f.run = f.addRun(f.snap)
	f.Supervisor = f.finisher("pod-a")
	f.tick()
	f.exit(0)
	f.tick()
	f.wantEnd(agent.StateCompleted, "", "")
	if len(f.forge.checks) != 0 || len(f.forge.pulls) != 0 {
		t.Errorf("checks = %d, pushes = %d; want none", len(f.forge.checks), len(f.forge.pulls))
	}
	if got := recordOf(t, f.row()); got != *f.snap.PullRequest {
		t.Errorf("record = %+v, want unchanged", got)
	}
}
