package bus

import (
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/bus/bustest"
)

// asyncTestWait bounds each wait of these tests for one event.
const asyncTestWait = 15 * time.Second

type asyncResult struct {
	data []byte
	err  error
}

func startAsync(t *testing.T, c *Conn, subject string, data []byte, timeout time.Duration) chan asyncResult {
	t.Helper()
	out := make(chan asyncResult, 1)
	if err := c.RequestAsync(subject, data, timeout, func(data []byte, err error) { out <- asyncResult{data, err} }); err != nil {
		t.Fatalf("RequestAsync: %v", err)
	}
	return out
}

func waitAsync(t *testing.T, ch chan asyncResult) asyncResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(asyncTestWait):
		t.Fatal("no result")
		return asyncResult{}
	}
}

// TestRequestAsyncKeepsOrder sends 200 pairs: one RequestAsync and then one
// Request on the same subject. The subscriber gets each pair in this order.
func TestRequestAsyncKeepsOrder(t *testing.T) {
	const pairs = 200
	s := startTestServer(t)
	gateway := connectTest(t, s)
	got := make(chan string, 2*pairs)
	if _, err := gateway.Subscribe("test.async.order", func(m *nats.Msg) {
		got <- string(m.Data)
		_ = m.Respond(m.Data)
	}); err != nil {
		t.Fatal(err)
	}
	if err := gateway.NATSConn().Flush(); err != nil {
		t.Fatal(err)
	}
	c := connectTest(t, s)
	for i := range pairs {
		first := startAsync(t, c, "test.async.order", []byte("async"), asyncTestWait)
		if _, err := c.Request("test.async.order", []byte("sync"), asyncTestWait); err != nil {
			t.Fatal(err)
		}
		if a, b := <-got, <-got; a != "async" || b != "sync" {
			t.Fatalf("pair %d arrived as %s, %s", i, a, b)
		}
		if r := waitAsync(t, first); r.err != nil || string(r.data) != "async" {
			t.Fatalf("pair %d: answer %q, %v", i, r.data, r.err)
		}
	}
	bustest.Eventually(t, "a request leaves its subscription", func() bool {
		// The one that remains is the inbox of Request.
		return c.NATSConn().NumSubscriptions() <= 1
	})
}

// TestRequestAsyncNoResponder proves the two results with no answer, and that a
// request that cannot be sent returns its error.
func TestRequestAsyncNoResponder(t *testing.T) {
	s := startTestServer(t)
	c := connectTest(t, s)
	if r := waitAsync(t, startAsync(t, c, "test.async.nobody", nil, asyncTestWait)); !IsNoResponder(r.err) {
		t.Fatalf("no subscriber: err = %v, want no responder", r.err)
	}
	silentSubject(t, c, "test.async.silent")
	if r := waitAsync(t, startAsync(t, c, "test.async.silent", nil, 20*time.Millisecond)); !errors.Is(r.err, nats.ErrTimeout) {
		t.Fatalf("no answer: err = %v, want a timeout", r.err)
	}
	err := c.RequestAsync("test.async.nobody", make([]byte, 2<<20), asyncTestWait, func([]byte, error) {
		t.Error("done ran for a request that was not sent")
	})
	if !errors.Is(err, nats.ErrMaxPayload) {
		t.Fatalf("err = %v, want nats.ErrMaxPayload", err)
	}
}
