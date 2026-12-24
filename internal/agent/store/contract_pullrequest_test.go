package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
)

// testSetPullRequest writes the record of the pull request of a run in each state of
// its life. The record reaches the column, the context key, and the address. The other
// keys of the report stay.
func testSetPullRequest(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()

	running := addRun(t, s, agent.StateRunning, clock.Now())
	completed := addRun(t, s, agent.StateRunning, clock.Now())
	endRun(t, s, completed)
	cancelled := addRun(t, s, agent.StateRunning, clock.Now())
	endRun(t, s, cancelled)
	for _, id := range []uuid.UUID{running, completed, cancelled} {
		if err := s.SetTaskContext(ctx, id, []string{agent.CtxReport, "summary"}, "kept"); err != nil {
			t.Fatal(err)
		}
	}

	for _, id := range []uuid.UUID{running, completed, cancelled} {
		rec := agent.PullRequest{
			Repository: "ns/repo", Number: 58, URL: "https://forge.example/ns/repo/pulls/58",
			Branch: "varroa/task-a", Base: "main", OpenedBy: id.String(), Head: "abc123", Round: 0,
		}
		if err := s.SetPullRequest(ctx, id, rec); err != nil {
			t.Fatalf("SetPullRequest of %s: %v", id, err)
		}
		sess := getRun(t, s, id)
		if sess.PullRequest == nil || *sess.PullRequest != 58 {
			t.Fatalf("run %s: column = %v, want 58", id, sess.PullRequest)
		}
		if sess.Context[agent.CtxPullRequest] == nil {
			t.Fatalf("run %s: context pull_request is missing", id)
		}
		report, ok := sess.Context[agent.CtxReport].(map[string]any)
		if !ok {
			t.Fatalf("run %s: report = %#v", id, sess.Context[agent.CtxReport])
		}
		if report[agent.ReportPullRequestURL] != rec.URL || report["summary"] != "kept" {
			t.Fatalf("run %s: report = %#v", id, report)
		}
	}

	if err := s.SetPullRequest(ctx, uuid.New(), agent.PullRequest{Number: 1}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown id: err = %v, want ErrNotFound", err)
	}
}

// testListSessionsPullRequest filters the runs of one pull request. The filter keeps
// skipped rows of that number, and it pages newest first.
func testListSessionsPullRequest(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()
	base := clock.Now()
	at := func(n int) time.Time { return base.Add(time.Duration(n) * time.Second) }
	number := func(n int) *int { return &n }

	first := addRun(t, s, agent.StateRunning, at(1))
	endRun(t, s, first)
	if err := s.SetPullRequest(ctx, first, agent.PullRequest{Repository: "ns/repo", Number: 58, OpenedBy: first.String(), Base: "main"}); err != nil {
		t.Fatal(err)
	}
	second := addRun(t, s, agent.StateRunning, at(2))
	if err := s.SetPullRequest(ctx, second, agent.PullRequest{Repository: "ns/repo", Number: 58, OpenedBy: second.String(), Base: "main"}); err != nil {
		t.Fatal(err)
	}
	third := addRun(t, s, agent.StateRunning, at(3))
	if err := s.SetPullRequest(ctx, third, agent.PullRequest{Repository: "ns/repo", Number: 61, OpenedBy: third.String(), Base: "main"}); err != nil {
		t.Fatal(err)
	}
	addRun(t, s, agent.StateRunning, at(4))

	skipped := agent.Session{
		Kind: agent.KindAgentTask, Principal: "agent:ns-a/tenant-a/tasks/review", Tenant: "tenant-a", Cluster: "core",
		Trigger: "manual", KeySource: agent.KeySourceTenant, DataSharing: agent.DataMetadata, State: agent.StateSkipped,
		SkipReason: agent.SkipFollowUpLimit, StartedAt: at(5), PullRequest: number(58),
	}
	if _, _, err := s.CreateSession(ctx, skipped, nil); err != nil {
		t.Fatal(err)
	}

	// Three runs hold number 58: the skipped one is newest, then second, then first.
	want := make([]uuid.UUID, 0, 3)
	page, err := s.ListSessions(ctx, SessionQuery{Principal: "agent:ns-a/tenant-a/tasks/review", PullRequest: number(58), Limit: 2})
	if err != nil {
		t.Fatalf("ListSessions page 1: %v", err)
	}
	if len(page.Items) != 2 || page.NextCursor == "" {
		t.Fatalf("page 1 = %d items, cursor %q; want 2 items and a cursor", len(page.Items), page.NextCursor)
	}
	if page.Items[0].State != agent.StateSkipped || page.Items[0].SkipReason != agent.SkipFollowUpLimit {
		t.Fatalf("page 1 first = %+v, want the skipped run", page.Items[0])
	}
	want = append(want, page.Items[0].ID, page.Items[1].ID)
	page2, err := s.ListSessions(ctx, SessionQuery{Principal: "agent:ns-a/tenant-a/tasks/review", PullRequest: number(58), Limit: 2, Cursor: page.NextCursor})
	if err != nil {
		t.Fatalf("ListSessions page 2: %v", err)
	}
	if len(page2.Items) != 1 || page2.NextCursor != "" {
		t.Fatalf("page 2 = %d items, cursor %q; want 1 item and no cursor", len(page2.Items), page2.NextCursor)
	}
	want = append(want, page2.Items[0].ID)
	if page2.Items[0].ID != first {
		t.Fatalf("last run = %s, want the first run %s", page2.Items[0].ID, first)
	}
	seen := map[uuid.UUID]bool{}
	for _, id := range want {
		if seen[id] {
			t.Fatalf("run %s is on two pages", id)
		}
		seen[id] = true
	}
	if seen[third] {
		t.Fatalf("the run of number 61 is in the filter of 58")
	}
	if len(want) != 3 || want[1] != second {
		t.Fatalf("order = %v, want 3 runs with the second run second", want)
	}
}
