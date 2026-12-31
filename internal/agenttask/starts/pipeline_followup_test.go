package starts

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/followup"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskbundle"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

func newPool(ctx context.Context, cfg *pgxpool.Config) (*pgxpool.Pool, error) {
	return pgxpool.NewWithConfig(ctx, cfg)
}

func sameJSON(t *testing.T, got []byte, want string) bool {
	t.Helper()
	var a, b any
	if err := json.Unmarshal(got, &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &b); err != nil {
		t.Fatal(err)
	}
	return reflect.DeepEqual(a, b)
}

// roundFixture has the open pull request 58 of the task at head-1 with round 1, the
// consent to the cause pipeline, and the ask of a build of its branch at head-1.
func roundFixture(t *testing.T) (*pipeFixture, pipeapi.StartAsk) {
	t.Helper()
	t.Parallel()
	base, forge, _, rec := followFixture(t)
	base.setRound(t, 1)
	f := base.pipeline(forge)
	f.consent(agent.CauseBuildFailed, pipeapi.CausePipeline)
	forge.pull.HeadSHA = "head-1"
	ask := pipeAsk("r1")
	ask.BuildClass, ask.SourceBranch = pipeapi.ClassChangeRequest, rec.Branch
	ask.Trusted = &pipeapi.Revision{Repository: forgeRepo, Ref: "refs/heads/" + rec.Branch, Commit: "head-1"}
	return f, ask
}

func (f *pipeFixture) consent(causes ...string) {
	f.task(func(t *v1alpha1.AgentTask) {
		t.Spec.Outputs.PullRequest.FollowUps = &v1alpha1.AgentTaskFollowUps{Causes: causes}
	})
}

// setHead sets the head of the newest record of pull request 58.
func (f *pipeFixture) setHead(t *testing.T, head string) {
	t.Helper()
	row, err := f.PG.PullRequestRow(context.Background(), principal, 58)
	if err != nil {
		t.Fatal(err)
	}
	row.Record.Head = head
	if err := f.PG.SetPullRequest(context.Background(), row.ID, row.Record); err != nil {
		t.Fatal(err)
	}
}

// addRow stores one run of the principal that holds a record of pull request 58.
func (f *pipeFixture) addRow(t *testing.T, state agent.SessionState) {
	t.Helper()
	old, err := f.PG.PullRequestRow(context.Background(), principal, 58)
	if err != nil {
		t.Fatal(err)
	}
	src, err := f.PG.GetSession(context.Background(), old.ID)
	if err != nil {
		t.Fatal(err)
	}
	number := 58
	s := agent.Session{
		Kind: agent.KindAgentTask, Principal: principal, Tenant: "tenant-a", Cluster: "core", Trigger: "manual",
		KeySource: agent.KeySourceTenant, DataSharing: agent.DataMetadata, State: state, StartedAt: f.now, Context: src.Context, PullRequest: &number,
	}
	if _, _, err := f.PG.CreateSession(context.Background(), s, nil); err != nil {
		t.Fatal(err)
	}
}

