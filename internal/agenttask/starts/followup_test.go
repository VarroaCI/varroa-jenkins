package starts

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/followup"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskbundle"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

// followFixture has a completed first run that opened pull request 58.
func followFixture(t *testing.T) (*fixture, *fakeForge, agent.Session, agent.PullRequest) {
	t.Helper()
	f := newFixture(t)
	f.cache.in.Tasks[0].Spec.Workspace = &v1alpha1.AgentTaskWorkspace{Repository: forgeRepo}
	f.cache.in.Tasks[0].Spec.Outputs.PullRequest = &v1alpha1.AgentTaskPullRequest{}
	first := f.start(t, "first", Facts{}, Created)
	rec := agent.PullRequest{
		Repository: forgeRepo, Number: 58, URL: forgeRepo + "/pulls/58", Branch: taskbundle.Branch("review", first.ID.String()),
		Base: "main", OpenedBy: first.ID.String(), Head: "head-1", Round: 2,
	}
	if err := f.PG.SetPullRequest(context.Background(), first.ID, rec); err != nil {
		t.Fatal(err)
	}
	f.end(t, first)
	forge := maintainerForge()
	forge.pull.HeadSHA, forge.pull.HeadRef, forge.pull.BaseRef, forge.pull.TargetSHA, forge.pull.Fork = "head-2", rec.Branch, "main", "target-now", false
	f.now = f.now.Add(time.Minute)
	return f, forge, first, rec
}

// deliver handles one request through the consumer and returns the newest row.
func (f *fixture) deliver(t *testing.T, forge ForgeRelay, r startreq.StartRequest) (agent.Session, fakeMsg) {
	t.Helper()
	raw, err := startreq.Encode(r)
	if err != nil {
		t.Fatal(err)
	}
	var msg fakeMsg
	Handler{Creator: f.Creator, FollowUps: FollowUps{Cache: f.cache, Records: f.PG, Forge: forge, Cluster: "core"}, Logger: quiet}.Handle(context.Background(), &msg, raw)
	page, err := f.PG.ListSessions(context.Background(), store.SessionQuery{Principal: principal})
	if err != nil {
		t.Fatal(err)
	}
	return page.Items[0], msg
}

// comment58 is a comment of a person on pull request 58 with the prompt "fix it".
func comment58(t *testing.T) startreq.StartRequest {
	return forgeRequest(t, startreq.ForgeInputs{Event: startreq.EventIssueCommentCreated, Number: 58, Sender: "ada", Prompt: "fix it"})
}

// byHand58 is a request by hand for pull request 58 with the cause.
func byHand58() startreq.StartRequest {
	r := request("manual:1")
	r.TriggerType, r.PullRequest, r.Cause = "manual", 58, agent.CauseRequest
	return r
}

// byUpdate58 is a request by hand for an update of pull request 58.
func byUpdate58() startreq.StartRequest {
	r := byHand58()
	r.Cause = agent.CauseUpdate
	return r
}

