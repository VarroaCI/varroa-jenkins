package starts

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/followup"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
)

// automaticRequest is a follow-up that no person asked, for pull request 58 with the cause
// build_failed.
func automaticRequest(key string) startreq.StartRequest {
	r := request(key)
	r.TriggerType, r.PullRequest, r.Cause, r.Inputs = startreq.TriggerFollowUp, 58, agent.CauseBuildFailed, nil
	return r
}

// autoFacts reads the facts of an automatic follow-up of pull request number, as the
// caller reads them before the lock. The head of the new run is head-2.
func (f *fixture) autoFacts(t *testing.T, number int) Facts {
	t.Helper()
	row, err := f.PG.PullRequestRow(context.Background(), principal, number)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	return Facts{Cause: agent.CauseBuildFailed, PullRequest: number, FollowUp: &FollowUp{
		Row: row, State: "open", Head: "head-2", Base: "main", Target: "target-now", Automatic: true,
	}}
}

// automatic reads the facts of the automatic follow-up of the branch and starts it at
// head. ok is false when the reads stop it, and then no run and no row exist.
func (f *fixture) automatic(t *testing.T, forge ForgeRelay, branch, head string) (agent.Session, Outcome, bool) {
	t.Helper()
	ctx, task := context.Background(), &f.cache.in.Tasks[0]
	row, err := f.PG.PullRequestRowOfBranch(ctx, principal, branch)
	if err != nil {
		t.Fatal(err)
	}
	facts, ok, err := FollowUps{Cache: f.cache, Records: f.PG, Forge: forge, Cluster: "core"}.AutomaticFacts(ctx, task, "tenant-uid", row, agent.CauseBuildFailed)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return agent.Session{}, Dropped, false
	}
	r := request(followup.Key(task.UID, 58, head, agent.CauseBuildFailed, ""))
	r.TriggerType, r.PullRequest, r.Cause, r.Inputs = startreq.TriggerFollowUp, 58, agent.CauseBuildFailed, nil
	s, out, err := f.Create(ctx, r, facts)
	if err != nil {
		t.Fatal(err)
	}
	return s, out, true
}

// setRound sets the round of the newest record of pull request 58 and returns the record.
func (f *fixture) setRound(t *testing.T, round int) agent.PullRequest {
	t.Helper()
	row, err := f.PG.PullRequestRow(context.Background(), principal, 58)
	if err != nil {
		t.Fatal(err)
	}
	rec := row.Record
	rec.Round = round
	if err := f.PG.SetPullRequest(context.Background(), row.ID, rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

// TestBuildFailedRounds starts up to three automatic rounds at the recorded head. Each
// event starts one round, a repeat of the event starts none, and a person starts the
// count again.
func TestBuildFailedRounds(t *testing.T) {
	ctx := context.Background()
	f, forge, first, rec := followFixture(t)
	if _, _, ok := f.automatic(t, forge, rec.Branch, "head-1"); ok {
		t.Fatal("a task with no block started a follow-up")
	}
	f.cache.in.Tasks[0].Spec.Outputs.PullRequest.FollowUps = &v1alpha1.AgentTaskFollowUps{Causes: []string{agent.CauseBuildFailed}}
	rec.Round = 0
	if err := f.PG.SetPullRequest(ctx, first.ID, rec); err != nil {
		t.Fatal(err)
	}
	if _, out, _ := f.automatic(t, forge, rec.Branch, "head-1"); out != Dropped {
		t.Errorf("a head that is not the recorded head = %s, want dropped", out)
	}
	head := "head-1"
	for round := 1; round <= followup.MaxRounds; round++ {
		forge.pull.HeadSHA = head
		f.now = f.now.Add(time.Minute)
		s, out, _ := f.automatic(t, forge, rec.Branch, head)
		snap, err := snapshot.Read(s)
		if err != nil || out != Created || snap.PullRequest.Round != round || s.Trigger != "follow_up" {
			t.Fatalf("round %d = %s, record %+v, %v", round, out, snap.PullRequest, err)
		}
		if _, out, _ := f.automatic(t, forge, rec.Branch, head); out != Dropped {
			t.Errorf("round %d: the same event = %s, want dropped", round, out)
		}
		now := *snap.PullRequest
		head = fmt.Sprintf("push-%d", round)
		now.Head = head
		if err := f.PG.SetPullRequest(ctx, s.ID, now); err != nil {
			t.Fatal(err)
		}
		f.end(t, s)
	}
	forge.pull.HeadSHA = head
	f.now = f.now.Add(time.Minute)
	s, out, _ := f.automatic(t, forge, rec.Branch, head)
	if out != Skipped || s.SkipReason != agent.SkipFollowUpLimit {
		t.Fatalf("the fourth event = %s %s", out, s.SkipReason)
	}
	row, err := f.PG.PullRequestRow(ctx, principal, 58)
	if err != nil || row.Record.Round != 3 {
		t.Fatalf("record = %+v, %v", row, err)
	}
	if waits, err := f.PG.WaitsForPerson(ctx, principal, 58, row); err != nil || !waits {
		t.Errorf("waits = %t, %v", waits, err)
	}
	f.now = f.now.Add(time.Minute)
	person, _ := f.deliver(t, forge, comment58(t))
	snap, err := snapshot.Read(person)
	if err != nil || person.State != agent.StateRunning || snap.PullRequest.Round != 0 {
		t.Errorf("a person = %s %s, %+v, %v", person.State, person.SkipReason, snap.PullRequest, err)
	}
	row, err = f.PG.PullRequestRow(ctx, principal, 58)
	if err != nil {
		t.Fatal(err)
	}
	if waits, err := f.PG.WaitsForPerson(ctx, principal, 58, row); err != nil || waits {
		t.Errorf("after the person: waits = %t, %v", waits, err)
	}
}

// TestAutomaticFactsStops checks that the reads before the lock stop an automatic
// follow-up of a closed pull request and of a head that is not the recorded head. A
// stop writes no row.
func TestAutomaticFactsStops(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name string
		edit func(forge *fakeForge)
	}{
		{"a closed pull request", func(forge *fakeForge) { forge.pull.State = "closed" }},
		{"a head that is not the recorded head", func(forge *fakeForge) { forge.pull.HeadSHA = "head-9" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, forge, _, rec := followFixture(t)
			f.cache.in.Tasks[0].Spec.Outputs.PullRequest.FollowUps = &v1alpha1.AgentTaskFollowUps{Causes: []string{agent.CauseBuildFailed}}
			c.edit(forge)
			before := f.rowCount(t)
			row, err := f.PG.PullRequestRowOfBranch(ctx, principal, rec.Branch)
			if err != nil {
				t.Fatal(err)
			}
			_, ok, err := FollowUps{Cache: f.cache, Records: f.PG, Forge: forge, Cluster: "core"}.AutomaticFacts(ctx, &f.cache.in.Tasks[0], "tenant-uid", row, agent.CauseBuildFailed)
			if err != nil || ok {
				t.Fatalf("ok = %t, %v; want the read to stop", ok, err)
			}
			if f.rowCount(t) != before {
				t.Errorf("rows = %d, want %d: a stop writes no row", f.rowCount(t), before)
			}
		})
	}
}