func TestPipelineFollowUp(t *testing.T) {
	const notOwn = string(agent.SkipNotOwnPullRequest)
	t.Run("a build continues the own pull request with the whole record", func(t *testing.T) {
		f, ask := roundFixture(t)
		f.forge.pull.BaseRef = "release"
		s := f.want(t, ask, Created, "")
		snap, err := snapshot.Read(s)
		if err != nil {
			t.Fatal(err)
		}
		p := snap.PullRequest
		if s.Trigger != "follow_up" || snap.Trigger.Type != "follow_up" || snap.Trigger.Key != "pipeline:r1:s1:a1" || snap.Cause != "pipeline" ||
			s.PullRequest == nil || *s.PullRequest != 58 || snap.Caller == nil || snap.Build != nil {
			t.Errorf("row = %+v, snapshot = %+v", s, snap)
		}
		if p == nil || p.Head != "head-1" || p.StartHead != "head-1" || p.TargetHead != "target-now" || p.Base != "release" || p.Round != 2 {
			t.Errorf("record = %+v; want both heads at head-1, target-now, release, and round 2", p)
		}
		if commit, _, ok := snap.PullRequestHead(); !ok || commit != "head-1" || !snap.IsFollowUp() {
			t.Errorf("the sandbox starts at %q", commit)
		}
		if err := snapshot.Known(s); err != nil {
			t.Errorf("the supervisor does not take the row: %v", err)
		}
		if url := s.TaskReport().PullRequestURL; !strings.HasSuffix(url, "/pulls/58") {
			t.Errorf("address = %q", url)
		}
		if evs, err := f.PG.Events(context.Background(), s.ID, 0, 10); err != nil || len(evs) != 0 {
			t.Errorf("events = %+v, %v; want no message about the ref of the task", evs, err)
		}
		if got := f.want(t, ask, Existing, ""); got.ID != s.ID {
			t.Errorf("a repeat = %s, want %s", got.ID, s.ID)
		}
	})
	t.Run("the cause pipeline needs both parts", func(t *testing.T) {
		f, ask := roundFixture(t)
		f.task(func(t *v1alpha1.AgentTask) { t.Spec.Triggers = nil })
		f.want(t, ask, Refused, pipeapi.ReasonTaskNotAvailable)
	})
	t.Run("the task gave no consent", func(t *testing.T) {
		f, ask := roundFixture(t)
		f.consent(agent.CauseBuildFailed)
		f.want(t, ask, Refused, pipeapi.ReasonFollowUpNotAllowed)
	})
	t.Run("the fourth round is stopped", func(t *testing.T) {
		f, ask := roundFixture(t)
		f.setRound(t, followup.MaxRounds)
		s := f.want(t, ask, Skipped, string(agent.SkipFollowUpLimit))
		f.wantDone(t, s, agent.StateSkipped)
		if snap, err := snapshot.Read(s); err != nil || s.PullRequest == nil || snap.Cause != "pipeline" || snap.PullRequest != nil {
			t.Errorf("snapshot = %+v, number %v, %v; want the cause, the number, and no record", snap, s.PullRequest, err)
		}
	})
	for name, change := range map[string]func(t *testing.T, f *pipeFixture, ask *pipeapi.StartAsk){
		"the branch of another task": func(_ *testing.T, _ *pipeFixture, ask *pipeapi.StartAsk) {
			ask.SourceBranch = "varroa/a/4d2a6c8e0f17"
		},
		"a branch of the task with no record": func(_ *testing.T, _ *pipeFixture, ask *pipeapi.StartAsk) {
			ask.SourceBranch = taskbundle.Branch("review", "00000000-0000-7000-8000-000000000001")
		},
		"a task that was created again": func(_ *testing.T, f *pipeFixture, _ *pipeapi.StartAsk) {
			f.task(func(t *v1alpha1.AgentTask) { t.UID = "uid-2" })
		},
		"a Tenant that was created again": func(_ *testing.T, f *pipeFixture, ask *pipeapi.StartAsk) {
			f.objects.edit(func(in *accept.Input) { in.Tenants[0].UID = "tenant-uid-2" })
			ask.TenantUID = "tenant-uid-2"
		},
		"the same branch and commit in another repository": func(_ *testing.T, _ *pipeFixture, ask *pipeapi.StartAsk) {
			ask.Trusted.Repository = "https://git.example.com/a/mirror"
		},
		"the head moved after the build": func(_ *testing.T, f *pipeFixture, _ *pipeapi.StartAsk) {
			f.forge.pull.HeadSHA = "head-2"
		},
		"a pipeline start with old facts gets a row": func(t *testing.T, f *pipeFixture, _ *pipeapi.StartAsk) {
			f.forge.pull.HeadSHA = "head-2"
			f.setHead(t, "head-2")
		},
		"the record is behind the build and the forge": func(_ *testing.T, f *pipeFixture, ask *pipeapi.StartAsk) {
			f.forge.pull.HeadSHA, ask.Trusted.Commit = "head-2", "head-2"
		},
		"the pull request is closed": func(_ *testing.T, f *pipeFixture, _ *pipeapi.StartAsk) { f.forge.pull.State = "closed" },
		"the pull request is merged": func(_ *testing.T, f *pipeFixture, _ *pipeapi.StartAsk) { f.forge.pull.State = "merged" },
		"the forge has no such pull request": func(_ *testing.T, f *pipeFixture, _ *pipeapi.StartAsk) {
			f.forge.pull = forgeapi.PullInfoReply{Status: forgeapi.Status{Code: forgeapi.CodeNotFound}}
		},
		"a build with no trusted revision": func(_ *testing.T, _ *pipeFixture, ask *pipeapi.StartAsk) { ask.Trusted = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f, ask := roundFixture(t)
			change(t, f, &ask)
			s := f.want(t, ask, Skipped, notOwn)
			f.wantDone(t, s, agent.StateSkipped)
			if snap, err := snapshot.Read(s); err != nil || s.Trigger != "pipeline" || snap.Cause != "" || s.PullRequest != nil || snap.PullRequest != nil {
				t.Errorf("row = %s, number %v, snapshot = %+v, %v; want no mark of a round", s.Trigger, s.PullRequest, snap, err)
			}
		})
	}
	t.Run("the record changes between the read and the lock", func(t *testing.T) {
		f, ask := roundFixture(t)
		got := f.during(t, ask, func() { f.setHead(t, "head-2") })
		// The second read still finds head-1 on the forge.
		if got.Outcome != Skipped || string(got.Session.SkipReason) != notOwn || len(f.forge.pulls) != 2 {
			t.Errorf("start = %s %s after %d reads, want not_own_pull_request after 2", got.Outcome, got.Session.SkipReason, len(f.forge.pulls))
		}
	})
	t.Run("a review gate is no round", func(t *testing.T) {
		f, ask := roundFixture(t)
		f.setRound(t, followup.MaxRounds)
		f.task(func(t *v1alpha1.AgentTask) { t.Spec.Outputs.PullRequest = nil })
		ask.Trusted.Commit = strings.Repeat("c", 40)
		s := f.want(t, ask, Created, "")
		snap, err := snapshot.Read(s)
		if err != nil || s.Trigger != "pipeline" || snap.Cause != "" || snap.Build == nil || snap.Build.Commit != ask.Trusted.Commit || len(f.forge.pulls) != 0 {
			t.Errorf("row = %s, snapshot = %+v, %v; want an ordinary run at the commit of the build", s.Trigger, snap, err)
		}
		if row, err := f.PG.PullRequestRow(context.Background(), principal, 58); err != nil || row.Record.Round != followup.MaxRounds {
			t.Errorf("round = %d, %v; want no change", row.Record.Round, err)
		}
	})
	t.Run("a forge that does not answer gives no row", func(t *testing.T) {
		f, ask := roundFixture(t)
		f.forge.pullErr = context.DeadlineExceeded
		before, _ := f.counts(t)
		if got, err := f.StartPipeline(context.Background(), ask, f.pulls()); err == nil {
			t.Errorf("start = %+v, want an error", got)
		}
		if after, _ := f.counts(t); after != before {
			t.Error("a failed read wrote a row")
		}
	})
}

