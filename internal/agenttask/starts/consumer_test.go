package starts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type fakeMsg struct {
	acks, terms int
	nak         time.Duration
}

func (m *fakeMsg) Ack() error                         { m.acks++; return nil }
func (m *fakeMsg) Term() error                        { m.terms++; return nil }
func (m *fakeMsg) NakWithDelay(d time.Duration) error { m.nak = d; return nil }

type fakeCreator struct {
	outcome Outcome
	err     error
	got     []startreq.StartRequest
}

func (c *fakeCreator) Create(_ context.Context, r startreq.StartRequest, _ Facts) (agent.Session, Outcome, error) {
	c.got = append(c.got, r)
	return agent.Session{}, c.outcome, c.err
}

func TestHandle(t *testing.T) {
	raw, err := json.Marshal(request("cron:1"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		data    []byte
		creator fakeCreator
		want    fakeMsg
	}{
		{"created", raw, fakeCreator{outcome: Created}, fakeMsg{acks: 1}},
		{"skipped", raw, fakeCreator{outcome: Skipped}, fakeMsg{acks: 1}},
		{"dropped", raw, fakeCreator{outcome: Dropped}, fakeMsg{acks: 1}},
		{"no JSON", []byte("{"), fakeCreator{}, fakeMsg{terms: 1}},
		{"store down", raw, fakeCreator{err: errors.New("down")}, fakeMsg{nak: 60 * time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var msg fakeMsg
			Handler{Creator: &tc.creator, Logger: quiet}.Handle(context.Background(), &msg, tc.data)
			if msg != tc.want {
				t.Errorf("message = %+v, want %+v", msg, tc.want)
			}
		})
	}
}

// waitFor polls cond for at most 10 seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("no %s in 10 seconds", what)
}

// TestRunCreatesOneRow sends one request through the stream, and then the same
// trigger key again with another message id, as a redelivery does.
func TestRunCreatesOneRow(t *testing.T) {
	f := newFixture(t)
	srv, err := server.NewServer(&server.Options{Port: -1, JetStream: true, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	t.Cleanup(srv.Shutdown)
	if !srv.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats server did not start")
	}
	conn, err := bus.Connect(srv.ClientURL(), bus.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.EnsureStream(startreq.StreamConfig(1)); err != nil {
		t.Fatal(err)
	}
	// The request waits in the stream before the consumer exists.
	r := request("cron:1")
	if err := startreq.Publish(context.Background(), conn, r); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); Run(ctx, conn, Handler{Creator: f.Creator, Logger: quiet}) }()
	defer func() { cancel(); <-done }()

	rows := func() int {
		page, err := f.PG.ListSessions(context.Background(), store.SessionQuery{Principal: principal})
		if err != nil {
			t.Fatal(err)
		}
		return len(page.Items)
	}
	empty := func() bool {
		info, err := conn.StreamInfo(startreq.StreamName)
		return err == nil && info.State.Msgs == 0
	}
	waitFor(t, "row", func() bool { return rows() == 1 && empty() })
	raw, err := startreq.Encode(r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.PublishJetStream(startreq.Subject(r.Tenant, r.Name), raw); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "acknowledgement", empty)
	if got := rows(); got != 1 {
		t.Errorf("rows = %d after a redelivery, want 1", got)
	}
}