// byHandFacts reads the facts of a request by hand, as the consumer does before the lock.
func (f *fixture) byHandFacts(t *testing.T, forge ForgeRelay, r startreq.StartRequest) Facts {
	t.Helper()
	facts, err := FollowUps{Cache: f.cache, Records: f.PG, Forge: forge, Cluster: "core"}.byHand(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	return facts
}

// rowCount counts the rows of the principal.
func (f *fixture) rowCount(t *testing.T) int {
	t.Helper()
	page, err := f.PG.ListSessions(context.Background(), store.SessionQuery{Principal: principal})
	if err != nil {
		t.Fatal(err)
	}
	return len(page.Items)
}

// wantFollowUpRow checks the new running row of a follow-up of pull request 58.
func wantFollowUpRow(t *testing.T, s agent.Session, rec agent.PullRequest) {
	t.Helper()
	wantFollowUpRowCause(t, s, rec, agent.CauseRequest)
}

// wantFollowUpRowCause checks the new running row of a follow-up of pull request 58 with
// the cause that the caller names.
func wantFollowUpRowCause(t *testing.T, s agent.Session, rec agent.PullRequest, cause string) {
	t.Helper()
	if s.State != agent.StateRunning || s.PullRequest == nil || *s.PullRequest != 58 {
		t.Fatalf("row = %s, number %v; want running with 58", s.State, s.PullRequest)
	}
	snap, err := snapshot.Read(s)
	if err != nil || snap.Cause != cause || snap.PullRequest == nil {
		t.Fatalf("snapshot = %+v, %v; want the cause %s and a record", snap, err, cause)
	}
	p := snap.PullRequest
	if p.Head != "head-2" || p.StartHead != "head-2" || p.TargetHead != "target-now" || p.Round != 0 || p.OpenedBy != rec.OpenedBy {
		t.Errorf("record = %+v; want head-2, start head-2, target target-now, round 0, opened by the first run", p)
	}
	if snap.PullRequest.URL != rec.URL {
		t.Errorf("address = %q, want %q", snap.PullRequest.URL, rec.URL)
	}
	if report, _ := s.Context[agent.CtxReport].(map[string]any); report[agent.ReportPullRequestURL] != rec.URL {
		t.Errorf("report = %#v, want the address of the pull request", s.Context[agent.CtxReport])
	}
	if commit, ref, ok := snap.PullRequestHead(); !ok || commit != "head-2" || ref != "refs/pull/58/head" {
		t.Errorf("PullRequestHead = %q %q %v; want head-2 refs/pull/58/head", commit, ref, ok)
	}
}

// TestFollowUpStarts covers a comment and a request by hand. Each one starts a run
// with the cause, the record of the first run, and the head of the pull request.
func TestFollowUpStarts(t *testing.T) {
	t.Run("comment", func(t *testing.T) {
		f, forge, _, rec := followFixture(t)
		s, msg := f.deliver(t, forge, comment58(t))
		if msg != (fakeMsg{acks: 1}) {
			t.Fatalf("message = %+v, want one ack", msg)
		}
		wantFollowUpRow(t, s, rec)
		if snap, err := snapshot.Read(s); err != nil || snap.Inputs["prompt"] != "fix it" {
			t.Errorf("prompt = %v, %v; want the text below the command", snap.Inputs["prompt"], err)
		}
	})
	t.Run("request by hand", func(t *testing.T) {
		f, forge, _, rec := followFixture(t)
		r := byHand58()
		r.TriggerKey = "manual:follow-up"
		s, msg := f.deliver(t, forge, r)
		if msg != (fakeMsg{acks: 1}) {
			t.Fatalf("message = %+v, want one ack", msg)
		}
		wantFollowUpRow(t, s, rec)
	})
}

// TestUpdateStarts covers an update of the present target branch. A clean update starts
// a run with the cause update, with or without a sandbox. A update that has no record of
// the task, or that names a pull request of a fork or of another repository, is skipped
// with not_own_pull_request. A comment of a person who cannot write is skipped with not_permitted.
func TestUpdateStarts(t *testing.T) {
	t.Run("comment", func(t *testing.T) {
		f, forge, _, rec := followFixture(t)
		r := comment58(t)
		r.Cause = agent.CauseUpdate
		s, msg := f.deliver(t, forge, r)
		if msg != (fakeMsg{acks: 1}) {
			t.Fatalf("message = %+v, want one ack", msg)
		}
		wantFollowUpRowCause(t, s, rec, agent.CauseUpdate)
	})
	t.Run("request by hand", func(t *testing.T) {
		f, forge, _, rec := followFixture(t)
		r := byHand58()
		r.TriggerKey, r.Cause = "manual:update", agent.CauseUpdate
		s, msg := f.deliver(t, forge, r)
		if msg != (fakeMsg{acks: 1}) {
			t.Fatalf("message = %+v, want one ack", msg)
		}
		wantFollowUpRowCause(t, s, rec, agent.CauseUpdate)
	})
	t.Run("request by hand with no sandbox", func(t *testing.T) {
		f, forge, _, rec := followFixture(t)
		f.ready = false
		r := byHand58()
		r.TriggerKey, r.Cause = "manual:update-no-sandbox", agent.CauseUpdate
		s, msg := f.deliver(t, forge, r)
		if msg != (fakeMsg{acks: 1}) {
			t.Fatalf("message = %+v, want one ack", msg)
		}
		wantFollowUpRowCause(t, s, rec, agent.CauseUpdate)
	})
	t.Run("comment with no record", func(t *testing.T) {
		f := newFixture(t)
		f.cache.in.Tasks[0].Spec.Workspace = &v1alpha1.AgentTaskWorkspace{Repository: forgeRepo}
		f.cache.in.Tasks[0].Spec.Outputs.PullRequest = &v1alpha1.AgentTaskPullRequest{}
		forge := maintainerForge()
		r := comment58(t)
		r.Cause = agent.CauseUpdate
		s, msg := f.deliver(t, forge, r)
		if msg != (fakeMsg{acks: 1}) || s.State != agent.StateSkipped || s.SkipReason != agent.SkipNotOwnPullRequest {
			t.Errorf("%s %s, message %+v; want skipped not_own_pull_request", s.State, s.SkipReason, msg)
		}
	})
	t.Run("pull request of a fork", func(t *testing.T) {
		f, forge, _, _ := followFixture(t)
		forge.pull.Fork = true
		r := comment58(t)
		r.Cause = agent.CauseUpdate
		s, msg := f.deliver(t, forge, r)
		if msg != (fakeMsg{acks: 1}) || s.State != agent.StateSkipped || s.SkipReason != agent.SkipNotOwnPullRequest {
			t.Errorf("%s %s, message %+v; want skipped not_own_pull_request", s.State, s.SkipReason, msg)
		}
	})
	t.Run("another repository", func(t *testing.T) {
		f, forge, _, _ := followFixture(t)
		const other = "https://git.example.com/a/other"
		forge.permission.Permission = "write"
		in := startreq.ForgeInputs{Event: startreq.EventIssueCommentCreated, Number: 58, Sender: "ada", Prompt: "fix it"}
		in.Forge, in.Repository, in.Delivery = "gitea", other, "d-other-update"
		m, err := in.Map()
		if err != nil {
			t.Fatal(err)
		}
		r := request(startreq.ForgeKey("uid-1", "d-other-update"))
		r.TriggerType, r.Inputs, r.Cause = "forge", m, agent.CauseUpdate
		forge.pull.HeadRef, forge.pull.Fork = "topic-b", false
		s, msg := f.deliver(t, forge, r)
		if msg != (fakeMsg{acks: 1}) || s.State != agent.StateSkipped || s.SkipReason != agent.SkipNotOwnPullRequest {
			t.Errorf("%s %s, message %+v; want skipped not_own_pull_request", s.State, s.SkipReason, msg)
		}
	})
	t.Run("comment of a reader", func(t *testing.T) {
		f, forge, first, _ := followFixture(t)
		forge.permission.Permission = "read"
		r := comment58(t)
		r.Cause = agent.CauseUpdate
		s, msg := f.deliver(t, forge, r)
		if msg != (fakeMsg{acks: 1}) || s.ID == first.ID || s.State != agent.StateSkipped || s.SkipReason != agent.SkipNotPermitted {
			t.Errorf("%s %s, message %+v; want one row skipped not_permitted", s.State, s.SkipReason, msg)
		}
	})
}

// TestFollowUpSkips covers a request by hand that names a pull request that the task
// cannot change. Each row is skipped, and it holds the cause and the number, and no record.
func TestFollowUpSkips(t *testing.T) {
	cases := []struct {
		name   string
		edit   func(f *fixture, forge *fakeForge)
		reason agent.SkipReason
	}{
		{"closed", func(_ *fixture, forge *fakeForge) { forge.pull.State = "closed" }, agent.SkipPullRequestClosed},
		{"merged", func(_ *fixture, forge *fakeForge) { forge.pull.State = "merged" }, agent.SkipPullRequestClosed},
		{"absent", func(_ *fixture, forge *fakeForge) {
			forge.pull = forgeapi.PullInfoReply{Status: forgeapi.Status{Code: forgeapi.CodeNotFound}}
		}, agent.SkipPullRequestClosed},
		{"another source branch", func(_ *fixture, forge *fakeForge) { forge.pull.HeadRef = "other-topic" }, agent.SkipNotOwnPullRequest},
		{"no pull request output", func(f *fixture, _ *fakeForge) { f.cache.in.Tasks[0].Spec.Outputs.PullRequest = nil }, agent.SkipNotOwnPullRequest},
		{"another workspace", func(f *fixture, _ *fakeForge) {
			f.cache.in.Tasks[0].Spec.Workspace = &v1alpha1.AgentTaskWorkspace{Repository: "https://git.example.com/a/other"}
		}, agent.SkipNotOwnPullRequest},
		{"another number", func(_ *fixture, _ *fakeForge) {}, agent.SkipNotOwnPullRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, forge, _, _ := followFixture(t)
			c.edit(f, forge)
			r := byHand58()
			r.TriggerKey = "manual:skip"
			if c.name == "another number" {
				r.PullRequest = 59
			}
			s, msg := f.deliver(t, forge, r)
			if msg != (fakeMsg{acks: 1}) || s.State != agent.StateSkipped || s.SkipReason != c.reason {
				t.Fatalf("row = %s %s, message %+v; want skipped %s", s.State, s.SkipReason, msg, c.reason)
			}
			if s.PullRequest == nil || *s.PullRequest != r.PullRequest {
				t.Errorf("number = %v, want %d", s.PullRequest, r.PullRequest)
			}
			if snap, err := snapshot.Read(s); err != nil || snap.Cause != agent.CauseRequest || snap.PullRequest != nil {
				t.Errorf("snapshot = cause %q, record %+v, %v; want the cause and no record", snap.Cause, snap.PullRequest, err)
			}
		})
	}
}

