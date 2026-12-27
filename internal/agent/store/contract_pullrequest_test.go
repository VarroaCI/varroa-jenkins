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

// testPullRequestRow reads the newest row of a pull request that holds a record. A
// skipped row and a row with no record do not answer.
func testPullRequestRow(t *testing.T, f factory) {
	ctx, clock := context.Background(), newTestClock()
	s := f(t, Options{Now: clock.Now})
	if _, err := s.PullRequestRow(ctx, taskPrincipal, 58); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no row = %v, want ErrNotFound", err)
	}
	started := clock.Now()
	first := addRun(t, s, agent.StateRunning, started)
	if err := s.SetPullRequest(ctx, first, agent.PullRequest{Number: 58, Head: "h1", OpenedBy: first.String()}); err != nil {
		t.Fatal(err)
	}
	row, err := s.PullRequestRow(ctx, taskPrincipal, 58)
	if err != nil || row.ID != first || !row.Active() || row.Record.Head != "h1" {
		t.Errorf("row = %+v, %v", row, err)
	}
	if !row.StartedAt.Equal(started) {
		t.Errorf("row started at %s, want %s", row.StartedAt, started)
	}
	if _, err := s.PullRequestRow(ctx, taskPrincipal, 59); !errors.Is(err, ErrNotFound) {
		t.Errorf("another number = %v, want ErrNotFound", err)
	}
	if _, err := s.PullRequestRow(ctx, "agent:ns-a/tenant-a/tasks/other", 58); !errors.Is(err, ErrNotFound) {
		t.Errorf("another task = %v, want ErrNotFound", err)
	}

	// A newer skipped row of the number holds no record, and the answer does not change.
	later := clock.Now().Add(time.Second)
	skipped := agent.Session{
		Kind: agent.KindAgentTask, Principal: taskPrincipal, Tenant: "tenant-a", Cluster: "core",
		Trigger: "manual", KeySource: agent.KeySourceTenant, DataSharing: agent.DataMetadata, State: agent.StateSkipped,
		SkipReason: agent.SkipNotOwnPullRequest, StartedAt: later, PullRequest: &[]int{58}[0],
	}
	if _, _, err := s.CreateSession(ctx, skipped, nil); err != nil {
		t.Fatal(err)
	}
	// A newer running row of the number holds no record either.
	running := agent.Session{
		Kind: agent.KindAgentTask, Principal: taskPrincipal, Tenant: "tenant-a", Cluster: "core",
		Trigger: "manual", KeySource: agent.KeySourceTenant, DataSharing: agent.DataMetadata, State: agent.StateRunning,
		StartedAt: later.Add(time.Second), PullRequest: &[]int{58}[0],
	}
	if _, _, err := s.CreateSession(ctx, running, nil); err != nil {
		t.Fatal(err)
	}
	row, err = s.PullRequestRow(ctx, taskPrincipal, 58)
	if err != nil || row.ID != first || row.Record.Head != "h1" {
		t.Errorf("after the newer rows: row = %+v, %v; want the first run", row, err)
	}
}

// testUpdateConflict turns an update of a running task that git cannot merge into a
// run with a sandbox. A cancel that waits for the push ends the run as cancelled.
func testUpdateConflict(t *testing.T, f factory) {
	ctx, clock := context.Background(), newTestClock()
	s := f(t, Options{Now: clock.Now})
	run := addRun(t, s, agent.StateRunning, clock.Now())
	if ok, err := s.BeginPush(ctx, run); err != nil || !ok {
		t.Fatalf("begin = %t, %v", ok, err)
	}
	if out, err := s.UpdateConflict(ctx, run, clock.Now()); err != nil || out != TaskConflict {
		t.Fatalf("outcome = %s, %v", out, err)
	}
	sess, err := s.GetSession(ctx, run)
	if err != nil || sess.Context[agent.CtxCause] != agent.CauseConflict || sess.TaskReport().Pushing {
		t.Errorf("context = %v, %v", sess.Context, err)
	}
	if out, err := s.CancelTaskRun(ctx, run, "ann", clock.Now()); err != nil || out != TaskCancelled {
		t.Errorf("a cancel after the conflict = %s, %v; want cancelled", out, err)
	}
	if out, err := s.UpdateConflict(ctx, run, clock.Now()); err != nil || out != TaskNotRunning {
		t.Errorf("an ended run = %s, %v", out, err)
	}
	clock.Advance(time.Minute)
	other := addRun(t, s, agent.StateRunning, clock.Now())
	if _, err := s.BeginPush(ctx, other); err != nil {
		t.Fatal(err)
	}
	if out, err := s.CancelTaskRun(ctx, other, "ann", clock.Now()); err != nil || out != TaskCancelDeferred {
		t.Fatalf("a cancel during the push = %s, %v", out, err)
	}
	if out, err := s.UpdateConflict(ctx, other, clock.Now()); err != nil || out != TaskCancelled {
		t.Errorf("a waiting cancel = %s, %v; want cancelled", out, err)
	}
}

