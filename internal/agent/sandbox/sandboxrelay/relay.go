// Package sandboxrelay carries sandbox requests from the agent runner to the
// operator shard that owns the Tenant. The operator answers on
// operator.<cluster>.sandbox.<verb>. The package holds the request and reply
// framing only.
package sandboxrelay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/sandboxapi"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// The wait of each verb. The operator ends a status or a get earlier. A start
// can wait for a cold image. A stop waits for a start of the same run, so its
// reply can come too late, and the operator still does the work.
const (
	StatusTimeout = 10 * time.Second
	StartTimeout  = 5 * time.Minute
	GetTimeout    = 10 * time.Second
	StopTimeout   = 30 * time.Second
)

// Relay sends sandbox requests over the bus.
type Relay struct {
	Conn *bus.Conn
}

// Status asks the operator of the cluster whether a sandbox can start.
func (r Relay) Status(ctx context.Context, cluster, tenant string) (sandboxapi.StatusReply, error) {
	var reply sandboxapi.StatusReply
	err := r.call(ctx, cluster, sandboxapi.VerbStatus, StatusTimeout, sandboxapi.StatusRequest{Tenant: tenant}, &reply)
	return reply, err
}

// Start asks the operator of the cluster to start the sandbox of a run.
func (r Relay) Start(ctx context.Context, cluster string, req sandboxapi.StartRequest) (sandboxapi.StartReply, error) {
	var reply sandboxapi.StartReply
	err := r.call(ctx, cluster, sandboxapi.VerbStart, StartTimeout, req, &reply)
	return reply, err
}

// Get asks the operator of the cluster for the state of the sandbox of a run.
func (r Relay) Get(ctx context.Context, cluster string, req sandboxapi.GetRequest) (sandboxapi.GetReply, error) {
	var reply sandboxapi.GetReply
	err := r.call(ctx, cluster, sandboxapi.VerbGet, GetTimeout, req, &reply)
	return reply, err
}

// Stop asks the operator of the cluster to remove the sandbox of a run.
func (r Relay) Stop(ctx context.Context, cluster string, req sandboxapi.StopRequest) (sandboxapi.StopReply, error) {
	var reply sandboxapi.StopReply
	err := r.call(ctx, cluster, sandboxapi.VerbStop, StopTimeout, req, &reply)
	return reply, err
}

// call sends one request and decodes the reply. The timeout bounds the wait. A
// bus error means that no operator answered. It does not mean that no operator
// did the work.
func (r Relay) call(ctx context.Context, cluster, verb string, timeout time.Duration, req, reply any) error {
	if r.Conn == nil {
		return errors.New("sandbox relay has no bus connection")
	}
	data, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("sandbox %s: encode request: %w", verb, err)
	}
	msg, err := r.Conn.RequestWithContext(ctx, bus.OperatorSandboxSubject(cluster, verb), data, timeout)
	if err != nil {
		return fmt.Errorf("sandbox %s: %w", verb, err)
	}
	if err := json.Unmarshal(msg.Data, reply); err != nil {
		return fmt.Errorf("sandbox %s: decode reply: %w", verb, err)
	}
	return nil
}