// TestFollowUpNeedsTheWriteRight sends the plain comment of a person who can only
// read the repository.
func TestFollowUpNeedsTheWriteRight(t *testing.T) {
	f, forge, first, rec := followFixture(t)
	forge.permission.Permission = "read"
	s, msg := f.deliver(t, forge, comment58(t))
	if msg != (fakeMsg{acks: 1}) || s.ID == first.ID || s.State != agent.StateSkipped || s.SkipReason != agent.SkipNotPermitted {
		t.Fatalf("%s %s, message %+v, want one row skipped not_permitted", s.State, s.SkipReason, msg)
	}
	if a := forge.asked; len(a) != 1 || a[0].Login != "ada" || a[0].Repo != forgeRepo {
		t.Errorf("permission reads = %+v, want one read for the person", a)
	}
	page, err := f.PG.ListSessions(context.Background(), store.SessionQuery{Principal: principal})
	if err != nil || len(page.Items) != 2 {
		t.Fatalf("%d rows, %v; want the first run and one skipped row", len(page.Items), err)
	}
	if old, err := snapshot.Read(page.Items[1]); err != nil || *old.PullRequest != rec {
		t.Errorf("record = %+v, %v; want %+v", old.PullRequest, err, rec)
	}
}

// TestCommentOnATaskBranch covers a comment on a pull request from the branch of another
// task, and the same comment on a task with no pull request output.
func TestCommentOnATaskBranch(t *testing.T) {
	t.Run("another task branch", func(t *testing.T) {
		f := newFixture(t)
		f.cache.in.Tasks[0].Spec.Workspace = &v1alpha1.AgentTaskWorkspace{Repository: forgeRepo}
		f.cache.in.Tasks[0].Spec.Outputs.PullRequest = &v1alpha1.AgentTaskPullRequest{}
		forge := maintainerForge()
		forge.pull.HeadRef, forge.pull.Fork = "varroa/review/0123456789ab", false
		s, msg := f.deliver(t, forge, comment58(t))
		if msg != (fakeMsg{acks: 1}) || s.State != agent.StateSkipped || s.SkipReason != agent.SkipNotOwnPullRequest {
			t.Errorf("%s %s, message %+v; want skipped not_own_pull_request", s.State, s.SkipReason, msg)
		}
	})
	t.Run("no pull request output", func(t *testing.T) {
		f := newFixture(t)
		f.cache.in.Tasks[0].Spec.Workspace = &v1alpha1.AgentTaskWorkspace{Repository: forgeRepo}
		forge := maintainerForge()
		forge.pull.HeadRef, forge.pull.Fork = "varroa/review/0123456789ab", false
		s, msg := f.deliver(t, forge, comment58(t))
		if msg != (fakeMsg{acks: 1}) || s.State != agent.StateRunning {
			t.Errorf("%s %s, message %+v; want a first run", s.State, s.SkipReason, msg)
		}
	})
}

