package starts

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
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskbundle"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

func (f *fixture) causes(causes ...string) {
	f.cache.in.Tasks[0].Spec.Outputs.PullRequest.FollowUps = &v1alpha1.AgentTaskFollowUps{Causes: causes}
}

func (f *fixture) count(t *testing.T) int {
	t.Helper()
	page, err := f.PG.ListSessions(context.Background(), store.SessionQuery{Principal: principal})
	if err != nil {
		t.Fatal(err)
	}
	return len(page.Items)
}

func review58() startreq.StartRequest {
	r := request(followup.Key("uid-1", 58, "head-1", agent.CauseChangesRequested, "d-9"))
	r.TriggerType, r.PullRequest, r.Cause, r.Inputs = startreq.TriggerFollowUp, 58, agent.CauseChangesRequested, nil
	r.Review = &startreq.Review{Reviewer: "bob", Body: "event text"}
	return r
}

func TestReviewStartsARound(t *testing.T) {
	ok := forgeapi.Status{OK: true}
	for name, c := range map[string]struct {
		edit func(*fixture, *fakeForge)
		rows int
		body string
		skip agent.SkipReason
	}{
		"text of the forge": {func(_ *fixture, g *fakeForge) {
			g.review = forgeapi.ReviewInfoReply{Status: ok, Body: "forge text", Comments: []forgeapi.ReviewComment{{Path: "a.go", Line: 3, Body: "why"}}}
		}, 2, "forge text", ""},
		"review gone":   {func(_ *fixture, g *fakeForge) { g.review.Code = forgeapi.CodeNotFound }, 2, "event text", ""},
		"no permission": {func(_ *fixture, g *fakeForge) { g.permission.Permission = "read" }, 2, "", agent.SkipNotPermitted},
		"no cause":      {func(f *fixture, _ *fakeForge) { f.causes(agent.CauseBuildFailed) }, 1, "", ""},
		"other head":    {func(_ *fixture, g *fakeForge) { g.pull.HeadSHA = "head-9" }, 1, "", ""},
		"closed":        {func(_ *fixture, g *fakeForge) { g.pull.State = "closed" }, 1, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			f, forge, first, rec := followFixture(t)
			rec.Round = 0
			if err := f.PG.SetPullRequest(context.Background(), first.ID, rec); err != nil {
				t.Fatal(err)
			}
			f.causes(agent.CauseChangesRequested)
			forge.pull.HeadSHA = "head-1"
			c.edit(f, forge)
			s, msg := f.deliver(t, forge, review58())
			if n := f.count(t); n != c.rows || msg.acks != 1 {
				t.Fatalf("%d rows, message %+v; want %d rows", n, msg, c.rows)
			}
			if c.rows == 1 {
				return
			}
			snap, err := snapshot.Read(s)
			if err != nil || s.SkipReason != c.skip || snap.Cause != agent.CauseChangesRequested {
				t.Errorf("%s, %s, %v", s.State, s.SkipReason, err)
			}
			if c.body != "" && (snap.Event == nil || snap.Event.Review.Body != c.body || snap.PullRequest.Round != 1) {
				t.Errorf("event = %+v", snap.Event)
			}
		})
	}
}

