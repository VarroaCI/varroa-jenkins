package store

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
)

const taskPrincipal = "agent:ns-a/tenant-a/tasks/review"

// parkRun returns a run that waits for one approval, which expires after an hour.
func parkRun(t *testing.T, s Store, clock *testClock) (run, approval uuid.UUID) {
	t.Helper()
	run = addRun(t, s, agent.StateRunning, clock.Now())
	if ok, err := s.TakeExpiredLease(context.Background(), run, "pod-a", clock.Now(), clock.Now().Add(time.Minute)); err != nil || !ok {
		t.Fatalf("lease = %t, %v", ok, err)
	}
	out, id := createTaskApproval(t, s, run, clock)
	if out != TaskApprovalCreated {
		t.Fatalf("outcome = %s, want created", out)
	}
	return run, id
}

func createTaskApproval(t *testing.T, s Store, run uuid.UUID, clock *testClock) (TaskOutcome, uuid.UUID) {
	t.Helper()
	id := uuid.New()
	ev, err := agent.NewEvent(agent.EventApprovalRequested, map[string]string{"approval_id": "x"})
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.CreateTaskApproval(context.Background(), run, agent.Approval{
		ID: id, CallID: "call", Tool: "open_pull_request", TargetKind: agent.TargetNone,
		Arguments: json.RawMessage(`{"head":"abc"}`), ExpiresAt: clock.Now().Add(time.Hour),
	}, ev)
	if err != nil {
		t.Fatal(err)
	}
	return out, id
}

