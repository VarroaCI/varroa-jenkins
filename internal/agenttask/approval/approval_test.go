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

func TestReadRefusesAnotherTool(t *testing.T) {
	if _, err := Read(agent.Approval{Tool: "run_pipeline", Arguments: json.RawMessage(`{"head":"h","sha256":"s"}`)}); err == nil {
		t.Error("the arguments of another tool were read")
	}
	if _, err := Read(agent.Approval{Tool: Tool, Arguments: json.RawMessage(`{`)}); err == nil {
		t.Error("broken arguments were read")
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