// TestReviewStartsNoRowAndNoRead checks the rows of a review that starts no run and
// writes no row, and the forge calls that each of them makes.
func TestReviewStartsNoRowAndNoRead(t *testing.T) {
	t.Run("no record of the pull request", func(t *testing.T) {
		f, forge, first, rec := followFixture(t)
		if err := f.PG.SetPullRequest(context.Background(), first.ID, rec); err != nil {
			t.Fatal(err)
		}
		f.causes(agent.CauseChangesRequested)
		r := review58()
		r.PullRequest = 59
		_, msg := f.deliver(t, forge, r)
		if n := f.count(t); n != 1 || msg.acks != 1 || forge.reviews != 0 {
			t.Errorf("%d rows, %d acks, %d review calls; want 1 row, 1 ack, and no call", n, msg.acks, forge.reviews)
		}
	})

	t.Run("forge unreachable", func(t *testing.T) {
		f, forge, first, rec := followFixture(t)
		rec.Round = 0
		if err := f.PG.SetPullRequest(context.Background(), first.ID, rec); err != nil {
			t.Fatal(err)
		}
		f.causes(agent.CauseChangesRequested)
		forge.pull.HeadSHA = "head-1"
		forge.reviewErr = errors.New("forge_unreachable")
		_, msg := f.deliver(t, forge, review58())
		if n := f.count(t); n != 1 || msg.acks != 0 || msg.nak == 0 {
			t.Errorf("%d rows, %d acks, nak %v; want 1 row and a retry", n, msg.acks, msg.nak)
		}
	})

	t.Run("busy pull request", func(t *testing.T) {
		f, forge, first, rec := followRunningFixture(t)
		rec.Round = 0
		if err := f.PG.SetPullRequest(context.Background(), first.ID, rec); err != nil {
			t.Fatal(err)
		}
		f.causes(agent.CauseChangesRequested)
		forge.pull.HeadSHA = "head-1"
		forge.review = forgeapi.ReviewInfoReply{Status: forgeapi.Status{OK: true}, Body: "forge text"}
		s, msg := f.deliver(t, forge, review58())
		if n := f.count(t); n != 2 || msg.acks != 1 || s.SkipReason != agent.SkipPullRequestBusy {
			t.Errorf("%d rows, %d acks, skip %s; want 2 rows and pull_request_busy", n, msg.acks, s.SkipReason)
		}
	})

	t.Run("a second review at the same head", func(t *testing.T) {
		f, forge, first, rec := followFixture(t)
		rec.Round = 0
		if err := f.PG.SetPullRequest(context.Background(), first.ID, rec); err != nil {
			t.Fatal(err)
		}
		f.causes(agent.CauseChangesRequested)
		forge.pull.HeadSHA = "head-1"
		forge.review = forgeapi.ReviewInfoReply{Status: forgeapi.Status{OK: true}, Body: "forge text"}
		s, _ := f.deliver(t, forge, review58())
		f.end(t, s)
		second := review58()
		second.TriggerKey = followup.Key("uid-1", 58, "head-1", agent.CauseChangesRequested, "d-10")
		s2, msg := f.deliver(t, forge, second)
		snap, err := snapshot.Read(s2)
		if n := f.count(t); n != 3 || msg.acks != 1 || err != nil || snap.PullRequest == nil || snap.PullRequest.Round != 2 {
			t.Errorf("%d rows, %d acks, round %+v, %v; want 3 rows and round 2", n, msg.acks, snap.PullRequest, err)
		}
	})
}

// TestReviewReaderIsRefused checks that a reader of the repository starts no run, and
// that the forge is not asked for the text of the review.
func TestReviewReaderIsRefused(t *testing.T) {
	f, forge, first, rec := followFixture(t)
	rec.Round = 0
	if err := f.PG.SetPullRequest(context.Background(), first.ID, rec); err != nil {
		t.Fatal(err)
	}
	f.causes(agent.CauseChangesRequested)
	forge.pull.HeadSHA = "head-1"
	forge.permission.Permission = "read"
	s, msg := f.deliver(t, forge, review58())
	if s.SkipReason != agent.SkipNotPermitted || msg.acks != 1 {
		t.Fatalf("skip %s, %d acks; want not_permitted", s.SkipReason, msg.acks)
	}
	if forge.reviews != 0 {
		t.Fatalf("the forge was asked for the review text %d times", forge.reviews)
	}
}

// followRunningFixture is followFixture with the first run still running, so the
// pull request is busy.
func followRunningFixture(t *testing.T) (*fixture, *fakeForge, agent.Session, agent.PullRequest) {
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
	forge := maintainerForge()
	forge.pull.HeadSHA, forge.pull.HeadRef, forge.pull.BaseRef, forge.pull.TargetSHA, forge.pull.Fork = "head-2", rec.Branch, "main", "target-now", false
	f.now = f.now.Add(time.Minute)
	return f, forge, first, rec
}
