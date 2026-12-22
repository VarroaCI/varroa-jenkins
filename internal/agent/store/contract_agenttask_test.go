package store

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
)

// newTaskRun builds a row of the kind agent_task. The row holds no provider.
func newTaskRun(state agent.SessionState, owner string) agent.Session {
	return agent.Session{
		Kind:        agent.KindAgentTask,
		Principal:   "agent:ns-a/acme/tasks/review",
		Cluster:     "core",
		Tenant:      "acme",
		Trigger:     "cron",
		KeySource:   agent.KeySourceTenant,
		DataSharing: agent.DataNone,
		State:       state,
		LeaseOwner:  owner,
	}
}

// testAgentTaskRow creates an agent_task row with each task field and event
// type, and reads it back. It also reads the claim time of an approval.
func testAgentTaskRow(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()

	reported := clock.Now().Add(-time.Minute)
	exit := 0
	in := newTaskRun(agent.StateRunning, testOwner)
	in.ReportedAt = &reported
	in.ExitCode = &exit
	events := []agent.EventInput{{Type: agent.EventTaskStatus}, {Type: agent.EventOutput}, {Type: agent.EventResult}}
	created, evs, err := s.CreateSession(ctx, in, events)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if len(evs) != len(events) {
		t.Fatalf("events = %d, want %d", len(evs), len(events))
	}

	got, err := s.GetSession(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if got.Kind != agent.KindAgentTask || got.KeySource != agent.KeySourceTenant || got.Provider != "" || got.Model != "" {
		t.Errorf("row = %+v, want an agent_task row with the tenant key source and no provider", got)
	}
	if got.ReportedAt == nil || !got.ReportedAt.Equal(reported) {
		t.Errorf("reported_at = %v, want %v", got.ReportedAt, reported)
	}
	if got.ExitCode == nil || *got.ExitCode != 0 {
		t.Errorf("exit_code = %v, want a stored 0", got.ExitCode)
	}
	page, err := s.ListSessions(ctx, SessionQuery{Kind: agent.KindAgentTask})
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].ReportedAt == nil || page.Items[0].ExitCode == nil {
		t.Errorf("list = %+v, want the one run with its report fields", page.Items)
	}

	claimed := clock.Now()
	id, _ := agent.NewID()
	other, _ := agent.NewID()
	if _, _, err := s.CreateApprovals(ctx, created.ID, testOwner, []agent.Approval{
		{ID: id, CallID: "c1", Tool: "open_pull_request", TargetKind: agent.TargetNone, ExpiresAt: claimed.Add(time.Hour), ClaimedAt: &claimed},
		{ID: other, CallID: "c2", Tool: "open_pull_request", TargetKind: agent.TargetNone, ExpiresAt: claimed.Add(time.Hour)},
	}, nil); err != nil {
		t.Fatalf("CreateApprovals: %v", err)
	}
	a, err := s.GetApproval(ctx, id)
	if err != nil {
		t.Fatalf("GetApproval: %v", err)
	}
	if a.ClaimedAt == nil || !a.ClaimedAt.Equal(claimed) {
		t.Errorf("claimed_at = %v, want %v", a.ClaimedAt, claimed)
	}
	if a, err = s.GetApproval(ctx, other); err != nil || a.ClaimedAt != nil {
		t.Errorf("unclaimed approval: claimed_at = %v, err = %v, want nil and no error", a.ClaimedAt, err)
	}
	list, err := s.ListApprovals(ctx, ApprovalQuery{SessionID: created.ID})
	if err != nil {
		t.Fatalf("ListApprovals: %v", err)
	}
	for _, a := range list.Items {
		if (a.ClaimedAt != nil) != (a.ID == id) {
			t.Errorf("list: approval %s has claimed_at %v", a.CallID, a.ClaimedAt)
		}
	}
}

// testAgentTaskSkipReasons stores a skipped run for each task skip reason, and
// reads a run that has no report yet.
func testAgentTaskSkipReasons(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()
	for _, reason := range []agent.SkipReason{
		agent.SkipSandboxUnavailable, agent.SkipConcurrency, agent.SkipRunsDay, agent.SkipFork, agent.SkipNotPermitted,
	} {
		in := newTaskRun(agent.StateSkipped, "")
		in.SkipReason = reason
		created, _, err := s.CreateSession(ctx, in, nil)
		if err != nil {
			t.Fatalf("CreateSession %s: %v", reason, err)
		}
		got, err := s.GetSession(ctx, created.ID)
		if err != nil {
			t.Fatalf("GetSession %s: %v", reason, err)
		}
		if got.SkipReason != reason || got.ReportedAt != nil || got.ExitCode != nil {
			t.Errorf("row = %+v, want the skip reason %s and no report fields", got, reason)
		}
	}
}

