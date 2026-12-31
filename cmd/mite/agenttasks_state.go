package main

import (
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// agentTasksState is the last word of the operator about the agent tasks feature.
type agentTasksState int32

const (
	// agentTasksUnknown is the state of a new process, until the first message of
	// the operator. The mite forwards no task request in it.
	agentTasksUnknown agentTasksState = iota
	agentTasksOff
	agentTasksOn
)

func (s agentTasksState) String() string {
	switch s {
	case agentTasksOff:
		return "off"
	case agentTasksOn:
		return "on"
	default:
		return "unknown"
	}
}

// agentTasksState answers the present state. It is in memory only, and it stays
// when the stream ends.
func (a *Agent) agentTasksState() agentTasksState { return agentTasksState(a.agentTasks.Load()) }

// storeAgentTasksState stores the state of m. The receive loop calls it, so a
// desired state that waits in the mailbox does not hold it. It writes nothing to
// Jenkins and nothing to the convergence marker.
func (a *Agent) storeAgentTasksState(m *mitev1.AgentTasksState) {
	if m == nil {
		return
	}
	next := agentTasksOff
	if m.Enabled {
		next = agentTasksOn
	}
	if last := agentTasksState(a.agentTasks.Swap(int32(next))); last != next {
		a.Logger.Info("the agent tasks feature state changed", "from", last.String(), "to", next.String())
	}
}
