package main

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/api"
)

// agentTaskSessions reads the runs of agent tasks from the assistant store. It
// reads the store of deps on each call, because the assistant runtime is set
// after the MCP server exists.
type agentTaskSessions struct{ deps *api.Dependencies }

// GetSession returns one session row.
func (s agentTaskSessions) GetSession(ctx context.Context, id uuid.UUID) (agent.Session, error) {
	if s.deps.Assistant == nil || s.deps.Assistant.Store == nil {
		return agent.Session{}, errors.New("assistant store is not configured")
	}
	return s.deps.Assistant.Store.GetSession(ctx, id)
}

// run returns the row and the snapshot of an agent task run.
func (s agentTaskSessions) run(ctx context.Context, sessionID string) (agent.Session, snapshot.Snapshot, error) {
	id, err := uuid.Parse(sessionID)
	if err != nil {
		return agent.Session{}, snapshot.Snapshot{}, err
	}
	sess, err := s.GetSession(ctx, id)
	if err != nil {
		return agent.Session{}, snapshot.Snapshot{}, err
	}
	if sess.Kind != agent.KindAgentTask {
		return agent.Session{}, snapshot.Snapshot{}, errors.New("the session is not an agent task run")
	}
	snap, err := snapshot.Read(sess)
	return sess, snap, err
}
