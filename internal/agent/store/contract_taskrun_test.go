package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
)

// addRun stores one agent task run. A run starts with no lease.
func addRun(t *testing.T, s Store, state agent.SessionState, at time.Time) uuid.UUID {
	t.Helper()
	sess := agent.Session{
		Kind: agent.KindAgentTask, Principal: "agent:ns-a/tenant-a/tasks/review", Tenant: "tenant-a", Cluster: "core",
		Trigger: "manual", KeySource: agent.KeySourceTenant, DataSharing: agent.DataMetadata, State: state,
		StartedAt: at, Context: map[string]any{"deadline": "later"},
	}
	if state == agent.StateSkipped {
		sess.SkipReason = agent.SkipConcurrency
	}
	out, _, err := s.CreateSession(context.Background(), sess, nil)
	if err != nil {
		t.Fatal(err)
	}
	return out.ID
}

func getRun(t *testing.T, s Store, id uuid.UUID) agent.Session {
	t.Helper()
	out, err := s.GetSession(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func endRun(t *testing.T, s Store, id uuid.UUID) {
	t.Helper()
	if _, err := s.EndSession(context.Background(), id, EndInput{
		From: []agent.SessionState{agent.StateRunning}, State: agent.StateCancelled, Events: []agent.EventInput{doneEnd(agent.StateCancelled)},
	}); err != nil {
		t.Fatal(err)
	}
}

// eventTexts returns "<type> <payload>" of each event of a run, with the payload
// keys in order.
func eventTexts(t *testing.T, s Store, id uuid.UUID) []string {
	t.Helper()
	evs, err := s.Events(context.Background(), id, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(evs))
	for _, e := range evs {
		var v any
		if err := json.Unmarshal(e.Payload, &v); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(v)
		out = append(out, string(e.Type)+" "+string(raw))
	}
	return out
}

func testTaskReport(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()
	id := addRun(t, s, agent.StateRunning, clock.Now())
	at := clock.Now().Add(time.Second)
	if err := s.Report(ctx, id, at); err != nil {
		t.Fatal(err)
	}
	if got := getRun(t, s, id); got.ReportedAt == nil || !got.ReportedAt.Equal(at) || got.ExitCode != nil {
		t.Fatalf("after a report = %+v", got)
	}
	exit := at.Add(time.Second)
	if set, err := s.SetExitCode(ctx, id, 3, exit); err != nil || !set {
		t.Fatalf("SetExitCode = %t, %v", set, err)
	}
	if set, err := s.SetExitCode(ctx, id, 0, exit.Add(time.Second)); err != nil || set {
		t.Fatalf("second SetExitCode = %t, %v; want false", set, err)
	}
	// A report after the exit does not move the time that bounds the finish.
	if err := s.Report(ctx, id, exit.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := getRun(t, s, id); got.ExitCode == nil || *got.ExitCode != 3 || !got.ReportedAt.Equal(exit) {
		t.Fatalf("after the exit = %+v", got)
	}

	ended := addRun(t, s, agent.StateRunning, clock.Now())
	endRun(t, s, ended)
	if err := s.Report(ctx, ended, at); !errors.Is(err, ErrConflict) {
		t.Errorf("Report of an ended run = %v, want ErrConflict", err)
	}
	if set, err := s.SetExitCode(ctx, ended, 0, at); err != nil || set {
		t.Errorf("SetExitCode of an ended run = %t, %v", set, err)
	}
	if err := s.Report(ctx, uuid.New(), at); !errors.Is(err, ErrNotFound) {
		t.Errorf("Report of an unknown run = %v, want ErrNotFound", err)
	}
	if err := s.Report(ctx, startRunning(t, s).ID, at); !errors.Is(err, ErrNotFound) {
		t.Errorf("Report of an assistant session = %v, want ErrNotFound", err)
	}
}

func testTaskOutput(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()
	id := addRun(t, s, agent.StateRunning, clock.Now())
	for i, tc := range []struct {
		seq          int64
		text         string
		written, cut bool
	}{
		{1, "12345", true, false},
		{1, "12345", false, false}, // a repeat
		{3, "12345", true, false},  // exactly the limit
		{2, "x", false, false},     // below the last one
		{4, "x", true, true},       // passes the limit
		{4, "x", false, true},
		{5, "x", false, true},
	} {
		written, cut, err := s.AppendOutput(ctx, id, tc.seq, "stdout", tc.text, OutputLimit{Bytes: 10, Chunks: 10})
		if err != nil || written != tc.written || cut != tc.cut {
			t.Errorf("call %d = %t, %t, %v; want %t, %t", i, written, cut, err, tc.written, tc.cut)
		}
	}
	want := []string{
		`output {"chunk":1,"stream":"stdout","text":"12345"}`,
		`output {"chunk":3,"stream":"stdout","text":"12345"}`,
		`output {"chunk":4,"stream":"stdout","text":"` + outputCutText + `"}`,
	}
	if got := eventTexts(t, s, id); !slices.Equal(got, want) {
		t.Errorf("events = %q, want %q", got, want)
	}
	rep := getRun(t, s, id).TaskReport()
	if rep.LastSeq != 4 || rep.OutputBytes != 10 || rep.OutputChunks != 2 || !rep.Cut {
		t.Errorf("report = %+v", rep)
	}
	ended := addRun(t, s, agent.StateRunning, clock.Now())
	endRun(t, s, ended)
	if _, _, err := s.AppendOutput(ctx, ended, 1, "stdout", "x", OutputLimit{Bytes: 10, Chunks: 10}); !errors.Is(err, ErrConflict) {
		t.Errorf("output of an ended run = %v, want ErrConflict", err)
	}
	if got := eventTexts(t, s, ended); len(got) != 1 {
		t.Errorf("events of an ended run = %q, want done alone", got)
	}
}

// testTaskOutputChunks checks the limit on the number of chunks. A repeat does
// not count, and the text stays far below the byte limit.
func testTaskOutputChunks(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()
	id := addRun(t, s, agent.StateRunning, clock.Now())
	for i, tc := range []struct {
		seq          int64
		written, cut bool
	}{
		{1, true, false},
		{1, false, false}, // a repeat
		{5, true, false},  // exactly the limit
		{6, true, true},   // passes the limit
		{6, false, true},
		{7, false, true},
	} {
		written, cut, err := s.AppendOutput(ctx, id, tc.seq, "stdout", "x", OutputLimit{Bytes: 1000, Chunks: 2})
		if err != nil || written != tc.written || cut != tc.cut {
			t.Errorf("call %d = %t, %t, %v; want %t, %t", i, written, cut, err, tc.written, tc.cut)
		}
	}
	want := []string{
		`output {"chunk":1,"stream":"stdout","text":"x"}`,
		`output {"chunk":5,"stream":"stdout","text":"x"}`,
		`output {"chunk":6,"stream":"stdout","text":"` + outputCutText + `"}`,
	}
	if got := eventTexts(t, s, id); !slices.Equal(got, want) {
		t.Errorf("events = %q, want %q", got, want)
	}
	if rep := getRun(t, s, id).TaskReport(); rep.OutputChunks != 2 || rep.OutputBytes != 2 || !rep.Cut {
		t.Errorf("report = %+v", rep)
	}
}

func testTaskContext(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()
	id := addRun(t, s, agent.StateRunning, clock.Now())
	usage := map[string]any{"tokens": 12, "models": []string{"m"}}
	if err := s.SetTaskContext(ctx, id, []string{agent.CtxReport, agent.ReportUsage}, usage); err != nil {
		t.Fatal(err)
	}
	endRun(t, s, id)
	// An ended run takes the write too, because the stop follows the end.
	if err := s.SetTaskContext(ctx, id, []string{agent.CtxReport, agent.ReportStopped}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskContext(ctx, id, []string{"top"}, "v"); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"deadline": "later", "top": "v",
		"report": map[string]any{"stopped": true, "usage": map[string]any{"tokens": float64(12), "models": []any{"m"}}},
	}
	got := getRun(t, s, id)
	if !reflect.DeepEqual(got.Context, want) {
		t.Errorf("context = %v, want %v", got.Context, want)
	}
	// A caller shares no map with the store.
	got.Context["report"].(map[string]any)["stopped"] = false
	if !getRun(t, s, id).TaskReport().Stopped {
		t.Error("a change of a read session changed the store")
	}
	if err := s.SetTaskContext(ctx, id, nil, 1); !errors.Is(err, ErrInvalid) {
		t.Errorf("an empty path = %v, want ErrInvalid", err)
	}
	if err := s.SetTaskContext(ctx, uuid.New(), []string{"a"}, 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown run = %v, want ErrNotFound", err)
	}
}

func testTaskMarkOnce(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()
	id := addRun(t, s, agent.StateRunning, clock.Now())
	ev, err := agent.NewEvent(agent.EventResult, agent.ResultPayload{Result: "ok"})
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []bool{true, false} {
		if first, err := s.MarkOnce(ctx, id, agent.ReportResultSet, ev); err != nil || first != want {
			t.Errorf("call %d = %t, %v; want %t", i, first, err, want)
		}
	}
	if first, err := s.MarkOnce(ctx, id, agent.ReportUsageSet); err != nil || !first {
		t.Errorf("another key = %t, %v; want true", first, err)
	}
	if got := eventTexts(t, s, id); !slices.Equal(got, []string{`result {"result":"ok"}`}) {
		t.Errorf("events = %q, want one result", got)
	}
	ended := addRun(t, s, agent.StateRunning, clock.Now())
	endRun(t, s, ended)
	if _, err := s.MarkOnce(ctx, ended, agent.ReportResultSet, ev); !errors.Is(err, ErrConflict) {
		t.Errorf("a mark of an ended run = %v, want ErrConflict", err)
	}
}

// testTaskOutputSlots checks the counter of a limited output. Calls at one time
// share the slots, and a returned slot is free again.
func testTaskOutputSlots(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()
	id := addRun(t, s, agent.StateRunning, clock.Now())
	if _, err := s.MarkOnce(ctx, id, agent.ReportReviewed); err != nil {
		t.Fatal(err)
	}
	var taken atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			ok, err := s.TakeOutputSlot(ctx, id, agent.OutputIssues, 3)
			if err != nil {
				t.Errorf("take: %v", err)
			}
			if ok {
				taken.Add(1)
			}
		})
	}
	wg.Wait()
	if n := getRun(t, s, id).TaskReport().Outputs[agent.OutputIssues]; taken.Load() != 3 || n != 3 {
		t.Errorf("8 calls at one time took %d slots, the row holds %d; want 3", taken.Load(), n)
	}
	if ok, err := s.TakeOutputSlot(ctx, id, agent.OutputWebhooks, 1); err != nil || !ok {
		t.Errorf("another output = %t, %v; want true", ok, err)
	}
	if err := s.ReturnOutputSlot(ctx, id, agent.OutputIssues); err != nil {
		t.Fatal(err)
	}
	for i, want := range []bool{true, false} {
		if ok, err := s.TakeOutputSlot(ctx, id, agent.OutputIssues, 3); err != nil || ok != want {
			t.Errorf("take %d after a return = %t, %v; want %t", i, ok, err, want)
		}
	}
	for range 3 {
		if err := s.ReturnOutputSlot(ctx, id, agent.OutputWebhooks); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]any{"reviewed": true, "outputs": map[string]any{"issues": float64(3), "webhooks": float64(0)}}
	if got := getRun(t, s, id).Context[agent.CtxReport]; !reflect.DeepEqual(got, want) {
		t.Errorf("report = %v, want %v", got, want)
	}
	endRun(t, s, id)
	if _, err := s.TakeOutputSlot(ctx, id, agent.OutputWebhooks, 9); !errors.Is(err, ErrConflict) {
		t.Errorf("a slot of an ended run = %v, want ErrConflict", err)
	}
	if err := s.ReturnOutputSlot(ctx, id, agent.OutputIssues); err != nil {
		t.Errorf("a return after the end = %v", err)
	}
	if _, err := s.TakeOutputSlot(ctx, uuid.New(), agent.OutputIssues, 9); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown run = %v, want ErrNotFound", err)
	}
}