// TestStartConsumerKeepsUnknownRequest gives one message to a replica that does not
// know a part of it, and then the same bytes to a replica that knows the part.
func TestStartConsumerKeepsUnknownRequest(t *testing.T) {
	type newerRequest struct {
		startreq.StartRequest
		Future string `json:"future"`
	}
	raw, err := json.Marshal(newerRequest{request("cron:1"), "private-value"})
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	creator := &fakeCreator{outcome: Created}
	older := Handler{Creator: creator, Logger: slog.New(slog.NewTextHandler(&log, nil))}

	var msg fakeMsg
	older.Handle(context.Background(), &msg, raw)
	if msg != (fakeMsg{nak: 60 * time.Second}) || len(creator.got) != 0 {
		t.Fatalf("the older replica: message %+v, %d starts", msg, len(creator.got))
	}
	if text := log.String(); strings.Count(text, "\n") != 1 || !strings.Contains(text, "level=WARN") ||
		!strings.Contains(text, "ns-a/review") || !strings.Contains(text, "part=future") || strings.Contains(text, "private-value") {
		t.Errorf("log = %q", text)
	}

	// The newer replica reads the part into its own field. The rest is a request
	// that this version knows.
	newer := func(msg Message, data []byte) {
		var r newerRequest
		if err := json.Unmarshal(data, &r); err != nil || r.Future != "private-value" {
			t.Fatalf("request = %+v, %v", r, err)
		}
		known, err := startreq.Encode(r.StartRequest)
		if err != nil {
			t.Fatal(err)
		}
		older.Handle(context.Background(), msg, known)
	}
	msg = fakeMsg{}
	newer(&msg, raw)
	if msg != (fakeMsg{acks: 1}) || len(creator.got) != 1 || creator.got[0].TriggerKey != "cron:1" {
		t.Errorf("the newer replica: message %+v, starts %+v", msg, creator.got)
	}
}

// blockingCreator holds each start until release closes, and it counts the starts.
type blockingCreator struct {
	release chan struct{}
	mu      sync.Mutex
	keys    []string
}

func (c *blockingCreator) Create(_ context.Context, r startreq.StartRequest, _ Facts) (agent.Session, Outcome, error) {
	<-c.release
	c.mu.Lock()
	defer c.mu.Unlock()
	c.keys = append(c.keys, r.TriggerKey)
	return agent.Session{}, Created, nil
}

func (c *blockingCreator) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.keys)
}

// newStreamConn starts an embedded NATS server with JetStream and returns a connection
// to it. The stream of the start requests is not created.
func newStreamConn(t *testing.T) *bus.Conn {
	t.Helper()
	srv, err := server.NewServer(&server.Options{Port: -1, JetStream: true, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	t.Cleanup(srv.Shutdown)
	if !srv.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats server did not start")
	}
	conn, err := bus.Connect(srv.ClientURL(), bus.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	return conn
}

// TestRunHoldsOneMessage runs two consumers over five requests while their starts
// block. Each consumer holds one message, and the other three wait in the stream.
// After the release, each trigger key starts one time.
func TestRunHoldsOneMessage(t *testing.T) {
	conn := newStreamConn(t)
	if err := conn.EnsureStream(startreq.StreamConfig(1)); err != nil {
		t.Fatal(err)
	}
	keys := []string{"cron:1", "cron:2", "cron:3", "cron:4", "cron:5"}
	for _, key := range keys {
		if err := startreq.Publish(context.Background(), conn, request(key)); err != nil {
			t.Fatal(err)
		}
	}
	creator := &blockingCreator{release: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); Run(ctx, conn, Handler{Creator: creator, Logger: quiet}) }()
	}
	t.Cleanup(func() { cancel(); wg.Wait() })

	waitFor(t, "two held messages", func() bool {
		info, err := conn.ConsumerInfo(startreq.StreamName, ConsumerName)
		return err == nil && info.NumAckPending == 2 && info.NumPending == 3
	})
	close(creator.release)
	waitFor(t, "five starts", func() bool { return creator.count() == 5 })
	waitFor(t, "an empty stream", func() bool {
		info, err := conn.StreamInfo(startreq.StreamName)
		return err == nil && info.State.Msgs == 0
	})
	seen := map[string]int{}
	for _, key := range creator.keys {
		seen[key]++
	}
	for _, key := range keys {
		if seen[key] != 1 {
			t.Errorf("trigger key %s started %d times, want 1", key, seen[key])
		}
	}
}