func resolvedEvent(t *testing.T, state agent.ApprovalState) agent.EventInput {
	t.Helper()
	ev, err := agent.NewEvent(agent.EventApprovalResolved, map[string]string{"state": string(state)})
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func testTaskApproval(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()
	run, id := parkRun(t, s, clock)
	row := getRun(t, s, run)
	if row.State != agent.StateWaitingApproval || row.LeaseOwner != "" || row.EndedAt != nil {
		t.Errorf("run = %+v, want one that waits with no lease", row)
	}
	a, err := s.GetApproval(ctx, id)
	if err != nil || a.State != agent.ApprovalPending || a.SessionID != run || a.ClaimedAt != nil || !a.RequestedAt.Equal(clock.Now()) {
		t.Errorf("approval = %+v, %v", a, err)
	}
	if got := eventTexts(t, s, run); !slices.Equal(got, []string{`approval_requested {"approval_id":"x"}`}) {
		t.Errorf("events = %v", got)
	}
	if out, _ := createTaskApproval(t, s, run, clock); out != TaskNotRunning {
		t.Errorf("a second approval = %s, want not_running", out)
	}

	// The resolve ends the run in the same write, and done is the last event.
	res, err := s.ResolveApproval(ctx, id, Resolution{
		State: agent.ApprovalDenied, By: "ann", Owner: taskPrincipal, End: agent.StateCancelled,
		Events: []agent.EventInput{resolvedEvent(t, agent.ApprovalDenied), doneEnd(agent.StateCancelled)},
	})
	if err != nil || res.Session.State != agent.StateCancelled || res.Session.EndedAt == nil || res.Approval.ResolvedBy != "ann" {
		t.Errorf("resolve = %+v, %v", res, err)
	}
	want := []string{`approval_requested {"approval_id":"x"}`, `approval_resolved {"state":"denied"}`, `done {"state":"cancelled","stop":"","usage_estimated":false}`}
	if got := eventTexts(t, s, run); !slices.Equal(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
	if _, err := s.ResolveApproval(ctx, id, Resolution{State: agent.ApprovalDenied, Owner: taskPrincipal, End: agent.StateRunning}); !errors.Is(err, ErrInvalid) {
		t.Errorf("an end that is no end state = %v, want ErrInvalid", err)
	}
}

func testTaskClaim(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()
	run, id := parkRun(t, s, clock)

	var wg sync.WaitGroup
	won := make(chan bool, 8)
	for range cap(won) {
		wg.Go(func() {
			ok, err := s.ClaimApproval(ctx, id, clock.Now())
			if err != nil {
				t.Error(err)
			}
			won <- ok
		})
	}
	wg.Wait()
	close(won)
	wins := 0
	for ok := range won {
		if ok {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("%d claims won, want 1", wins)
	}
	deny := Resolution{State: agent.ApprovalDenied, By: "ann", Owner: taskPrincipal}
	if _, err := s.ResolveApproval(ctx, id, deny); !errors.Is(err, ErrConflict) {
		t.Errorf("a deny during a claim = %v, want ErrConflict", err)
	}

	// Another caller cannot clear the claim, and its holder can.
	first := clock.Now()
	if err := s.ClearClaim(ctx, id, first.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ClaimApproval(ctx, id, first); ok || err != nil {
		t.Errorf("claim after the clear of another claim = %t, %v", ok, err)
	}
	if err := s.ClearClaim(ctx, id, first); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ClaimApproval(ctx, id, first); !ok || err != nil {
		t.Errorf("claim after the clear = %t, %v", ok, err)
	}

	clock.Advance(first.Add(ClaimFor - time.Second).Sub(clock.Now()))
	if ok, _ := s.ClaimApproval(ctx, id, clock.Now()); ok {
		t.Error("a second caller took a live claim")
	}
	clock.Advance(first.Add(ClaimFor).Sub(clock.Now()))
	if ok, err := s.ClaimApproval(ctx, id, clock.Now()); !ok || err != nil {
		t.Errorf("claim of an old claim = %t, %v", ok, err)
	}

	// The holder resolves after the expiry.
	clock.Advance(first.Add(2 * time.Hour).Sub(clock.Now()))
	if _, err := s.ResolveApproval(ctx, id, deny); !errors.Is(err, ErrExpired) {
		t.Errorf("a deny after the expiry = %v, want ErrExpired", err)
	}
	res, err := s.ResolveApproval(ctx, id, Resolution{
		State: agent.ApprovalApproved, By: "ann", Owner: taskPrincipal, Claimed: true, End: agent.StateCompleted,
		Events: []agent.EventInput{doneEnd(agent.StateCompleted)},
	})
	if err != nil || res.Approval.State != agent.ApprovalApproved || getRun(t, s, run).State != agent.StateCompleted {
		t.Errorf("resolve of the holder after the expiry = %+v, %v", res.Approval, err)
	}
	if ok, err := s.ClaimApproval(ctx, id, clock.Now()); ok || err != nil {
		t.Errorf("claim of a resolved approval = %t, %v", ok, err)
	}
	if ok, err := s.ClaimApproval(ctx, uuid.New(), clock.Now()); ok || err != nil {
		t.Errorf("claim of an unknown approval = %t, %v", ok, err)
	}
}

func testTaskClaimIsForTasks(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()
	sess, _, err := s.CreateSession(ctx, newSession(agent.StateRunning, testOwner), nil)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	if _, _, err := s.CreateApprovals(ctx, sess.ID, testOwner, []agent.Approval{
		{ID: id, CallID: "c", Tool: "x", TargetKind: agent.TargetNone, ExpiresAt: clock.Now().Add(time.Hour)},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClearLease(ctx, sess.ID, testOwner, nil); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ClaimApproval(ctx, id, clock.Now()); ok || err != nil {
		t.Errorf("claim of an assistant approval = %t, %v; want false", ok, err)
	}
	for name, err := range map[string]error{
		"BeginPush":          second(s.BeginPush(ctx, sess.ID)),
		"CancelTaskRun":      second(s.CancelTaskRun(ctx, sess.ID, "ann", clock.Now())),
		"CreateTaskApproval": second(s.CreateTaskApproval(ctx, sess.ID, agent.Approval{ID: uuid.New(), TargetKind: agent.TargetNone, ExpiresAt: clock.Now()}, userEvent("x"))),
	} {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("%s of an assistant session = %v, want ErrNotFound", name, err)
		}
	}
}

func second[T any](_ T, err error) error { return err }

func testTaskClaimAndExpiry(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()
	claimed, claimedID := parkRun(t, s, clock)
	free, freeID := parkRun(t, s, clock)

	at := clock.Now().Add(time.Hour - time.Second)
	clock.Advance(at.Sub(clock.Now()))
	if ok, err := s.ClaimApproval(ctx, claimedID, at); !ok || err != nil {
		t.Fatalf("claim = %t, %v", ok, err)
	}
	clock.Advance(at.Add(time.Minute).Sub(clock.Now()))
	if ok, _ := s.ClaimApproval(ctx, freeID, clock.Now()); ok {
		t.Error("an expired approval was claimed")
	}
	swept, err := s.ExpireDue(ctx)
	if err != nil || len(swept) != 1 || swept[0].ID != free || swept[0].Kind != agent.KindAgentTask {
		t.Fatalf("swept = %+v, %v; want the run with no claim", swept, err)
	}
	if got := getRun(t, s, claimed).State; got != agent.StateWaitingApproval {
		t.Errorf("the claimed run is %s", got)
	}
	texts := eventTexts(t, s, free)
	if len(texts) != 3 || texts[2] != `done {"state":"expired","stop":"","usage_estimated":false}` || texts[1][:len("approval_resolved")] != "approval_resolved" {
		t.Errorf("events of the expired run = %v, want approval_resolved and done at the end", texts)
	}
	clock.Advance(at.Add(ClaimFor).Sub(clock.Now()))
	if swept, err := s.ExpireDue(ctx); err != nil || len(swept) != 1 || swept[0].ID != claimed {
		t.Errorf("swept after the claim = %+v, %v", swept, err)
	}
}

func testTaskCancelAndPush(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()

	run := addRun(t, s, agent.StateRunning, clock.Now())
	if out, err := s.CancelTaskRun(ctx, run, "ann", clock.Now()); out != TaskCancelled || err != nil {
		t.Fatalf("cancel = %s, %v", out, err)
	}
	if got := eventTexts(t, s, run); !slices.Equal(got, []string{`done {"state":"cancelled","stop":"","usage_estimated":false}`}) {
		t.Errorf("events = %v", got)
	}
	if ok, err := s.BeginPush(ctx, run); ok || err != nil {
		t.Errorf("push after a cancel = %t, %v; want false", ok, err)
	}
	if out, err := s.CancelTaskRun(ctx, run, "ann", clock.Now()); out != TaskNotRunning || err != nil {
		t.Errorf("a second cancel = %s, %v", out, err)
	}

	run = addRun(t, s, agent.StateRunning, clock.Now())
	if ok, err := s.BeginPush(ctx, run); !ok || err != nil {
		t.Fatalf("push = %t, %v", ok, err)
	}
	if out, err := s.CancelTaskRun(ctx, run, "ann", clock.Now()); out != TaskCancelDeferred || err != nil {
		t.Errorf("cancel during a push = %s, %v", out, err)
	}
	row := getRun(t, s, run)
	if rep := row.TaskReport(); row.State != agent.StateRunning || !rep.Pushing || !rep.CancelRequested {
		t.Errorf("run = %s %+v, want a running run with both marks", row.State, rep)
	}
	// A replica that takes the run over can push again, because a push repeats.
	if ok, err := s.BeginPush(ctx, run); !ok || err != nil {
		t.Errorf("a repeated push = %t, %v", ok, err)
	}
	out, id := createTaskApproval(t, s, run, clock)
	if out != TaskCancelled || getRun(t, s, run).State != agent.StateCancelled {
		t.Errorf("approval after a cancel request = %s", out)
	}
	if _, err := s.GetApproval(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Errorf("the approval of a cancelled run = %v, want none", err)
	}
	if got := eventTexts(t, s, run); !slices.Equal(got, []string{`done {"state":"cancelled","stop":"","usage_estimated":false}`}) {
		t.Errorf("events = %v", got)
	}
}

// testDeniedBy reads who denied the approval of each session of a list.
func testDeniedBy(t *testing.T, f factory) {
	ctx, clock := context.Background(), newTestClock()
	s := f(t, Options{Now: clock.Now})
	resolve := func(id uuid.UUID, state agent.ApprovalState, end agent.SessionState, by string) {
		t.Helper()
		if _, err := s.ResolveApproval(ctx, id, Resolution{
			State: state, By: by, Owner: taskPrincipal, End: end, Events: []agent.EventInput{resolvedEvent(t, state), doneEnd(end)},
		}); err != nil {
			t.Fatal(err)
		}
	}
	denied, first := parkRun(t, s, clock)
	resolve(first, agent.ApprovalDenied, agent.StateCancelled, "ann")
	approved, second := parkRun(t, s, clock)
	resolve(second, agent.ApprovalApproved, agent.StateCompleted, "ben")
	waiting, _ := parkRun(t, s, clock)
	_, other := parkRun(t, s, clock)
	resolve(other, agent.ApprovalDenied, agent.StateCancelled, "cat")

	// A session of the assistant can hold more than one denied approval.
	sess, _, err := s.CreateSession(ctx, newSession(agent.StateRunning, testOwner), nil)
	if err != nil {
		t.Fatal(err)
	}
	ids := []uuid.UUID{uuid.New(), uuid.New()}
	two := make([]agent.Approval, 0, len(ids))
	for _, id := range ids {
		two = append(two, agent.Approval{ID: id, CallID: id.String(), Tool: "x", TargetKind: agent.TargetNone, ExpiresAt: clock.Now().Add(time.Hour)})
	}
	if _, _, err := s.CreateApprovals(ctx, sess.ID, testOwner, two, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClearLease(ctx, sess.ID, testOwner, nil); err != nil {
		t.Fatal(err)
	}
	for i, by := range []string{"dan", "eve"} {
		clock.Advance(time.Minute)
		if _, err := s.ResolveApproval(ctx, ids[i], Resolution{State: agent.ApprovalDenied, By: by, Owner: sess.Principal}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.DeniedBy(ctx, []uuid.UUID{denied, approved, waiting, sess.ID})
	if want := (map[uuid.UUID]string{denied: "ann", sess.ID: "eve"}); err != nil || !maps.Equal(got, want) {
		t.Errorf("denied by = %v, %v; want %v", got, err, want)
	}
	if got, err = s.DeniedBy(ctx, nil); err != nil || len(got) != 0 {
		t.Errorf("no ids: denied by = %v, %v", got, err)
	}
}