func testTaskRuns(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()
	base := clock.Now()
	ids := func(rows []agent.Session, err error) []uuid.UUID {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		out := make([]uuid.UUID, 0, len(rows))
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}
	lease := func(id uuid.UUID, owner string, until time.Time) {
		t.Helper()
		if ok, err := s.TakeExpiredLease(ctx, id, owner, base, until); err != nil || !ok {
			t.Fatalf("lease of %s = %t, %v", owner, ok, err)
		}
	}
	at := func(n int) time.Time { return base.Add(time.Duration(n) * time.Second) }
	waitingNew := addRun(t, s, agent.StateWaitingApproval, at(1))
	waitingOld := addRun(t, s, agent.StateWaitingApproval, at(0))
	addRun(t, s, agent.StateSkipped, at(0))
	startRunning(t, s) // another kind
	unleased := addRun(t, s, agent.StateRunning, at(6))
	mine := addRun(t, s, agent.StateRunning, at(5))
	lease(mine, "pod-a", base.Add(time.Hour))
	other := addRun(t, s, agent.StateRunning, at(4))
	lease(other, "pod-b", base.Add(time.Hour))
	expired := addRun(t, s, agent.StateRunning, at(3))
	lease(expired, "pod-b", base.Add(time.Second))
	ended := addRun(t, s, agent.StateRunning, at(2))
	endRun(t, s, ended)
	stopped := addRun(t, s, agent.StateRunning, at(1))
	endRun(t, s, stopped)
	if err := s.SetTaskContext(ctx, stopped, []string{agent.CtxReport, agent.ReportStopped}, true); err != nil {
		t.Fatal(err)
	}

	q := TaskRunQuery{Owner: "pod-a", Now: base.Add(time.Minute)}
	if got, want := ids(s.TaskRuns(ctx, q)), []uuid.UUID{ended, expired, mine, unleased}; !slices.Equal(got, want) {
		t.Errorf("TaskRuns = %v, want %v", got, want)
	}
	q.Limit = 2
	if got, want := ids(s.TaskRuns(ctx, q)), []uuid.UUID{ended, expired}; !slices.Equal(got, want) {
		t.Errorf("TaskRuns with a limit = %v, want %v", got, want)
	}
	q = TaskRunQuery{Owner: "pod-a", Now: base.Add(StopWindow + time.Minute)}
	if got := ids(s.TaskRuns(ctx, q)); slices.Contains(got, ended) {
		t.Errorf("TaskRuns after the stop window = %v, holds the ended run", got)
	}
	if got, want := ids(s.WaitingTaskRuns(ctx, 0)), []uuid.UUID{waitingOld, waitingNew}; !slices.Equal(got, want) {
		t.Errorf("WaitingTaskRuns = %v, want %v", got, want)
	}
	if got := ids(s.WaitingTaskRuns(ctx, 1)); !slices.Equal(got, []uuid.UUID{waitingOld}) {
		t.Errorf("WaitingTaskRuns with a limit = %v", got)
	}
}