// TestCreateFollowUpRace starts two follow-ups of one pull request with the facts of
// one read. One run starts and the other is busy. The running row ends between rounds.
func TestCreateFollowUpRace(t *testing.T) {
	f, forge, _, _ := followFixture(t)
	f.limits(v1alpha1.AgentTaskLimits{Concurrency: 2, ConcurrencyPolicy: "Skip"})
	ctx := context.Background()
	for round := range 20 {
		r1, r2 := byHand58(), byHand58()
		r1.TriggerKey, r2.TriggerKey = fmt.Sprintf("manual:race-%d-a", round), fmt.Sprintf("manual:race-%d-b", round)
		facts := f.byHandFacts(t, forge, r1)
		var wg sync.WaitGroup
		type result struct {
			s   agent.Session
			out Outcome
			err error
		}
		results := make([]result, 2)
		for i, r := range []startreq.StartRequest{r1, r2} {
			wg.Go(func() {
				s, out, err := f.Create(ctx, r, facts)
				results[i] = result{s, out, err}
			})
		}
		wg.Wait()
		var running []agent.Session
		busy := 0
		for _, res := range results {
			if res.err != nil {
				t.Fatalf("round %d: %v", round, res.err)
			}
			if res.s.State == agent.StateRunning {
				running = append(running, res.s)
			}
			if res.s.State == agent.StateSkipped && res.s.SkipReason == agent.SkipPullRequestBusy {
				busy++
			}
		}
		if len(running) != 1 || busy != 1 {
			t.Fatalf("round %d: %d running and %d busy; want one of each", round, len(running), busy)
		}
		f.end(t, running[0])
	}
}

// TestCreateFollowUpStaleRecord reads the facts, then changes the record, then creates.
// The create answers errStale and writes no row. A later follow-up uses the older row.
func TestCreateFollowUpStaleRecord(t *testing.T) {
	f, forge, first, rec := followFixture(t)
	ctx := context.Background()
	r := byHand58()
	r.TriggerKey = "manual:stale"
	facts := f.byHandFacts(t, forge, r)
	before := f.rowCount(t)
	changed := rec
	changed.Head = "head-3"
	if err := f.PG.SetPullRequest(ctx, first.ID, changed); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Create(ctx, r, facts); !errors.Is(err, errStale) {
		t.Fatalf("Create err = %v, want errStale", err)
	}
	if n := f.rowCount(t); n != before {
		t.Fatalf("rows = %d, want %d: a stale create writes no row", n, before)
	}

	forge.permission.Permission = "read"
	if _, msg := f.deliver(t, forge, comment58(t)); msg != (fakeMsg{acks: 1}) {
		t.Fatalf("message = %+v", msg)
	}
	forge.permission.Permission = "write"
	r2 := byHand58()
	r2.TriggerKey = "manual:after-stale"
	s, _ := f.deliver(t, forge, r2)
	snap, err := snapshot.Read(s)
	if err != nil || s.State != agent.StateRunning || snap.PullRequest == nil || snap.PullRequest.OpenedBy != first.ID.String() {
		t.Errorf("later follow-up = %s, %+v, %v; want a running run that uses the record of the first run", s.State, snap.PullRequest, err)
	}
}

