package starts

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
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