func testTaskLease(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()
	base := clock.Now()
	id := addRun(t, s, agent.StateRunning, base)
	for i, tc := range []struct {
		owner string
		now   time.Time
		want  bool
	}{
		{"pod-a", base, true},                        // no lease
		{"pod-b", base.Add(44 * time.Second), false}, // a valid lease of another owner
		{"pod-a", base.Add(44 * time.Second), true},  // its own lease
		{"pod-b", base.Add(90 * time.Second), true},  // past the expiry
		{"pod-a", base.Add(91 * time.Second), false},
	} {
		until := tc.now.Add(45 * time.Second)
		ok, err := s.TakeExpiredLease(ctx, id, tc.owner, tc.now, until)
		if err != nil || ok != tc.want {
			t.Errorf("call %d = %t, %v; want %t", i, ok, err, tc.want)
		}
		if got := getRun(t, s, id); ok && (got.LeaseOwner != tc.owner || !got.LeaseExpiresAt.Equal(until)) {
			t.Errorf("call %d: lease = %s until %v", i, got.LeaseOwner, got.LeaseExpiresAt)
		}
	}
	endRun(t, s, id)
	other := startRunning(t, s)
	for name, id := range map[string]uuid.UUID{
		"an ended run": id, "a waiting run": addRun(t, s, agent.StateWaitingApproval, base),
		"another kind": other.ID, "no row": uuid.New(),
	} {
		if ok, err := s.TakeExpiredLease(ctx, id, "pod-a", base.Add(time.Hour), base.Add(2*time.Hour)); err != nil || ok {
			t.Errorf("a lease of %s = %t, %v; want false", name, ok, err)
		}
	}
}