// testPutAgentTaskUnattended proves that a task grant is stored whole under its
// key, that a write of another key or another kind of grant keeps it, and that a
// nil grant removes only its own key.
func testPutAgentTaskUnattended(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()
	settings := func() agent.Settings {
		t.Helper()
		st, err := s.GetSettings(ctx, agent.ScopeGlobal)
		if err != nil {
			t.Fatalf("GetSettings: %v", err)
		}
		return st
	}

	at := clock.Now().UTC().Truncate(time.Second)
	fix := agent.TaskGrant{Tools: []string{"pull_request", "run_pipeline"}, UID: "uid-1", Hash: "h1", By: "admin", At: at}
	if err := s.PutAgentTaskUnattended(ctx, "ns/fix", &fix, "admin"); err != nil {
		t.Fatalf("put fix: %v", err)
	}
	if err := s.PutAgentTaskUnattended(ctx, "ns/review", &agent.TaskGrant{UID: "uid-2", Hash: "h2"}, "admin"); err != nil {
		t.Fatalf("put review: %v", err)
	}
	if err := s.PutTenantAgentUnattended(ctx, "ns/fix", &agent.UnattendedGrant{UID: "uid-3"}, "admin"); err != nil {
		t.Fatalf("put tenant agent: %v", err)
	}
	st := settings()
	got := st.AgentTaskUnattended["ns/fix"]
	if got.UID != fix.UID || got.Hash != fix.Hash || got.By != fix.By || !got.At.Equal(fix.At) || !slices.Equal(got.Tools, fix.Tools) {
		t.Errorf("fix grant = %+v, want %+v", got, fix)
	}
	if st.TenantAgentUnattended["ns/fix"].UID != "uid-3" {
		t.Errorf("tenant agent grants = %+v", st.TenantAgentUnattended)
	}

	if err := s.PutAgentTaskUnattended(ctx, "ns/fix", nil, "admin"); err != nil {
		t.Fatalf("revoke fix: %v", err)
	}
	st = settings()
	if _, ok := st.AgentTaskUnattended["ns/fix"]; ok {
		t.Error("the fix grant survived the revoke")
	}
	if st.AgentTaskUnattended["ns/review"].Hash != "h2" || st.TenantAgentUnattended["ns/fix"].UID != "uid-3" {
		t.Errorf("the revoke removed another grant: %+v", st)
	}
}

// testErrorCodes reads the last error code of each session of a list.
func testErrorCodes(t *testing.T, f factory) {
	clock := newTestClock()
	s := f(t, Options{Now: clock.Now})
	ctx := context.Background()
	failure := func(code agent.ErrorCode) agent.EventInput {
		e, err := agent.NewEvent(agent.EventError, agent.ErrorPayload{Code: code, Message: "m"})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	run := func(events ...agent.EventInput) uuid.UUID {
		sess, _, err := s.CreateSession(ctx, newTaskRun(agent.StateRunning, testOwner), events)
		if err != nil {
			t.Fatal(err)
		}
		return sess.ID
	}
	twice := run(failure(agent.CodeStartFailed), agent.EventInput{Type: agent.EventTaskStatus}, failure(agent.CodeExitNonzero))
	once := run(failure(agent.CodeDeadline))
	clean := run(agent.EventInput{Type: agent.EventTaskStatus})
	run(failure(agent.CodeSandboxLost))

	got, err := s.ErrorCodes(ctx, []uuid.UUID{twice, once, clean})
	if err != nil {
		t.Fatal(err)
	}
	if want := (map[uuid.UUID]agent.ErrorCode{twice: agent.CodeExitNonzero, once: agent.CodeDeadline}); !maps.Equal(got, want) {
		t.Errorf("codes = %v, want %v", got, want)
	}
	if got, err = s.ErrorCodes(ctx, nil); err != nil || len(got) != 0 {
		t.Errorf("no ids: codes = %v, error = %v", got, err)
	}
}