// TestCreateFollowUpOrder checks each refusal of a follow-up in the order of the design.
// Each case names one refusal that a person can reach.
func TestCreateFollowUpOrder(t *testing.T) {
	type expect struct {
		outcome Outcome
		reason  agent.SkipReason
		err     error
	}
	cases := []struct {
		name  string
		setup func(t *testing.T, f *fixture, forge *fakeForge) (Facts, string)
		want  expect
	}{
		{"a task that is not accepted", func(_ *testing.T, f *fixture, forge *fakeForge) (Facts, string) {
			f.cache.in.Tasks = nil
			return Facts{}, "manual:order-1"
		}, expect{outcome: Dropped}},
		{"a repeated trigger key", func(t *testing.T, f *fixture, forge *fakeForge) (Facts, string) {
			f.start(t, "manual:order-2", Facts{}, Created)
			return Facts{}, "manual:order-2"
		}, expect{outcome: Dropped}},
		{"the kill switch", func(_ *testing.T, f *fixture, _ *fakeForge) (Facts, string) {
			f.settings.Paused = true
			return Facts{}, "manual:order-3"
		}, expect{outcome: Skipped, reason: agent.SkipKillSwitch}},
		{"fork", func(_ *testing.T, f *fixture, forge *fakeForge) (Facts, string) {
			facts := f.byHandFacts(t, forge, byHand58())
			facts.Skip = agent.SkipFork
			return facts, "manual:order-4"
		}, expect{outcome: Skipped, reason: agent.SkipFork}},
		{"not permitted", func(_ *testing.T, f *fixture, forge *fakeForge) (Facts, string) {
			facts := f.byHandFacts(t, forge, byHand58())
			facts.Skip = agent.SkipNotPermitted
			return facts, "manual:order-5"
		}, expect{outcome: Skipped, reason: agent.SkipNotPermitted}},
		{"no record", func(_ *testing.T, f *fixture, forge *fakeForge) (Facts, string) {
			facts := f.byHandFacts(t, forge, byHand58())
			facts.Skip, facts.FollowUp = agent.SkipNotOwnPullRequest, nil
			return facts, "manual:order-6"
		}, expect{outcome: Skipped, reason: agent.SkipNotOwnPullRequest}},
		{"a busy pull request with a closed state in the facts", func(t *testing.T, f *fixture, forge *fakeForge) (Facts, string) {
			r := byHand58()
			r.TriggerKey = "manual:order-7a"
			f.start(t, "manual:order-7a", f.byHandFacts(t, forge, r), Created)
			forge.pull.State = "closed"
			return f.byHandFacts(t, forge, byHand58()), "manual:order-7"
		}, expect{outcome: Skipped, reason: agent.SkipPullRequestBusy}},
		{"a stale record", func(t *testing.T, f *fixture, forge *fakeForge) (Facts, string) {
			facts := f.byHandFacts(t, forge, byHand58())
			rec := facts.FollowUp.Row.Record
			rec.Head = "head-9"
			if err := f.PG.SetPullRequest(context.Background(), facts.FollowUp.Row.ID, rec); err != nil {
				t.Fatal(err)
			}
			return facts, "manual:order-8"
		}, expect{err: errStale}},
		{"a closed pull request", func(_ *testing.T, f *fixture, forge *fakeForge) (Facts, string) {
			forge.pull.State = "closed"
			return f.byHandFacts(t, forge, byHand58()), "manual:order-9"
		}, expect{outcome: Skipped, reason: agent.SkipPullRequestClosed}},
		{"runs per day", func(_ *testing.T, f *fixture, forge *fakeForge) (Facts, string) {
			f.limits(v1alpha1.AgentTaskLimits{Concurrency: 5, RunsPerDay: 1})
			return f.byHandFacts(t, forge, byHand58()), "manual:order-10"
		}, expect{outcome: Skipped, reason: agent.SkipRunsDay}},
		{"no sandbox", func(_ *testing.T, f *fixture, forge *fakeForge) (Facts, string) {
			f.ready = false
			return f.byHandFacts(t, forge, byHand58()), "manual:order-11"
		}, expect{outcome: Skipped, reason: agent.SkipSandboxUnavailable}},
		{"runs per day of an update", func(t *testing.T, f *fixture, forge *fakeForge) (Facts, string) {
			f.limits(v1alpha1.AgentTaskLimits{Concurrency: 5, RunsPerDay: 1})
			return f.byHandFacts(t, forge, byUpdate58()), "manual:order-10u"
		}, expect{outcome: Skipped, reason: agent.SkipRunsDay}},
		{"concurrency", func(t *testing.T, f *fixture, forge *fakeForge) (Facts, string) {
			f.limits(v1alpha1.AgentTaskLimits{Concurrency: 1, ConcurrencyPolicy: "Skip"})
			f.start(t, "manual:order-12a", Facts{}, Created)
			return f.byHandFacts(t, forge, byHand58()), "manual:order-12"
		}, expect{outcome: Skipped, reason: agent.SkipConcurrency}},
		{"concurrency of an update", func(t *testing.T, f *fixture, forge *fakeForge) (Facts, string) {
			f.limits(v1alpha1.AgentTaskLimits{Concurrency: 1, ConcurrencyPolicy: "Skip"})
			f.start(t, "manual:order-12ua", Facts{}, Created)
			return f.byHandFacts(t, forge, byUpdate58()), "manual:order-12u"
		}, expect{outcome: Skipped, reason: agent.SkipConcurrency}},
		{"replace with an active run of the pull request", func(t *testing.T, f *fixture, forge *fakeForge) (Facts, string) {
			f.limits(v1alpha1.AgentTaskLimits{Concurrency: 1, ConcurrencyPolicy: "Replace"})
			r := byHand58()
			r.TriggerKey = "manual:order-13a"
			active := f.start(t, "manual:order-13a", f.byHandFacts(t, forge, r), Created)
			t.Cleanup(func() {
				if f.state(t, active) != agent.StateRunning {
					t.Errorf("the active run changed")
				}
			})
			return f.byHandFacts(t, forge, byHand58()), "manual:order-13"
		}, expect{outcome: Skipped, reason: agent.SkipPullRequestBusy}},
	}
	// The automatic rows. A stop of the reads in AutomaticFacts writes no row, so the
	// request never reaches Create for those.
	type autoCase struct {
		name  string
		setup func(t *testing.T, f *fixture, forge *fakeForge) (Facts, string)
		want  expect
	}
	autoCases := []autoCase{
		{"an automatic request with no record", func(t *testing.T, f *fixture, _ *fakeForge) (Facts, string) {
			return f.autoFacts(t, 61), "follow-up:order-a1"
		}, expect{outcome: Dropped}},
		{"an automatic request of a task that lost the cause", func(t *testing.T, f *fixture, _ *fakeForge) (Facts, string) {
			facts := f.autoFacts(t, 58)
			f.cache.in.Tasks[0].Spec.Outputs.PullRequest.FollowUps = nil
			return facts, "follow-up:order-a2"
		}, expect{outcome: Dropped}},
		{"an automatic request of a busy pull request", func(t *testing.T, f *fixture, forge *fakeForge) (Facts, string) {
			facts := f.autoFacts(t, 58)
			f.start(t, "manual:order-a3b", f.byHandFacts(t, forge, byHand58()), Created)
			return facts, "follow-up:order-a3"
		}, expect{outcome: Skipped, reason: agent.SkipPullRequestBusy}},
		{"an automatic request with a changed record", func(t *testing.T, f *fixture, _ *fakeForge) (Facts, string) {
			facts := f.autoFacts(t, 58)
			rec := facts.FollowUp.Row.Record
			rec.Head = "head-9"
			if err := f.PG.SetPullRequest(context.Background(), facts.FollowUp.Row.ID, rec); err != nil {
				t.Fatal(err)
			}
			return facts, "follow-up:order-a4"
		}, expect{err: errStale}},
		{"an automatic request at round 3", func(t *testing.T, f *fixture, _ *fakeForge) (Facts, string) {
			f.setRound(t, followup.MaxRounds)
			return f.autoFacts(t, 58), "follow-up:order-a5"
		}, expect{outcome: Skipped, reason: agent.SkipFollowUpLimit}},
		{"an automatic request at round 3 of a busy pull request", func(t *testing.T, f *fixture, forge *fakeForge) (Facts, string) {
			rec := f.setRound(t, followup.MaxRounds)
			facts := f.autoFacts(t, 58)
			active := f.start(t, "manual:order-a6b", f.byHandFacts(t, forge, byHand58()), Created)
			busy := rec
			busy.Head = "head-2"
			if err := f.PG.SetPullRequest(context.Background(), active.ID, busy); err != nil {
				t.Fatal(err)
			}
			return facts, "follow-up:order-a6"
		}, expect{outcome: Skipped, reason: agent.SkipPullRequestBusy}},
		{"a repeated automatic trigger key", func(t *testing.T, f *fixture, _ *fakeForge) (Facts, string) {
			facts := f.autoFacts(t, 58)
			if _, out, err := f.Create(context.Background(), automaticRequest("follow-up:order-a7"), facts); err != nil || out != Created {
				t.Fatalf("the first event = %s, %v; want created", out, err)
			}
			return facts, "follow-up:order-a7"
		}, expect{outcome: Dropped}},
		{"a repeated automatic trigger key after a skipped row", func(t *testing.T, f *fixture, _ *fakeForge) (Facts, string) {
			f.setRound(t, followup.MaxRounds)
			facts := f.autoFacts(t, 58)
			if _, out, err := f.Create(context.Background(), automaticRequest("follow-up:order-a8"), facts); err != nil || out != Skipped {
				t.Fatalf("the first event = %s, %v; want skipped", out, err)
			}
			return facts, "follow-up:order-a8"
		}, expect{outcome: Dropped}},
	}
	for _, c := range autoCases {
		t.Run(c.name, func(t *testing.T) {
			f, forge, _, _ := followFixture(t)
			f.cache.in.Tasks[0].Spec.Outputs.PullRequest.FollowUps = &v1alpha1.AgentTaskFollowUps{Causes: []string{agent.CauseBuildFailed}}
			facts, key := c.setup(t, f, forge)
			r := automaticRequest(key)
			before := f.rowCount(t)
			s, out, err := f.Create(context.Background(), r, facts)
			if c.want.err != nil {
				if !errors.Is(err, c.want.err) || f.rowCount(t) != before {
					t.Fatalf("err = %v, rows %d -> %d; want %v and no row", err, before, f.rowCount(t), c.want.err)
				}
				return
			}
			if err != nil || out != c.want.outcome {
				t.Fatalf("outcome = %q, %v; want %q", out, err, c.want.outcome)
			}
			if out == Dropped {
				if f.rowCount(t) != before {
					t.Errorf("rows = %d, want %d: a dropped request writes no row", f.rowCount(t), before)
				}
				return
			}
			if f.rowCount(t) != before+1 {
				t.Errorf("rows = %d, want %d: a limit or a busy pull request writes one row", f.rowCount(t), before+1)
			}
			if s.SkipReason != c.want.reason {
				t.Errorf("reason = %s, want %s", s.SkipReason, c.want.reason)
			}
		})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, forge, _, _ := followFixture(t)
			facts, key := c.setup(t, f, forge)
			if c.name == "a repeated trigger key" {
				// The key was used by the setup, so the same key again is dropped.
				facts = Facts{}
			}
			r := byHand58()
			r.TriggerKey = key
			if c.name == "a repeated trigger key" {
				r.PullRequest, r.Cause = 0, ""
			}
			before := f.rowCount(t)
			s, out, err := f.Create(context.Background(), r, facts)
			if c.want.err != nil {
				if !errors.Is(err, c.want.err) || f.rowCount(t) != before {
					t.Fatalf("err = %v, rows %d -> %d; want %v and no row", err, before, f.rowCount(t), c.want.err)
				}
				return
			}
			if err != nil || out != c.want.outcome {
				t.Fatalf("outcome = %q, %v; want %q", out, err, c.want.outcome)
			}
			if c.want.outcome == Dropped {
				if f.rowCount(t) != before {
					t.Errorf("rows = %d, want %d: a dropped request writes no row", f.rowCount(t), before)
				}
				return
			}
			if s.SkipReason != c.want.reason {
				t.Errorf("reason = %s, want %s", s.SkipReason, c.want.reason)
			}
		})
	}
}

