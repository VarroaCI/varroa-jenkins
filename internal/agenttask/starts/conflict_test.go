package starts

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

// conflictCheck returns the check of pull request 58 against the target target.
func conflictCheck(t *testing.T, target string) []byte {
	t.Helper()
	raw, err := json.Marshal(startreq.ConflictCheck{Namespace: "ns-a", Name: "review", Tenant: "tenant-a", TenantUID: "tenant-uid", TaskUID: "uid-1", PullRequest: 58, Target: target})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// handleConflict runs one check through the handler and returns the message answer.
func handleConflict(f *fixture, forge *fakeForge, raw []byte) *fakeMsg {
	var msg fakeMsg
	ConflictHandler{Creator: f.Creator, FollowUps: FollowUps{Cache: f.cache, Records: f.PG, Forge: forge, Cluster: "core"}, Merge: forge, Logger: quiet}.Handle(context.Background(), &msg, raw)
	return &msg
}

func TestConflictCheck(t *testing.T) {
	ok := forgeapi.Status{OK: true}
	for name, c := range map[string]struct {
		edit   func(*fixture, *fakeForge)
		rows   int
		merges int
		acks   int
	}{
		"conflict":     {func(*fixture, *fakeForge) {}, 2, 1, 1},
		"clean":        {func(_ *fixture, g *fakeForge) { g.merge.Result = forgeapi.MergeClean }, 1, 1, 1},
		"newer target": {func(_ *fixture, g *fakeForge) { g.pull.TargetSHA = "target-2" }, 1, 0, 1},
		"other base":   {func(_ *fixture, g *fakeForge) { g.pull.BaseRef = "release" }, 1, 0, 1},
		"other head":   {func(_ *fixture, g *fakeForge) { g.pull.HeadSHA = "head-9" }, 1, 0, 1},
		"no cause":     {func(f *fixture, _ *fakeForge) { f.causes(agent.CauseBuildFailed) }, 1, 0, 1},
		"too large": {func(_ *fixture, g *fakeForge) {
			g.merge = forgeapi.MergeCheckReply{Status: forgeapi.Status{Code: forgeapi.CodeRepositoryTooLarge}}
		}, 1, 1, 1},
		"fault": {func(_ *fixture, g *fakeForge) {
			g.merge = forgeapi.MergeCheckReply{Status: forgeapi.Status{Code: forgeapi.CodeForgeUnreachable}}
		}, 1, 1, 0},
		"a closed pull request": {func(_ *fixture, g *fakeForge) { g.pull.State = "closed" }, 1, 0, 1},
		"another task UID":      {func(f *fixture, _ *fakeForge) { f.cache.in.Tasks[0].UID = "uid-2" }, 1, 0, 1},
	} {
		f, forge, first, rec := followFixture(t)
		rec.Round = 0
		if err := f.PG.SetPullRequest(context.Background(), first.ID, rec); err != nil {
			t.Fatal(err)
		}
		f.causes(agent.CauseConflict)
		forge.pull.HeadSHA, forge.merge = "head-1", forgeapi.MergeCheckReply{Status: ok, Result: forgeapi.MergeConflict}
		c.edit(f, forge)
		msg := handleConflict(f, forge, conflictCheck(t, "target-now"))
		if n := f.count(t); n != c.rows || forge.merges != c.merges || msg.acks != c.acks {
			t.Errorf("%s: %d rows, %d checks, message %+v; want %d rows, %d checks, %d acks", name, n, forge.merges, *msg, c.rows, c.merges, c.acks)
		}
	}

	// A burst of pushes: only the check of the newest target head makes a merge check.
	f, forge, first, rec := followFixture(t)
	rec.Round = 0
	if err := f.PG.SetPullRequest(context.Background(), first.ID, rec); err != nil {
		t.Fatal(err)
	}
	f.causes(agent.CauseConflict)
	forge.pull.HeadSHA, forge.merge = "head-1", forgeapi.MergeCheckReply{Status: ok, Result: forgeapi.MergeConflict}
	for _, target := range []string{"target-old", "target-older", "target-now"} {
		if msg := handleConflict(f, forge, conflictCheck(t, target)); msg.acks != 1 {
			t.Errorf("a check of %s: message %+v, want one acknowledgement", target, *msg)
		}
	}
	if forge.merges != 1 || f.count(t) != 2 {
		t.Errorf("a burst: %d merge checks and %d rows; want 1 and 2", forge.merges, f.count(t))
	}

	// A busy pull request skips the round with pull_request_busy.
	f, forge, first, rec = followRunningFixture(t)
	rec.Round = 0
	if err := f.PG.SetPullRequest(context.Background(), first.ID, rec); err != nil {
		t.Fatal(err)
	}
	f.causes(agent.CauseConflict)
	forge.pull.HeadSHA, forge.merge = "head-1", forgeapi.MergeCheckReply{Status: ok, Result: forgeapi.MergeConflict}
	msg := handleConflict(f, forge, conflictCheck(t, "target-now"))
	if n := f.count(t); n != 2 || msg.acks != 1 {
		t.Errorf("a busy pull request: %d rows, message %+v; want 2 rows and one acknowledgement", n, *msg)
	}

	// The pull request of the conflict is the one that the records name.
	f, _, first, rec = followFixture(t)
	got, err := f.PG.PullRequestsOfBase(context.Background(), principal, "uid-1", "tenant-uid", "main")
	if err != nil || len(got) != 1 || got[0].Number != 58 || got[0].OpenedBy != first.ID.String() || got[0].Head != rec.Head {
		t.Errorf("pull requests of main = %+v, %v", got, err)
	}
	if got, err := f.PG.PullRequestsOfBase(context.Background(), principal, "uid-1", "tenant-uid", "release"); err != nil || len(got) != 0 {
		t.Errorf("pull requests of release = %+v, %v", got, err)
	}
}