// testWaitsForPerson reports whether the round limit stopped an automatic follow-up
// after the record row. A newer run that holds the record ends the wait.
func testWaitsForPerson(t *testing.T, f factory) {
	ctx, clock := context.Background(), newTestClock()
	s := f(t, Options{Now: clock.Now})
	base := clock.Now()
	at := func(d time.Duration) time.Time { return base.Add(d) }
	skip := func(reason agent.SkipReason, when time.Time, number int) {
		t.Helper()
		sess := agent.Session{
			Kind: agent.KindAgentTask, Principal: taskPrincipal, Tenant: "tenant-a", Cluster: "core",
			Trigger: "manual", KeySource: agent.KeySourceTenant, DataSharing: agent.DataMetadata, State: agent.StateSkipped,
			SkipReason: reason, StartedAt: when, PullRequest: &number,
		}
		if _, _, err := s.CreateSession(ctx, sess, nil); err != nil {
			t.Fatal(err)
		}
	}
	waits := func(row PullRequestRow, number int) bool {
		t.Helper()
		got, err := s.WaitsForPerson(ctx, taskPrincipal, number, row)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	if waits(PullRequestRow{}, 58) {
		t.Fatal("no row: the wait is true")
	}
	first := addRun(t, s, agent.StateRunning, at(0))
	if err := s.SetPullRequest(ctx, first, agent.PullRequest{Number: 58, Head: "h1", OpenedBy: first.String()}); err != nil {
		t.Fatal(err)
	}
	endRun(t, s, first)
	row, err := s.PullRequestRow(ctx, taskPrincipal, 58)
	if err != nil {
		t.Fatal(err)
	}

	skip(agent.SkipFollowUpLimit, at(time.Second), 58)
	if !waits(row, 58) {
		t.Error("a skipped row of the limit after the record: the wait is false")
	}
	if waits(row, 59) {
		t.Error("another number: the wait is true")
	}

	// Sixty newer rows of another reason do not hide the row of the limit.
	for i := range 60 {
		skip(agent.SkipNotPermitted, at(time.Duration(2+i)*time.Second), 58)
	}
	if !waits(row, 58) {
		t.Error("sixty newer skipped rows: the wait is false")
	}

	// A newer run that holds the record ends the wait.
	second := addRun(t, s, agent.StateRunning, at(time.Hour))
	if err := s.SetPullRequest(ctx, second, agent.PullRequest{Number: 58, Head: "h2", OpenedBy: second.String()}); err != nil {
		t.Fatal(err)
	}
	row, err = s.PullRequestRow(ctx, taskPrincipal, 58)
	if err != nil || row.ID != second {
		t.Fatalf("row = %+v, %v; want the second run", row, err)
	}
	if waits(row, 58) {
		t.Error("a newer run holds the record: the wait is true")
	}
}

func testPullRequestsOfBase(t *testing.T, f factory) {
	ctx, clock := context.Background(), newTestClock()
	s := f(t, Options{Now: clock.Now})
	add := func(number int, base, taskUID string) {
		sess := agent.Session{
			Kind: agent.KindAgentTask, Principal: taskPrincipal, Tenant: "tenant-a", Cluster: "core", Trigger: "manual",
			KeySource: agent.KeySourceTenant, DataSharing: agent.DataMetadata, State: agent.StateCompleted, StartedAt: clock.Now(),
			Context: map[string]any{"task": map[string]any{"uid": taskUID}, "tenantUID": "tenant-uid"},
		}
		out, _, err := s.CreateSession(ctx, sess, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetPullRequest(ctx, out.ID, agent.PullRequest{Number: number, Base: base}); err != nil {
			t.Fatal(err)
		}
		clock.Advance(time.Second)
	}
	add(1, "main", "uid-1")
	add(2, "release", "uid-1")
	add(3, "main", "uid-old")
	add(4, "main", "uid-1")
	// The newest record of pull request 4 has another base.
	add(4, "release", "uid-1")
	for n := 10; n < 35; n++ {
		add(n, "main", "uid-1")
	}
	got, err := s.PullRequestsOfBase(ctx, taskPrincipal, "uid-1", "tenant-uid", "main")
	if err != nil || len(got) != 20 || got[0].Number != 34 || got[19].Number != 15 {
		t.Errorf("main = %+v, %v", got, err)
	}
	got, err = s.PullRequestsOfBase(ctx, taskPrincipal, "uid-1", "tenant-uid", "release")
	if err != nil || len(got) != 2 || got[0].Number != 4 || got[1].Number != 2 {
		t.Errorf("release = %+v, %v", got, err)
	}
	got, err = s.PullRequestsOfBase(ctx, taskPrincipal, "uid-old", "tenant-new", "main")
	if err != nil || len(got) != 0 {
		t.Errorf("another Tenant object = %+v, %v", got, err)
	}
}