// TestWaitingRunHoldsOnePullRequest checks that a run that waits for an approval holds its
// pull request, and that another pull request and a cron start still start.
func TestWaitingRunHoldsOnePullRequest(t *testing.T) {
	f, forge, _, _ := followFixture(t)
	f.limits(v1alpha1.AgentTaskLimits{Concurrency: 1, ConcurrencyPolicy: "Skip"})
	ctx := context.Background()
	r := byHand58()
	r.TriggerKey = "manual:waiting"
	waiting := f.start(t, "manual:waiting", f.byHandFacts(t, forge, r), Created)
	ev, err := agent.NewEvent(agent.EventApprovalRequested, map[string]string{"approval_id": "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.PG.CreateTaskApproval(ctx, waiting.ID, agent.Approval{
		ID: uuid.New(), CallID: "call", Tool: "update_pull_request", TargetKind: agent.TargetNone,
		Arguments: []byte(`{}`), ExpiresAt: f.now.Add(time.Hour),
	}, ev); err != nil {
		t.Fatal(err)
	}
	if f.state(t, waiting) != agent.StateWaitingApproval {
		t.Fatalf("state = %s, want waiting_approval", f.state(t, waiting))
	}
	r2 := byHand58()
	r2.TriggerKey = "manual:waiting-again"
	s, out, err := f.Create(ctx, r2, f.byHandFacts(t, forge, r2))
	if err != nil || out != Skipped || s.SkipReason != agent.SkipPullRequestBusy {
		t.Errorf("a request for 58 = %q %s, %v; want skipped pull_request_busy", out, s.SkipReason, err)
	}
	// Pull request 61 has its own record. The forge answers its branch.
	first61 := f.start(t, "manual:61-first", Facts{}, Created)
	rec61 := agent.PullRequest{
		Repository: forgeRepo, Number: 61, URL: forgeRepo + "/pulls/61", Branch: taskbundle.Branch("review", first61.ID.String()),
		Base: "main", OpenedBy: first61.ID.String(), Head: "head-61",
	}
	if err := f.PG.SetPullRequest(ctx, first61.ID, rec61); err != nil {
		t.Fatal(err)
	}
	f.end(t, first61)
	forge.pull.HeadRef = rec61.Branch
	r3 := byHand58()
	r3.PullRequest, r3.TriggerKey = 61, "manual:61"
	s, out, err = f.Create(ctx, r3, f.byHandFacts(t, forge, r3))
	if err != nil || out != Created || s.State != agent.StateRunning {
		t.Errorf("a request for 61 = %q %s, %v; want a running run", out, s.State, err)
	}
	f.end(t, s)
	// A cron start counts only the running runs, so the waiting run does not stop it.
	if _, out, err := f.Create(ctx, request("cron:waiting"), Facts{}); err != nil || out != Created {
		t.Errorf("a cron start = %q, %v; want created", out, err)
	}
}

