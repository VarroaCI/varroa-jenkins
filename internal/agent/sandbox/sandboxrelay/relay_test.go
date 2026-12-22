package sandboxrelay

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"

	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/sandboxapi"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// connect returns a connection to a fresh NATS server.
func connect(t *testing.T) *bus.Conn {
	t.Helper()
	srv, err := server.NewServer(&server.Options{Port: -1})
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	t.Cleanup(srv.Shutdown)
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("the NATS server did not start")
	}
	conn, err := bus.Connect(srv.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	return conn
}

// serve answers one verb of the cluster core. It gives each request to seen.
func serve(t *testing.T, conn *bus.Conn, verb string, reply any, seen func([]byte)) {
	t.Helper()
	data, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := conn.ServeRequestsConcurrently("operator.core.sandbox."+verb, "", 4, func(req []byte) []byte {
		seen(req)
		return data
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
}

// TestRelaySendsEachVerb checks the subject, the request, and the reply of each
// verb.
func TestRelaySendsEachVerb(t *testing.T) {
	t.Parallel()

	conn := connect(t)
	runID := make(chan string, 1)
	seen := func(req []byte) {
		var got struct{ Tenant, RunID string }
		_ = json.Unmarshal(req, &got)
		runID <- got.Tenant + "/" + got.RunID
	}
	serve(t, conn, "status", sandboxapi.StatusReply{OK: true, Reason: "NoWorker"}, seen)
	serve(t, conn, "start", sandboxapi.StartReply{OK: true, BaseCommit: "abc"}, seen)
	serve(t, conn, "get", sandboxapi.GetReply{OK: true, Phase: "Running"}, seen)
	serve(t, conn, "stop", sandboxapi.StopReply{Code: sandboxapi.CodeUnavailable}, seen)
	relay, ctx := Relay{Conn: conn}, context.Background()

	if r, err := relay.Status(ctx, "core", "payments"); err != nil || r.Reason != "NoWorker" || <-runID != "payments/" {
		t.Errorf("Status = %+v, %v", r, err)
	}
	if r, err := relay.Start(ctx, "core", sandboxapi.StartRequest{Tenant: "payments", RunID: "r1"}); err != nil || r.BaseCommit != "abc" || <-runID != "payments/r1" {
		t.Errorf("Start = %+v, %v", r, err)
	}
	if r, err := relay.Get(ctx, "core", sandboxapi.GetRequest{Tenant: "payments", RunID: "r2"}); err != nil || r.Phase != "Running" || <-runID != "payments/r2" {
		t.Errorf("Get = %+v, %v", r, err)
	}
	if r, err := relay.Stop(ctx, "core", sandboxapi.StopRequest{Tenant: "payments", RunID: "r3"}); err != nil || r.Code != sandboxapi.CodeUnavailable || <-runID != "payments/r3" {
		t.Errorf("Stop = %+v, %v", r, err)
	}
	if _, err := relay.Get(ctx, "member-b", sandboxapi.GetRequest{}); !bus.IsNoReply(err) {
		t.Errorf("Get on a cluster with no operator = %v, want no reply", err)
	}
	if _, err := (Relay{}).Status(ctx, "core", "payments"); err == nil {
		t.Error("a relay with no connection gave no error")
	}
}

// TestReadyKeepsAnAnswer checks the cache of each Tenant.
func TestReadyKeepsAnAnswer(t *testing.T) {
	t.Parallel()

	conn := connect(t)
	var calls atomic.Int32
	serve(t, conn, "status", sandboxapi.StatusReply{OK: true, Ready: true}, func([]byte) { calls.Add(1) })
	now := time.Unix(1000, 0)
	ready := &Ready{Relay: &Relay{Conn: conn}, Cluster: "core", Now: func() time.Time { return now }}

	for _, step := range []struct {
		tenant string
		after  time.Duration
		calls  int32
	}{
		{"payments", 0, 1},
		{"payments", 29 * time.Second, 1},
		{"billing", 0, 2},
		{"payments", time.Second, 3},
	} {
		now = now.Add(step.after)
		if ok, reason, _ := ready.Status(context.Background(), step.tenant); !ok || reason != "" {
			t.Fatalf("Status(%s) = %v %q, want ready", step.tenant, ok, reason)
		}
		if got := calls.Load(); got != step.calls {
			t.Fatalf("after Status(%s): %d requests, want %d", step.tenant, got, step.calls)
		}
	}
}

// TestReadyWithNoAnswer checks the reason of an operator that gives no answer
// or an error, and that a canceled call leaves no answer in the cache.
func TestReadyWithNoAnswer(t *testing.T) {
	t.Parallel()

	conn := connect(t)
	ready := &Ready{Relay: &Relay{Conn: conn}, Cluster: "core"}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if ok, reason, _ := ready.Status(canceled, "payments"); ok || reason != "SubstrateUnreachable" || len(ready.answers) != 0 {
		t.Fatalf("canceled Status = %v %q with %d cached answers", ok, reason, len(ready.answers))
	}
	if ok, reason, message := ready.Status(context.Background(), "payments"); ok || reason != "SubstrateUnreachable" || message == "" {
		t.Fatalf("Status with no operator = %v %q %q", ok, reason, message)
	}
	serve(t, conn, "status", sandboxapi.StatusReply{Code: sandboxapi.CodeUnavailable, Error: "down"}, func([]byte) {})
	if ok, reason, message := ready.Status(context.Background(), "billing"); ok || reason != "SubstrateUnreachable" || message != "down" {
		t.Fatalf("Status with an error reply = %v %q %q", ok, reason, message)
	}
}