// TestRunWaitsForTheStream checks that the binding fails while the stream is absent,
// and that it succeeds after the stream exists. A message published after that
// reaches the handler.
func TestRunWaitsForTheStream(t *testing.T) {
	conn := newStreamConn(t)
	if _, err := bind(conn, ConsumerConfig()); err == nil {
		t.Fatal("bind answered no error while the stream is absent")
	}
	if err := conn.EnsureStream(startreq.StreamConfig(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := bind(conn, ConsumerConfig()); err != nil {
		t.Fatalf("bind after EnsureStream: %v", err)
	}
	r := request("cron:1")
	if err := startreq.Publish(context.Background(), conn, r); err != nil {
		t.Fatal(err)
	}
	creator := &blockingCreator{release: make(chan struct{})}
	close(creator.release)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); Run(ctx, conn, Handler{Creator: creator, Logger: quiet}) }()
	defer func() { cancel(); <-done }()
	waitFor(t, "the start of the message", func() bool { return creator.count() == 1 })
}

// TestRunConflictsWaitsForTheSubject starts the conflict consumer while the stream holds
// only the start subject. It handles nothing. After the stream takes the conflict
// subject, a published check reaches the handler in less than 5 seconds.
func TestRunConflictsWaitsForTheSubject(t *testing.T) {
	conn := newStreamConn(t)
	narrow := startreq.StreamConfig(1)
	narrow.Subjects = []string{startreq.SubjectWildcard}
	if err := conn.EnsureStream(narrow); err != nil {
		t.Fatal(err)
	}
	got := make(chan startreq.ConflictCheck, 4)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		pull(ctx, conn, ConflictConsumerConfig(), func(_ context.Context, _ Message, data []byte) {
			var c startreq.ConflictCheck
			if err := json.Unmarshal(data, &c); err == nil {
				got <- c
			}
		}, quiet)
	}()
	defer func() { cancel(); <-done }()
	select {
	case c := <-got:
		t.Fatalf("a check was handled before the subject existed: %+v", c)
	case <-time.After(200 * time.Millisecond):
	}
	if err := conn.EnsureStream(startreq.StreamConfig(1)); err != nil {
		t.Fatal(err)
	}
	c := startreq.ConflictCheck{Namespace: "ns-a", Name: "review", Tenant: "tenant-a", TenantUID: "tenant-uid", TaskUID: "uid-1", PullRequest: 58, Target: "target-1"}
	published := time.Now()
	if err := startreq.PublishConflict(context.Background(), conn, c); err != nil {
		t.Fatal(err)
	}
	select {
	case handled := <-got:
		t.Logf("handled %v after the publish", time.Since(published))
		if handled != c {
			t.Errorf("handled %+v, want %+v", handled, c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the check was not handled in 5 seconds after the stream took the subject")
	}
}

// TestConflictWaitDoesNotDelayAStart holds one conflict check in its handler. A start
// request of another Tenant reaches its own handler while that check still waits.
func TestConflictWaitDoesNotDelayAStart(t *testing.T) {
	conn := newStreamConn(t)
	if err := conn.EnsureStream(startreq.StreamConfig(1)); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	held := make(chan struct{}, 1)
	c := startreq.ConflictCheck{Namespace: "ns-a", Name: "review", Tenant: "tenant-a", TenantUID: "tenant-uid", TaskUID: "uid-1", PullRequest: 58, Target: "target-1"}
	if err := startreq.PublishConflict(context.Background(), conn, c); err != nil {
		t.Fatal(err)
	}
	creator := &blockingCreator{release: make(chan struct{})}
	close(creator.release)
	r := request("cron:other-tenant")
	r.Tenant = "tenant-b"
	if err := startreq.Publish(context.Background(), conn, r); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		pull(ctx, conn, ConflictConsumerConfig(), func(context.Context, Message, []byte) {
			held <- struct{}{}
			<-release
		}, quiet)
	}()
	go func() { defer wg.Done(); Run(ctx, conn, Handler{Creator: creator, Logger: quiet}) }()
	t.Cleanup(func() { cancel(); close(release); wg.Wait() })
	<-held
	waitFor(t, "the start of the other Tenant while the check waits", func() bool { return creator.count() == 1 })
}