// TestFollowUpOfAnotherRepository names repository B in the trigger. A comment on pull
// request 58 of B starts a first run, because B holds no record of the task.
func TestFollowUpOfAnotherRepository(t *testing.T) {
	f, forge, _, rec := followFixture(t)
	const other = "https://git.example.com/a/other"
	forge.permission.Permission = "write"
	in := startreq.ForgeInputs{Event: startreq.EventIssueCommentCreated, Number: 58, Sender: "ada", Prompt: "fix it"}
	in.Forge, in.Repository, in.Delivery = "gitea", other, "d-other"
	m, err := in.Map()
	if err != nil {
		t.Fatal(err)
	}
	r := request(startreq.ForgeKey("uid-1", "d-other"))
	r.TriggerType, r.Inputs = "forge", m
	forge.pull.HeadRef, forge.pull.Fork = "topic-b", false
	s, msg := f.deliver(t, forge, r)
	if msg != (fakeMsg{acks: 1}) || s.State != agent.StateRunning {
		t.Fatalf("%s %s, message %+v; want a first run", s.State, s.SkipReason, msg)
	}
	if s.PullRequest != nil && *s.PullRequest == 58 {
		t.Errorf("number = 58, want no number for another repository")
	}
	snap, err := snapshot.Read(s)
	if err != nil || snap.PullRequest != nil {
		t.Errorf("snapshot record = %+v, %v; want none", snap.PullRequest, err)
	}
	if len(forge.asked) == 0 || forge.asked[len(forge.asked)-1].Repo != other {
		t.Errorf("permission reads = %+v, want one for repository B", forge.asked)
	}
	if got, err := f.PG.PullRequestRow(context.Background(), principal, 58); err != nil || got.Record.Head != rec.Head {
		t.Errorf("record of A = %+v, %v; want unchanged", got.Record, err)
	}
}

