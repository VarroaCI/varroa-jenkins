package main

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"k8s.io/apimachinery/pkg/runtime"
	dynfake "k8s.io/client-go/dynamic/fake"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/bus/bustest"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/cache"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/triggers"
)

// TestConsumerKeepsTheRowsOfTheCacheSync publishes one activity row while the runner
// waits for the object cache. The handoff gets that row only after the wait ends.
func TestConsumerKeepsTheRowsOfTheCacheSync(t *testing.T) {
	srv, err := server.NewServer(&server.Options{Port: -1, JetStream: true, StoreDir: t.TempDir()})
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
	if err := conn.EnsureStream(&nats.StreamConfig{Name: triggers.StreamName, Subjects: []string{"activity.>"}}); err != nil {
		t.Fatal(err)
	}

	waiting, synced := make(chan struct{}), make(chan struct{})
	logger := slog.New(slog.DiscardHandler)
	deps := &runnerDeps{
		conn: conn, logger: logger,
		objs: cache.New(dynfake.NewSimpleDynamicClient(runtime.NewScheme()), "varroa-system", logger),
		waitSynced: func(ctx context.Context) bool {
			close(waiting)
			select {
			case <-synced:
				return true
			case <-ctx.Done():
				return false
			}
		},
	}
	var bound atomic.Bool
	deps.startConsumer(t.Context(), &bound, nil)
	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		t.Fatal("the runner did not wait for the object cache")
	}

	// The row has no type, so the handoff acks it and starts no session.
	if _, err := conn.PublishJetStream("activity.core", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	info, err := conn.ConsumerInfo(triggers.StreamName, triggers.ConsumerName)
	if err != nil {
		t.Fatalf("the durable consumer does not exist during the wait: %v", err)
	}
	if info.Delivered.Consumer != 0 || bound.Load() {
		t.Fatalf("during the wait: delivered = %d, bound = %t; want 0, false", info.Delivered.Consumer, bound.Load())
	}
	bustest.Eventually(t, "the row of the wait is not pending", func() bool {
		info, err := conn.ConsumerInfo(triggers.StreamName, triggers.ConsumerName)
		return err == nil && info.NumPending == 1
	})

	close(synced)
	bustest.Eventually(t, "the handoff did not ack the row of the wait", func() bool {
		info, err := conn.ConsumerInfo(triggers.StreamName, triggers.ConsumerName)
		return err == nil && info.AckFloor.Stream == 1
	})
	if !bound.Load() {
		t.Error("the consumer is not bound after the sync")
	}
}
