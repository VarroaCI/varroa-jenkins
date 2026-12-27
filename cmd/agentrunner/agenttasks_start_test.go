package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/sandboxapi"
	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/sandboxrelay"
	agentstore "github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/starts"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/testdb"
)

// TestPipelineSubscriptionsFollowTheSignal reads the subscriptions on the server. The two
// subjects of a build are present only with the signal on.
func TestPipelineSubscriptionsFollowTheSignal(t *testing.T) {
	for signal, want := range map[string]int{"": 0, "1": 1} {
		t.Run("signal "+signal, func(t *testing.T) {
			t.Setenv("VARROA_AGENT_TASKS", signal)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			srv, err := server.NewServer(&server.Options{Port: -1})
			if err != nil {
				t.Fatal(err)
			}
			srv.Start()
			defer srv.Shutdown()
			if !srv.ReadyForConnections(5 * time.Second) {
				t.Fatal("the NATS server did not start")
			}
			conn, err := bus.Connect(srv.ClientURL())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			logger := slog.New(slog.DiscardHandler)
			tasks, err := startAgentTasks(ctx, fakeTaskClient(), nil, conn, nil, &sandboxrelay.Ready{Relay: &sandboxrelay.Relay{}}, []byte("key"), "pod-a", "core", nil, logger)
			if err != nil {
				t.Fatal(err)
			}
			// The token responder subscribes in its own goroutine, so the test reads the decision.
			if want == 0 && tasks.tokens != nil {
				t.Error("the replica has a token responder with the signal off")
			}
			tasks.serve(ctx, conn, logger)
			// A request on the same connection flushes the subscriptions to the server.
			if _, err := conn.Request("test.flush", nil, 10*time.Second); err == nil {
				t.Fatal("a request with no responder got an answer")
			}
			subs, err := srv.Subsz(&server.SubszOptions{Subscriptions: true})
			if err != nil {
				t.Fatal(err)
			}
			count := map[string]int{}
			for _, sub := range subs.Subs {
				if strings.HasPrefix(sub.Subject, "agenttasks.") {
					count[sub.Subject]++
				}
			}
			if count[bus.AgentTasksPipelineStartSubject] != want || count[bus.AgentTasksPipelineCancelSubject] != want || want == 0 && len(count) != 0 {
				t.Errorf("subscriptions = %v, want %d on each subject of a build", count, want)
			}
		})
	}
}

// TestManualStartFollowsTheSandbox runs the start check and the supervisor that
// the runner wires, over a real bus and a real database.
func TestManualStartFollowsTheSandbox(t *testing.T) {
	object := func(kind, namespace, name string, spec map[string]any) *unstructured.Unstructured {
		meta := map[string]any{"name": name, "uid": name + "-uid"}
		if namespace != "" {
			meta["namespace"] = namespace
		}
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "varroa.dev/v1alpha1", "kind": kind, "metadata": meta, "spec": spec,
		}}
	}
	for _, tc := range []struct {
		name string
		// status is the answer of the operator. Nil means that no operator answers.
		status *sandboxapi.StatusReply
		want   starts.Outcome
		state  agent.SessionState
		reason agent.SkipReason
	}{
		{"a ready sandbox", &sandboxapi.StatusReply{OK: true, Ready: true}, starts.Created, agent.StateRunning, ""},
		{"a relay error", nil, starts.Skipped, agent.StateSkipped, agent.SkipSandboxUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, _ := testdb.FreshDB(t)
			t.Setenv("VARROA_AGENT_TASKS", "1")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			srv, err := server.NewServer(&server.Options{Port: -1})
			if err != nil {
				t.Fatal(err)
			}
			srv.Start()
			defer srv.Shutdown()
			if !srv.ReadyForConnections(5 * time.Second) {
				t.Fatal("the NATS server did not start")
			}
			conn, err := bus.Connect(srv.ClientURL())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			answer := func(verb string, reply any) {
				data, err := json.Marshal(reply)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := conn.ServeRequestsConcurrently("operator.core.sandbox."+verb, "", 4, func([]byte) []byte { return data }); err != nil {
					t.Fatal(err)
				}
			}
			if tc.status != nil {
				answer(sandboxapi.VerbStatus, tc.status)
				answer(sandboxapi.VerbStart, sandboxapi.StartReply{OK: true})
			}
			pg, err := agentstore.FromPool(ctx, pool, agentstore.Options{})
			if err != nil {
				t.Fatal(err)
			}
			dyn := fakeTaskClient(
				object("Tenant", "", "tenant-a", map[string]any{
					"namespaces": []any{"ns-a"}, "pipelines": map[string]any{"profile": "p", "agentNamespace": "ns-a"},
				}),
				object("AgentTask", "ns-a", "review", map[string]any{
					"tenantRef": map[string]any{"name": "tenant-a"}, "command": []any{"run"}, "outputs": map[string]any{},
					"image": "registry.example.com/agent@sha256:" + strings.Repeat("a", 64),
				}),
			)
			ready := &sandboxrelay.Ready{Relay: &sandboxrelay.Relay{Conn: conn}, Cluster: "core"}
			tasks, err := startAgentTasks(ctx, dyn, pg, conn, nil, ready, []byte("key"), "pod-a", "core", nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(10 * time.Second); !tasks.supervisor.Cache.Synced(); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the task cache did not sync")
				}
			}
			row, got, err := tasks.creator.Create(ctx, startreq.StartRequest{
				Namespace: "ns-a", Name: "review", Tenant: "tenant-a", TenantUID: "tenant-a-uid", TriggerType: "manual", TriggerKey: "manual:1",
			}, starts.Facts{})
			if err != nil || got != tc.want || row.State != tc.state || row.SkipReason != tc.reason {
				t.Fatalf("start = %q, %s %s, %v; want %q, %s %s", got, row.State, row.SkipReason, err, tc.want, tc.state, tc.reason)
			}
			if tc.status == nil {
				return
			}
			go tasks.supervisor.Run(ctx)
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				row, err := pg.GetSession(ctx, row.ID)
				if err != nil {
					t.Fatal(err)
				}
				if row.TaskReport().StartedAt != nil && row.LeaseOwner == "pod-a" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the supervisor did not start the run: %+v", row)
				}
			}
		})
	}
}
