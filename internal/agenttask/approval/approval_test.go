package approval

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
)

// followUpSnap is a snapshot of a follow-up of pull request 58.
func followUpSnap() snapshot.Snapshot {
	return snapshot.Snapshot{
		Tenant: "tenant-a", Cause: agent.CauseRequest,
		PullRequest: &agent.PullRequest{
			Repository: "https://git.example.com/a/b", Number: 58, URL: "https://git.example.com/a/b/pulls/58",
			Branch: "varroa/review/4d2a6c8e0f17", Base: "main", OpenedBy: "01980000-0000-7000-8000-4d2a6c8e0f17",
			StartHead: "head-1", TargetHead: "target-1",
		},
	}
}

// TestReadRefusesAnotherTool checks that the tool of an approval must match the run.
func TestReadRefusesAnotherTool(t *testing.T) {
	cases := []struct {
		name string
		tool string
		snap snapshot.Snapshot
	}{
		{"update_pull_request for a run with no cause", ToolUpdate, snapshot.Snapshot{}},
		{"open_pull_request for a follow-up", Tool, followUpSnap()},
		{"another tool", "run_pipeline", snapshot.Snapshot{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := Read(agent.Approval{Tool: c.tool, Arguments: json.RawMessage(`{"head":"h","sha256":"s"}`)}, c.snap); err == nil {
				t.Error("the arguments of the approval were read")
			}
		})
	}
	if _, err := Read(agent.Approval{Tool: Tool, Arguments: json.RawMessage(`{`)}, snapshot.Snapshot{}); err == nil {
		t.Error("broken arguments were read")
	}
}

// TestPushRequestOfAFollowUp checks that a follow-up names its pull request, and sends no
// title and no body.
func TestPushRequestOfAFollowUp(t *testing.T) {
	snap := followUpSnap()
	req := PushRequest(uuid.New(), snap, Arguments{Repo: "https://git.example.com/a/b", Base: "other", Title: "t", Body: "b", Head: "h2", SHA256: "s"})
	if req.Number != 58 || req.URL != snap.PullRequest.URL || req.OpenedBy != snap.PullRequest.OpenedBy ||
		req.Base != "main" || req.Target != "target-1" || req.Title != "" || req.Body != "" || req.Bundle.Head != "h2" {
		t.Errorf("request = %+v", req)
	}
}

// TestPushRequestUsesTheSnapshot proves that changed arguments select no other
// repository, base, or run.
func TestPushRequestUsesTheSnapshot(t *testing.T) {
	req := PushRequest(uuid.New(), snapshot.Snapshot{Tenant: "tenant-a", TenantUID: "uid"}, Arguments{Repo: "https://other.example.com/x", Base: "other", Head: "h"})
	if req.Repo != "" || req.Base != "" || req.Tenant != "tenant-a" || req.Bundle.TenantUID != "uid" || req.Bundle.Head != "h" {
		t.Errorf("request = %+v", req)
	}
}

func TestDeny(t *testing.T) {
	ctx, now := context.Background(), time.Now().UTC()
	st := store.NewMemory(store.Options{Now: func() time.Time { return now }})
	sess, _, err := st.CreateSession(ctx, agent.Session{
		Kind: agent.KindAgentTask, Principal: "agent:ns-a/tenant-a/tasks/review", Tenant: "tenant-a", Cluster: "core", Trigger: "manual",
		KeySource: agent.KeySourceTenant, DataSharing: agent.DataMetadata, State: agent.StateRunning, StartedAt: now,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	requested, err := agent.NewEvent(agent.EventApprovalRequested, agent.ApprovalRequestedPayload{ApprovalID: id.String()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateTaskApproval(ctx, sess.ID, agent.Approval{
		ID: id, CallID: "c", Tool: Tool, TargetKind: agent.TargetNone, Arguments: json.RawMessage(`{}`), ExpiresAt: now.Add(time.Hour),
	}, requested); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.ClaimApproval(ctx, id, now); !ok || err != nil {
		t.Fatalf("claim = %t, %v", ok, err)
	}
	if _, conflict, err := Deny(ctx, st, sess, id, "ann", ""); !conflict || err != nil {
		t.Errorf("deny during a claim = %t, %v; want a conflict", conflict, err)
	}
	now = now.Add(store.ClaimFor + time.Second)
	res, conflict, err := Deny(ctx, st, sess, id, "ann", "no")
	if conflict || err != nil || res.Approval.State != agent.ApprovalDenied || res.Approval.ResolvedBy != "ann" {
		t.Errorf("deny after the claim = %+v, %t, %v", res.Approval, conflict, err)
	}
	if got, err := st.GetSession(ctx, sess.ID); err != nil || got.State != agent.StateCancelled {
		t.Errorf("run = %s, %v", got.State, err)
	}
	if _, conflict, err := Deny(ctx, st, sess, id, "ann", ""); !conflict || err != nil {
		t.Errorf("a second deny = %t, %v; want a conflict", conflict, err)
	}
}
