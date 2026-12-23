package main

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	agentstore "github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/api"
)

// TestAgentTaskSessions proves that the reader follows an assistant runtime that
// is set later, and that it returns only agent task runs.
func TestAgentTaskSessions(t *testing.T) {
	ctx := context.Background()
	deps := &api.Dependencies{}
	sessions := agentTaskSessions{deps: deps}
	taskID, otherID := uuid.New(), uuid.New()
	if _, _, err := sessions.run(ctx, taskID.String()); err == nil || errors.Is(err, agentstore.ErrNotFound) {
		t.Errorf("no store: %v", err)
	}

	mem := agentstore.NewMemory(agentstore.Options{})
	values, err := snapshot.Snapshot{Task: snapshot.Task{Namespace: "ns-a", Name: "review", UID: "uid-1"}, Tenant: "tenant-a", TenantUID: "uid-a", Cluster: "core"}.Context()
	if err != nil {
		t.Fatal(err)
	}
	for id, kind := range map[uuid.UUID]agent.SessionKind{taskID: agent.KindAgentTask, otherID: agent.KindTenantAgent} {
		row := agent.Session{ID: id, Kind: kind, State: agent.StateRunning, Principal: "agent:ns-a/tenant-a/tasks/review", Tenant: "tenant-a",
			Cluster: "core", Trigger: agent.TriggerManual, Provider: "p", Model: "m", DataSharing: agent.DataMetadata, KeySource: agent.KeySourceChart, Context: values}
		if _, _, err := mem.CreateSession(ctx, row, nil); err != nil {
			t.Fatal(err)
		}
	}
	deps.Assistant = &api.AssistantRuntime{Store: mem}
	sess, snap, err := sessions.run(ctx, taskID.String())
	if err != nil || sess.ID != taskID || snap.Tenant != "tenant-a" {
		t.Errorf("run = %s, %q, %v", sess.ID, snap.Tenant, err)
	}
	for name, id := range map[string]string{"other kind": otherID.String(), "unknown": uuid.NewString(), "no id": "x"} {
		if _, _, err := sessions.run(ctx, id); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
