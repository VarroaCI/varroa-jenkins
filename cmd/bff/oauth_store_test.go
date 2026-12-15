package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	oauthstore "github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// errRefusedCreate is the error of a bucket create that the bff grants do not
// cover: the request waits for its answer until the JetStream wait ends.
var errRefusedCreate = fmt.Errorf("ensure kv varroa_oauth_flows: %w", context.DeadlineExceeded)

// fakeOpen answers the errors of errs in order, then a store. It counts the
// calls.
type fakeOpen struct {
	errs  []error
	calls int
}

func (f *fakeOpen) open() (*oauthstore.Store, error) {
	f.calls++
	if f.calls <= len(f.errs) {
		return nil, f.errs[f.calls-1]
	}
	return &oauthstore.Store{}, nil
}

// TestOpenOAuthStore checks the bounded wait for the OAuth store at BFF
// start.
func TestOpenOAuthStore(t *testing.T) {
	t.Run("three refused creates, then the store opens", func(t *testing.T) {
		var buf bytes.Buffer
		f := &fakeOpen{errs: []error{errRefusedCreate, errRefusedCreate, errRefusedCreate}}
		st, err := openOAuthStore(context.Background(), f.open, time.Minute, time.Millisecond, slog.New(slog.NewTextHandler(&buf, nil)))
		if err != nil || st == nil {
			t.Fatalf("openOAuthStore = %v, %v; want a store", st, err)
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
		if _, err := openOAuthStore(context.Background(), f.open, time.Minute, time.Millisecond, quietLogger()); err != nil || f.calls != 2 {
			t.Fatalf("err %v after %d calls; want the store after 2", err, f.calls)
		}
	})

	t.Run("another error returns at once", func(t *testing.T) {
		var buf bytes.Buffer
		other := errors.New("ensure kv varroa_oauth_flows: insufficient resources")
		f := &fakeOpen{errs: []error{other}}
		_, err := openOAuthStore(context.Background(), f.open, time.Minute, time.Millisecond, slog.New(slog.NewTextHandler(&buf, nil)))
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
		_, err := openOAuthStore(context.Background(), f.open, wait, pause, quietLogger())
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
		open := func() (*oauthstore.Store, error) {
			cancel()
			return f.open()
		}
		start := time.Now()
		_, err := openOAuthStore(ctx, open, 10*time.Minute, time.Minute, quietLogger())
		if !errors.Is(err, context.DeadlineExceeded) || f.calls != 1 {
			t.Fatalf("err %v after %d calls; want the refused create after 1", err, f.calls)
		}
		if time.Since(start) > 5*time.Second {
			t.Fatal("the wait did not stop at the end of the context")
		}
	})
}
