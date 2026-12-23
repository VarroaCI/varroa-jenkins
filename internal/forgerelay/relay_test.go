package forgerelay

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

// TestRequestDeadline_DefaultIsTimeout checks that a context without a
// deadline gets the given timeout.
func TestRequestDeadline_DefaultIsTimeout(t *testing.T) {
	now := time.Now()
	got := requestDeadline(context.Background(), now, forgeapi.PullRequestTimeout)
	if want := now.Add(forgeapi.PullRequestTimeout); !got.Equal(want) {
		t.Fatalf("deadline %v, want %v", got, want)
	}
}

// TestRequestDeadline_EarlierContextWins checks that an earlier caller
// deadline replaces the given timeout.
func TestRequestDeadline_EarlierContextWins(t *testing.T) {
	now := time.Now()
	want := now.Add(10 * time.Second)
	ctx, cancel := context.WithDeadline(context.Background(), want)
	defer cancel()
	if got := requestDeadline(ctx, now, forgeapi.PullRequestTimeout); !got.Equal(want) {
		t.Fatalf("deadline %v, want %v", got, want)
	}
}

// TestBundleCheck_ReturnsEachCode checks that the caller gets each code of the
// operator and decides itself.
func TestBundleCheck_ReturnsEachCode(t *testing.T) {
	srv, err := server.NewServer(&server.Options{Port: -1})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	t.Cleanup(srv.Shutdown)
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats server did not start")
	}
	operator, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(operator.Close)
	if _, err := operator.Subscribe("operator.core.forge.bundlecheck", func(m *nats.Msg) {
		var req forgeapi.BundleCheckRequest
		if json.Unmarshal(m.Data, &req) != nil || time.Until(req.Deadline) <= 0 {
			req.RunID = "no_deadline"
		}
		// The run id of the test names the code of the reply.
		raw, _ := json.Marshal(forgeapi.BundleCheckReply{Status: forgeapi.Status{OK: req.RunID == "", Code: req.RunID}})
		_ = m.Respond(raw)
	}); err != nil {
		t.Fatal(err)
	}
	if err := operator.Flush(); err != nil {
		t.Fatal(err)
	}
	conn, err := bus.Connect(srv.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	for _, code := range []string{"", forgeapi.CodeBundleInvalid, forgeapi.CodeInternal, forgeapi.CodeForgeUnreachable} {
		reply, err := Relay{Conn: conn}.BundleCheck(context.Background(), "core", forgeapi.BundleCheckRequest{RunID: code})
		if err != nil || reply.Code != code {
			t.Errorf("code %q: reply %+v, error %v", code, reply.Status, err)
		}
	}
}
