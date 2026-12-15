package bus

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

func TestKVUpdateContext(t *testing.T) {
	s := startTestServer(t)
	c := connectTest(t, s)
	kv, err := c.EnsureKVWithLimits("update", time.Hour, 1<<20, 1024)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	ctx := context.Background()

	r1, err := kv.CreateContext(ctx, "k", []byte("1"))
	if err != nil {
		t.Fatalf("create of a new key: %v", err)
	}

	t.Run("update", func(t *testing.T) {
		r2, err := kv.UpdateContext(ctx, "k", []byte("2"), r1)
		if err != nil || r2 <= r1 {
			t.Fatalf("update at the current revision = %d, %v; want a revision above %d", r2, err, r1)
		}
		v, rev, err := kv.EntryFromLeader(ctx, "k")
		if err != nil || string(v) != "2" || rev != r2 {
			t.Fatalf("leader read = %q, %d, %v; want 2, %d", v, rev, err, r2)
		}
		if _, err := kv.UpdateContext(ctx, "k", []byte("3"), r1); !errors.Is(err, ErrKVRevisionMismatch) {
			t.Fatalf("update at an old revision: %v; want ErrKVRevisionMismatch", err)
		}
	})

	t.Run("create", func(t *testing.T) {
		if _, err := kv.CreateContext(ctx, "k", []byte("x")); !errors.Is(err, ErrKVRevisionMismatch) {
			t.Fatalf("create of a present key: %v; want ErrKVRevisionMismatch", err)
		}
	})

	t.Run("delete and create over the marker", func(t *testing.T) {
		_, rev, err := kv.EntryFromLeader(ctx, "k")
		if err != nil {
			t.Fatalf("leader read: %v", err)
		}
		if err := kv.DeleteContext(ctx, "k", rev-1); !errors.Is(err, ErrKVRevisionMismatch) {
			t.Fatalf("delete at an old revision: %v; want ErrKVRevisionMismatch", err)
		}
		if err := kv.DeleteContext(ctx, "k", rev); err != nil {
			t.Fatalf("delete at the current revision: %v", err)
		}
		r, err := kv.CreateContext(ctx, "k", []byte("4"))
		if err != nil {
			t.Fatalf("create over a delete marker: %v", err)
		}
		v, got, err := kv.EntryFromLeader(ctx, "k")
		if err != nil || string(v) != "4" || got != r {
			t.Fatalf("leader read = %q, %d, %v; want 4, %d", v, got, err, r)
		}
	})

	t.Run("marker read ends", testCreateContextMarkerReadEnds)

	t.Run("stopped server", func(t *testing.T) {
		s.Shutdown()
		calls := map[string]func(context.Context) error{
			"UpdateContext": func(c context.Context) error {
				_, err := kv.UpdateContext(c, "k", []byte("x"), 1)
				return err
			},
			"CreateContext": func(c context.Context) error {
				_, err := kv.CreateContext(c, "new", []byte("x"))
				return err
			},
			"DeleteContext": func(c context.Context) error { return kv.DeleteContext(c, "k", 1) },
		}
		for name, call := range calls {
			dctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			start := time.Now()
			err := call(dctx)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s: %v; want context.DeadlineExceeded", name, err)
			}
			// The call ends at the deadline of the caller, not at defaultWait.
			if elapsed := time.Since(start); elapsed >= defaultWait {
				t.Errorf("%s took %v; want the 100ms deadline", name, elapsed)
			}
		}
	})
}

// testCreateContextMarkerReadEnds proves that a context that ends during the
// delete-marker read of CreateContext gives the context error and not a
// revision mismatch. A server with no JetStream and a responder stand in for
// the stream: the responder answers the create with the error of a present
// key, and nothing answers the read.
func testCreateContextMarkerReadEnds(t *testing.T) {
	srv, err := server.NewServer(&server.Options{Port: -1})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	srv.Start()
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("server not ready")
	}
	t.Cleanup(srv.Shutdown)
	c, err := Connect(srv.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(c.Close)

	nc, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatalf("responder connect: %v", err)
	}
	t.Cleanup(nc.Close)
	if _, err := nc.Subscribe("$KV.marker.k", func(m *nats.Msg) {
		_ = m.Respond([]byte(`{"error":{"code":400,"err_code":10071,"description":"wrong last sequence: 1"}}`))
	}); err != nil {
		t.Fatalf("subscribe the create: %v", err)
	}
	if _, err := nc.Subscribe("$JS.API.STREAM.MSG.GET.KV_marker", func(*nats.Msg) {}); err != nil {
		t.Fatalf("subscribe the read: %v", err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	kv := &KV{js: c.JetStream(), stream: "KV_marker", subjectPrefix: "$KV.marker."}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = kv.CreateContext(ctx, "k", []byte("x"))
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrKVRevisionMismatch) {
		t.Fatalf("CreateContext: %v; want context.DeadlineExceeded and no revision mismatch", err)
	}
}
