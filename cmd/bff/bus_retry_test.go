package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// errRefusedCreate is the error of a bucket create that the bff grants do not
// cover: the request waits for its answer until the JetStream wait ends.
var errRefusedCreate = fmt.Errorf("ensure kv varroa_oauth_flows: %w", context.DeadlineExceeded)

// fakeOpen answers the errors of errs in order, then no error. It counts the
// calls.
type fakeOpen struct {
	errs  []error
	calls int
}

func (f *fakeOpen) open() error {
	f.calls++
	if f.calls <= len(f.errs) {
		return f.errs[f.calls-1]
	}
	return nil
}

const storeName = "the MCP OAuth store"

// TestRetryNoReply checks the bounded wait for a stream or a bucket at BFF start.
func TestRetryNoReply(t *testing.T) {
	t.Run("three refused creates, then the store opens", func(t *testing.T) {
		var buf bytes.Buffer
		f := &fakeOpen{errs: []error{errRefusedCreate, errRefusedCreate, errRefusedCreate}}
		err := retryNoReply(context.Background(), storeName, f.open, time.Minute, time.Millisecond, slog.New(slog.NewTextHandler(&buf, nil)))
		if err != nil {
			t.Fatalf("retryNoReply: %v", err)
		}
		if f.calls != 4 {
			t.Fatalf("%d calls, want 4", f.calls)
		}
		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		if len(lines) != 3 {
			t.Fatalf("log %q; want three lines", buf.String())
		}
		for i, l := range lines {
			if !strings.Contains(l, "level=WARN") || !strings.Contains(l, `msg="the MCP OAuth store is not ready; trying again"`) ||
				!strings.Contains(l, fmt.Sprintf("try=%d", i+1)) || !strings.Contains(l, "context deadline exceeded") {
				t.Fatalf("line %d %q; want the Warn line of try %d with its error", i, l, i+1)
			}
		}
	})

	t.Run("a NATS timeout is tried again", func(t *testing.T) {
		f := &fakeOpen{errs: []error{fmt.Errorf("ensure kv varroa_oauth_grants: %w", nats.ErrTimeout)}}
		if err := retryNoReply(context.Background(), storeName, f.open, time.Minute, time.Millisecond, quietLogger()); err != nil || f.calls != 2 {
			t.Fatalf("err %v after %d calls; want the store after 2", err, f.calls)
		}
	})

	t.Run("another error returns at once", func(t *testing.T) {
		var buf bytes.Buffer
		other := errors.New("ensure kv varroa_oauth_flows: insufficient resources")
		f := &fakeOpen{errs: []error{other}}
		err := retryNoReply(context.Background(), storeName, f.open, time.Minute, time.Millisecond, slog.New(slog.NewTextHandler(&buf, nil)))
		if !errors.Is(err, other) || f.calls != 1 {
			t.Fatalf("err %v after %d calls; want the error after 1", err, f.calls)
		}
		if buf.Len() != 0 {
			t.Fatalf("log %q; want none", buf.String())
		}
	})

	t.Run("no try starts after the wait", func(t *testing.T) {
		f := &fakeOpen{errs: make([]error, 1000)}
		for i := range f.errs {
			f.errs[i] = errRefusedCreate
		}
		const wait, pause = 200 * time.Millisecond, 20 * time.Millisecond
		start := time.Now()
		err := retryNoReply(context.Background(), storeName, f.open, wait, pause, quietLogger())
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err %v; want the refused create", err)
		}
		if f.calls < 2 || f.calls > int(wait/pause)+1 {
			t.Fatalf("%d calls; want 2 to %d", f.calls, int(wait/pause)+1)
		}
		if elapsed > wait+time.Second {
			t.Fatalf("returned after %v; want about %v", elapsed, wait)
		}
	})

	t.Run("an ended context stops the wait", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		f := &fakeOpen{errs: []error{errRefusedCreate, errRefusedCreate}}
		open := func() error {
			cancel()
			return f.open()
		}
		start := time.Now()
		err := retryNoReply(ctx, storeName, open, 10*time.Minute, time.Minute, quietLogger())
		if !errors.Is(err, context.DeadlineExceeded) || f.calls != 1 {
			t.Fatalf("err %v after %d calls; want the refused create after 1", err, f.calls)
		}
		if time.Since(start) > 5*time.Second {
			t.Fatal("the wait did not stop at the end of the context")
		}
	})
}

// TestRetryNoReplyWaitsForTheStreamGrants checks that the BFF makes the start
// stream of the agent tasks when NATS loads the grants after the first try.
func TestRetryNoReplyWaitsForTheStreamGrants(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	options := func(port int, deny ...string) *server.Options {
		return &server.Options{
			Host: "127.0.0.1", Port: port, JetStream: true, StoreDir: dir, NoLog: true, NoSigs: true,
			Users: []*server.User{{Username: "bff", Password: "bff", Permissions: &server.Permissions{
				Publish: &server.SubjectPermission{Allow: []string{">"}, Deny: deny},
			}}},
		}
	}
	srv, err := server.NewServer(options(-1, "$JS.API.STREAM.CREATE."+startreq.StreamName, "$JS.API.STREAM.UPDATE."+startreq.StreamName))
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	t.Cleanup(srv.Shutdown)
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("the NATS server is not ready")
	}
	conn, err := bus.Connect(srv.ClientURL(), bus.Config{Username: "bff", Password: "bff"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)

	tries := 0
	err = retryNoReply(context.Background(), "the agent task start stream", func() error {
		tries++
		err := conn.EnsureStream(startreq.StreamConfig(1))
		if tries == 1 {
			if err := srv.ReloadOptions(options(srv.Addr().(*net.TCPAddr).Port)); err != nil {
				t.Errorf("reload: %v", err)
			}
		}
		return err
	}, grantWait, 10*time.Millisecond, quietLogger())
	if err != nil || tries != 2 {
		t.Fatalf("err %v after %d tries; want the stream after 2", err, tries)
	}
	if _, err := conn.StreamInfo(startreq.StreamName); err != nil {
		t.Fatalf("read the stream: %v", err)
	}
}