func testMarkTaskStarted(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()
	id := addRun(t, s, agent.StateRunning, clock.Now())
	if marked, ended, err := s.MarkTaskStarted(ctx, id, "pod-a", "abc"); err != nil || marked || ended {
		t.Fatalf("a run with no lease = %t, %t, %v; want neither", marked, ended, err)
	}
	if ok, err := s.TakeExpiredLease(ctx, id, "pod-a", clock.Now(), clock.Now().Add(time.Minute)); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if marked, ended, err := s.MarkTaskStarted(ctx, id, "pod-b", "abc"); err != nil || marked || ended {
		t.Fatalf("a run of another owner = %t, %t, %v; want neither", marked, ended, err)
	}
	if got := eventTexts(t, s, id); len(got) != 0 {
		t.Fatalf("events = %q, want none", got)
	}
	clock.Advance(time.Second)
	if marked, ended, err := s.MarkTaskStarted(ctx, id, "pod-a", "abc"); err != nil || !marked || ended {
		t.Fatalf("the owner = %t, %t, %v; want marked", marked, ended, err)
	}
	got := getRun(t, s, id)
	if rep := got.TaskReport(); got.Context[agent.CtxBaseCommit] != "abc" || rep.StartedAt == nil || !rep.StartedAt.Equal(clock.Now()) {
		t.Errorf("context = %v", got.Context)
	}
	if got := eventTexts(t, s, id); !slices.Equal(got, []string{`task_status {"phase":"started"}`}) {
		t.Errorf("events = %q", got)
	}

	// A start can answer after the cancel of its row.
	cancelled := addRun(t, s, agent.StateRunning, clock.Now())
	if _, err := s.TakeExpiredLease(ctx, cancelled, "pod-a", clock.Now(), clock.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	endRun(t, s, cancelled)
	if marked, ended, err := s.MarkTaskStarted(ctx, cancelled, "pod-a", "abc"); err != nil || marked || !ended {
		t.Fatalf("a cancelled run = %t, %t, %v; want ended", marked, ended, err)
	}
	if got := eventTexts(t, s, cancelled); len(got) != 1 || !strings.HasPrefix(got[0], "done ") {
		t.Errorf("events of a cancelled run = %q, want done alone", got)
	}
	if got := getRun(t, s, cancelled); got.Context[agent.CtxBaseCommit] != nil {
		t.Errorf("context of a cancelled run = %v", got.Context)
	}

	bare := addRun(t, s, agent.StateRunning, clock.Now())
	if _, err := s.TakeExpiredLease(ctx, bare, "pod-a", clock.Now(), clock.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if marked, _, err := s.MarkTaskStarted(ctx, bare, "pod-a", ""); err != nil || !marked {
		t.Fatalf("a run with no workspace = %t, %v", marked, err)
	}
	if _, ok := getRun(t, s, bare).Context[agent.CtxBaseCommit]; ok {
		t.Error("a run with no workspace has a base commit")
	}
}

func testSweepSkipsTaskRuns(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()
	leased := addRun(t, s, agent.StateRunning, clock.Now())
	if _, err := s.TakeExpiredLease(ctx, leased, "pod-a", clock.Now(), clock.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	unleased := addRun(t, s, agent.StateRunning, clock.Now())
	waiting := addRun(t, s, agent.StateWaitingApproval, clock.Now())
	assistant := startRunning(t, s)
	clock.Advance(LostResumeAfter + time.Second)
	young := addRun(t, s, agent.StateRunning, clock.Now())

	_, lost, err := s.Sweep(ctx, []agent.SessionKind{agent.KindAgentTask})
	if err != nil || len(lost) != 1 || lost[0].ID != assistant.ID {
		t.Fatalf("sweep with the skip = %+v, %v; want the assistant session alone", lost, err)
	}
	_, lost, err = s.Sweep(ctx, nil)
	if err != nil || len(lost) != 3 {
		t.Fatalf("sweep without the skip = %+v, %v; want three runs", lost, err)
	}
	for _, id := range []uuid.UUID{leased, unleased, waiting} {
		codes, err := s.ErrorCodes(ctx, []uuid.UUID{id})
		if err != nil || getRun(t, s, id).State != agent.StateFailed || codes[id] != agent.CodeLeaseLost {
			t.Errorf("run = %s, codes %v, %v; want failed with lease_lost", getRun(t, s, id).State, codes, err)
		}
	}
	if got := getRun(t, s, young).State; got != agent.StateRunning {
		t.Errorf("a young run with no lease = %s, want running", got)
	}
}

// testTaskRunCanceller checks which actor the report of an ended run names.
func testTaskRunCanceller(t *testing.T, f factory) {
	const build = "run:payments/r1"
	ctx, clock := context.Background(), newTestClock()
	s := f(t, Options{Now: clock.Now})
	cancel := func(t *testing.T, id uuid.UUID, by string, want TaskOutcome) {
		t.Helper()
		if out, err := s.CancelTaskRun(ctx, id, by, clock.Now()); err != nil || out != want {
			t.Fatalf("cancel by %q = %s, %v; want %s", by, out, err, want)
		}
	}
	pushing := func(t *testing.T) uuid.UUID {
		t.Helper()
		id := addRun(t, s, agent.StateRunning, clock.Now())
		if ok, err := s.BeginPush(ctx, id); !ok || err != nil {
			t.Fatalf("push = %t, %v", ok, err)
		}
		return id
	}
	end := func(t *testing.T, id uuid.UUID, state agent.SessionState, apply bool) {
		t.Helper()
		if _, err := s.EndSession(ctx, id, EndInput{From: []agent.SessionState{agent.StateRunning}, State: state,
			Events: []agent.EventInput{doneEnd(state)}, ApplyCancel: apply}); err != nil {
			t.Fatal(err)
		}
	}
	want := func(t *testing.T, id uuid.UUID, state agent.SessionState, by string) {
		t.Helper()
		if row := getRun(t, s, id); row.State != state || row.TaskReport().CancelledBy != by {
			t.Errorf("run = %s, cancelled by %q; want %s, %q", row.State, row.TaskReport().CancelledBy, state, by)
		}
	}
	t.Run("the build cancels first", func(t *testing.T) {
		id := addRun(t, s, agent.StateRunning, clock.Now())
		cancel(t, id, build, TaskCancelled)
		cancel(t, id, "ann", TaskNotRunning)
		want(t, id, agent.StateCancelled, build)
	})
	t.Run("a person cancels first", func(t *testing.T) {
		id := addRun(t, s, agent.StateRunning, clock.Now())
		cancel(t, id, "ann", TaskCancelled)
		cancel(t, id, build, TaskNotRunning)
		want(t, id, agent.StateCancelled, "ann")
		if raw, _ := json.Marshal(getRun(t, s, id).Context); strings.Contains(string(raw), "payments") {
			t.Errorf("the context names the build: %s", raw)
		}
	})
	t.Run("no actor writes no name", func(t *testing.T) {
		id := addRun(t, s, agent.StateRunning, clock.Now())
		cancel(t, id, "", TaskCancelled)
		want(t, id, agent.StateCancelled, "")
		if _, ok := getRun(t, s, id).Context[agent.CtxReport]; ok {
			t.Error("the cancel wrote an empty report")
		}
	})
	t.Run("the end of the push applies the first request", func(t *testing.T) {
		id := pushing(t)
		cancel(t, id, build, TaskCancelDeferred)
		cancel(t, id, "ann", TaskCancelDeferred)
		want(t, id, agent.StateRunning, "")
		end(t, id, agent.StateCancelled, true)
		want(t, id, agent.StateCancelled, build)
	})
	t.Run("a push that completes names no canceller", func(t *testing.T) {
		id := pushing(t)
		cancel(t, id, build, TaskCancelDeferred)
		end(t, id, agent.StateCompleted, false)
		want(t, id, agent.StateCompleted, "")
	})
	t.Run("another end names no canceller", func(t *testing.T) {
		id := pushing(t)
		cancel(t, id, build, TaskCancelDeferred)
		end(t, id, agent.StateCancelled, false)
		want(t, id, agent.StateCancelled, "")
	})
	t.Run("the approval applies the request", func(t *testing.T) {
		id := pushing(t)
		cancel(t, id, build, TaskCancelDeferred)
		if out, _ := createTaskApproval(t, s, id, clock); out != TaskCancelled {
			t.Fatalf("approval = %s, want cancelled", out)
		}
		want(t, id, agent.StateCancelled, build)
	})
}
