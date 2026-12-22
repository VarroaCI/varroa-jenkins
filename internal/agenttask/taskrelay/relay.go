// Package taskrelay carries agent task requests from a requester to the
// operator shard that owns the Tenant.
package taskrelay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskapi"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// Relay sends agent task requests over the bus.
type Relay struct {
	Conn *bus.Conn
}

// Apply asks the operator of the cluster to create or replace one task.
func (r Relay) Apply(ctx context.Context, cluster string, req taskapi.ApplyRequest) (taskapi.Reply, error) {
	var reply taskapi.Reply
	err := r.call(ctx, cluster, taskapi.VerbApply, taskapi.WriteTimeout, req, &reply)
	return reply, err
}

// Delete asks the operator of the cluster to delete one task.
func (r Relay) Delete(ctx context.Context, cluster string, req taskapi.DeleteRequest) (taskapi.Reply, error) {
	var reply taskapi.Reply
	err := r.call(ctx, cluster, taskapi.VerbDelete, taskapi.WriteTimeout, req, &reply)
	return reply, err
}

// call sends one request and decodes the reply. The timeout bounds the wait. A
// bus error keeps its identity, so bus.IsNoResponder and bus.IsNoReply read it.
func (r Relay) call(ctx context.Context, cluster, verb string, timeout time.Duration, req, reply any) error {
	if r.Conn == nil {
		return errors.New("agent task relay has no bus connection")
	}
	data, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("encode agent task %s request: %w", verb, err)
	}
	msg, err := r.Conn.RequestWithContext(ctx, bus.OperatorAgentTasksSubject(cluster, verb), data, timeout)
	if err != nil {
		return fmt.Errorf("agent task %s request: %w", verb, err)
	}
	if err := json.Unmarshal(msg.Data, reply); err != nil {
		return fmt.Errorf("decode agent task %s reply: %w", verb, err)
	}
	return nil
}