// TestForeignFollowUp sends the start of a build of another tenant on the branch of the
// pull request.
func TestForeignFollowUp(t *testing.T) {
	foreign := func(ask pipeapi.StartAsk) pipeapi.StartAsk {
		ask.Caller.Tenant, ask.Caller.JobPath = "alpha", "alpha/deploy"
		return ask
	}
	release := func(t *v1alpha1.AgentTask) { t.Spec.Triggers[1].Jobs = []string{"release"} }
	t.Run("A build of another tenant continues the pull request", func(t *testing.T) {
		f, ask := roundFixture(t)
		f.task(release)
		f.export()
		f.setRound(t, 0)
		s := f.want(t, foreign(ask), Created, "")
		snap, err := snapshot.Read(s)
		if err != nil || s.Trigger != "follow_up" || snap.Cause != pipeapi.CausePipeline || snap.PullRequest == nil || snap.PullRequest.Round != 1 ||
			s.Tenant != "tenant-a" || snap.Caller == nil || snap.Caller.Tenant != "alpha" {
			t.Errorf("row = %s of %s, snapshot = %+v, %v; want the round 1 of tenant-a from alpha", s.Trigger, s.Tenant, snap, err)
		}
	})
	t.Run("the task has no export", func(t *testing.T) {
		f, ask := roundFixture(t)
		f.want(t, foreign(ask), Refused, pipeapi.ReasonTaskNotAvailable)
	})
	t.Run("the task gave no consent", func(t *testing.T) {
		f, ask := roundFixture(t)
		f.export()
		f.consent(agent.CauseBuildFailed)
		f.want(t, foreign(ask), Refused, pipeapi.ReasonFollowUpNotAllowed)
	})
}