// TestFollowUpForkRefused answers a fork for the recorded number. The row is skipped
// with not_own_pull_request.
func TestFollowUpForkRefused(t *testing.T) {
	f, forge, _, _ := followFixture(t)
	forge.pull.Fork = true
	r := byHand58()
	r.TriggerKey = "manual:fork"
	s, msg := f.deliver(t, forge, r)
	if msg != (fakeMsg{acks: 1}) || s.State != agent.StateSkipped || s.SkipReason != agent.SkipNotOwnPullRequest {
		t.Errorf("%s %s, message %+v; want skipped not_own_pull_request", s.State, s.SkipReason, msg)
	}
}

// TestFollowUpOfAReplacedTask gives the task another UID. The record then belongs to
// another task, so the row is skipped. A branch with no record gives the same reason.
func TestFollowUpOfAReplacedTask(t *testing.T) {
	f, forge, _, _ := followFixture(t)
	f.cache.in.Tasks[0].UID = "uid-2"
	r := byHand58()
	r.TriggerKey = "manual:replaced"
	s, msg := f.deliver(t, forge, r)
	if msg != (fakeMsg{acks: 1}) || s.State != agent.StateSkipped || s.SkipReason != agent.SkipNotOwnPullRequest {
		t.Errorf("replaced task: %s %s, message %+v; want skipped not_own_pull_request", s.State, s.SkipReason, msg)
	}

	g := newFixture(t)
	g.cache.in.Tasks[0].Spec.Workspace = &v1alpha1.AgentTaskWorkspace{Repository: forgeRepo}
	g.cache.in.Tasks[0].Spec.Outputs.PullRequest = &v1alpha1.AgentTaskPullRequest{}
	forge2 := maintainerForge()
	forge2.pull.HeadRef, forge2.pull.Fork = "varroa/review/0123456789ab", false
	s, msg = g.deliver(t, forge2, comment58(t))
	if msg != (fakeMsg{acks: 1}) || s.State != agent.StateSkipped || s.SkipReason != agent.SkipNotOwnPullRequest {
		t.Errorf("branch with no record: %s %s, message %+v; want skipped not_own_pull_request", s.State, s.SkipReason, msg)
	}
}

// TestFollowUpForgeFaults checks that a failed read of the pull request is a retry with
// no row, and that a closed answer is a skipped row.
func TestFollowUpForgeFaults(t *testing.T) {
	down := errors.New("relay did not answer")
	for name, edit := range map[string]func(*fakeForge){
		"no state":    func(f *fakeForge) { f.pull.State = "" },
		"no target":   func(f *fakeForge) { f.pull.TargetSHA = "" },
		"relay error": func(f *fakeForge) { f.pullErr = down },
	} {
		t.Run(name, func(t *testing.T) {
			f, forge, _, _ := followFixture(t)
			edit(forge)
			r := byHand58()
			r.TriggerKey = "manual:fault"
			raw, err := startreq.Encode(r)
			if err != nil {
				t.Fatal(err)
			}
			var msg fakeMsg
			before := f.rowCount(t)
			Handler{Creator: f.Creator, FollowUps: FollowUps{Cache: f.cache, Records: f.PG, Forge: forge, Cluster: "core"}, Logger: quiet}.Handle(context.Background(), &msg, raw)
			if msg.nak != 60*time.Second || f.rowCount(t) != before {
				t.Errorf("message %+v, rows %d -> %d; want a retry after 60s and no row", msg, before, f.rowCount(t))
			}
		})
	}
	t.Run("not found", func(t *testing.T) {
		f, forge, _, _ := followFixture(t)
		forge.pull = forgeapi.PullInfoReply{Status: forgeapi.Status{Code: forgeapi.CodeNotFound}}
		r := byHand58()
		r.TriggerKey = "manual:absent"
		s, msg := f.deliver(t, forge, r)
		if msg != (fakeMsg{acks: 1}) || s.State != agent.StateSkipped || s.SkipReason != agent.SkipPullRequestClosed {
			t.Errorf("%s %s, message %+v; want skipped pull_request_closed", s.State, s.SkipReason, msg)
		}
	})
}