// TestFollowUpOrder has two lines of the rule that are true at one time in each case. The
// one with the lower number decides.
func TestFollowUpOrder(t *testing.T) {
	notOwn := func(_ *testing.T, f *pipeFixture) { f.forge.pull.State = "closed" }
	noConsent := func(_ *testing.T, f *pipeFixture) { f.consent(agent.CauseBuildFailed) }
	busy := func(t *testing.T, f *pipeFixture) { f.addRow(t, agent.StateRunning) }
	limit := func(t *testing.T, f *pipeFixture) { f.setRound(t, followup.MaxRounds) }
	paused := func(_ *testing.T, f *pipeFixture) { f.settings.Paused = true }
	full := func(_ *testing.T, f *pipeFixture) { f.ready = false }
	for _, tc := range []struct {
		name          string
		first, second func(*testing.T, *pipeFixture)
		outcome       Outcome
		reason        string
	}{
		{"2 and 3", notOwn, noConsent, Skipped, string(agent.SkipNotOwnPullRequest)},
		{"2 and 4", busy, notOwn, Skipped, string(agent.SkipNotOwnPullRequest)},
		{"2 and 5", limit, notOwn, Skipped, string(agent.SkipNotOwnPullRequest)},
		{"3 and 4", busy, noConsent, Refused, pipeapi.ReasonFollowUpNotAllowed},
		{"3 and 5", limit, noConsent, Refused, pipeapi.ReasonFollowUpNotAllowed},
		{"4 and 5", limit, busy, Skipped, string(agent.SkipPullRequestBusy)},
		{"2 and the kill switch", notOwn, paused, Skipped, string(agent.SkipNotOwnPullRequest)},
		{"3 and the kill switch", noConsent, paused, Refused, pipeapi.ReasonFollowUpNotAllowed},
		{"5 and the kill switch", limit, paused, Skipped, string(agent.SkipFollowUpLimit)},
		{"the kill switch and the sandbox", paused, full, Skipped, string(agent.SkipKillSwitch)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, ask := roundFixture(t)
			tc.first(t, f)
			tc.second(t, f)
			f.want(t, ask, tc.outcome, tc.reason)
		})
	}
	// Line 1 is true at the first try with each other line. The start reads again, and the
	// other line then decides with the new facts.
	for name, tc := range map[string]struct {
		change  func(*testing.T, *pipeFixture)
		outcome Outcome
		reason  string
	}{
		"1 and 2": {notOwn, Skipped, string(agent.SkipNotOwnPullRequest)},
		"1 and 3": {noConsent, Refused, pipeapi.ReasonFollowUpNotAllowed},
		"1 and 4": {busy, Skipped, string(agent.SkipPullRequestBusy)},
		"1 and 5": {limit, Skipped, string(agent.SkipFollowUpLimit)},
	} {
		t.Run(name, func(t *testing.T) {
			f, ask := roundFixture(t)
			tc.change(t, f)
			forge := &movingForge{fakeForge: f.forge}
			pulls := f.pulls()
			pulls.Forge = forge
			forge.after = func(n int) {
				if n == 1 {
					f.addRow(t, agent.StateCompleted)
					if name == "1 and 4" {
						f.addRow(t, agent.StateRunning)
					}
				}
			}
			got, err := f.StartPipeline(context.Background(), ask, pulls)
			if err != nil {
				t.Fatal(err)
			}
			reason := got.Reason
			if got.Outcome == Skipped {
				reason = string(got.Session.SkipReason)
			}
			if got.Outcome != tc.outcome || reason != tc.reason || forge.reads != 2 {
				t.Errorf("start = %s %q after %d reads, want %s %q after 2", got.Outcome, reason, forge.reads, tc.outcome, tc.reason)
			}
		})
	}
}

// movingForge runs after when the answer of a read exists and before the caller gets it.
type movingForge struct {
	*fakeForge
	mu    sync.Mutex
	reads int
	after func(n int)
}

func (f *movingForge) PullInfo(ctx context.Context, cluster string, r forgeapi.PullInfoRequest) (forgeapi.PullInfoReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	reply, err := f.fakeForge.PullInfo(ctx, cluster, r)
	f.after(f.reads)
	return reply, err
}

// TestFreshFactsBeforeTheHead moves the record and the branch to the commit of the build
// after the forge read. The start reads again and makes a round.
func TestFreshFactsBeforeTheHead(t *testing.T) {
	f, ask := roundFixture(t)
	ask.Trusted.Commit = "head-2"
	forge := &movingForge{fakeForge: f.forge}
	forge.after = func(n int) {
		if n == 1 {
			f.setHead(t, "head-2")
			f.forge.pull.HeadSHA = "head-2"
		}
	}
	pulls := f.pulls()
	pulls.Forge = forge
	before, _ := f.counts(t)
	got, err := f.StartPipeline(context.Background(), ask, pulls)
	if err != nil || got.Outcome != Created || forge.reads != 2 {
		t.Fatalf("start = %s %s, %v after %d reads; want a round after 2", got.Outcome, got.Session.SkipReason, err, forge.reads)
	}
	if snap, err := snapshot.Read(got.Session); err != nil || snap.PullRequest == nil || snap.PullRequest.StartHead != "head-2" {
		t.Errorf("record = %+v, %v; want the start at head-2", snap.PullRequest, err)
	}
	if after, _ := f.counts(t); after != before+1 {
		t.Errorf("%d new rows, want one", after-before)
	}
}
