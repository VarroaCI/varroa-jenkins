package bus

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/bus/bustest"
)

const identityWait = 10 * time.Second

func TestLedgerIdentitySubject(t *testing.T) {
	for _, kind := range []string{IdentityKindCell, IdentityKindOperator, IdentityKindAssistant} {
		subject := LedgerIdentitySubject("member-b", kind)
		if want := "varroa.ledger.identity.member-b." + kind; subject != want {
			t.Errorf("subject %q, want %q", subject, want)
		}
		if cluster, got, ok := ParseLedgerIdentitySubject(subject); !ok || cluster != "member-b" || got != kind {
			t.Errorf("parse %q: %q, %q, %v", subject, cluster, got, ok)
		}
	}
	for _, subject := range []string{
		"varroa.ledger.identity.core", "varroa.ledger.identity..cell", "varroa.ledger.identity.core.admin",
		"varroa.ledger.identity.core.cell.x", "varroa.ledger.claim", "",
	} {
		if _, _, ok := ParseLedgerIdentitySubject(subject); ok {
			t.Errorf("%q is an identity subject", subject)
		}
	}
}

// identityAnswerer answers with the subject on each identity subject of the
// fleet, as the recorder does.
func identityAnswerer(t *testing.T, conn *Conn, kinds ...string) {
	t.Helper()
	for _, kind := range kinds {
		r, err := conn.ServeSubjectRequests(LedgerIdentitySubject("*", kind), "recorder", 4,
			func(subject string, _ []byte, _ time.Time) []byte { return []byte(subject) })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.Unsubscribe() })
	}
}

// waitDenied runs op and waits for the permissions violation of the server that
// names subject.
func waitDenied(t *testing.T, url, user, pass, subject string, op func(*nats.Conn) error) {
	t.Helper()
	nc, denied := asyncDenial(t, url, user, pass)
	if err := op(nc); err != nil {
		t.Fatal(err)
	}
	if err := nc.FlushTimeout(identityWait); err != nil {
		t.Fatal(err)
	}
	bustest.Eventually(t, user+" is not denied on "+subject, func() bool {
		err := denied()
		return err != nil && strings.Contains(strings.ToLower(err.Error()), strings.ToLower(subject))
	})
}

// startIdentityACLServer starts a server with the grants of the chart that a
// request of the gateway, the operator, or the BFF needs. The agent runner has
// its own server, startAgentRunnerACLServer.
func startIdentityACLServer(t *testing.T) *server.Server {
	t.Helper()
	user := func(name, pass string, pub, sub []string) *server.User {
		return &server.User{Username: name, Password: pass, Permissions: &server.Permissions{
			Publish:   &server.SubjectPermission{Allow: append(pub, "$JS.API.INFO")},
			Subscribe: &server.SubjectPermission{Allow: append(sub, "_INBOX_"+name+".>")},
		}}
	}
	srv, err := server.NewServer(&server.Options{
		Port: -1, JetStream: true, StoreDir: t.TempDir(),
		Users: []*server.User{
			user("gateway", "gw_pass", []string{"varroa.ledger.identity.*.cell"}, nil),
			user("operator", "op_pass", []string{"varroa.ledger.identity.*.operator"}, nil),
			user("bff", "bff_pass", []string{"varroa.ledger.identity.*.assistant"}, nil),
			user("recorder", "rec_pass",
				[]string{"_INBOX_gateway.>", "_INBOX_operator.>", "_INBOX_bff.>", "_INBOX_agentrunner.>"},
				[]string{"varroa.ledger.identity.*.cell", "varroa.ledger.identity.*.operator", "varroa.ledger.identity.*.assistant"}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	t.Cleanup(srv.Shutdown)
	if !srv.ReadyForConnections(identityWait) {
		t.Fatal("nats server not ready")
	}
	return srv
}

func TestIdentityACL(t *testing.T) {
	kinds := []string{IdentityKindCell, IdentityKindOperator, IdentityKindAssistant}
	url := startIdentityACLServer(t).ClientURL()
	identityAnswerer(t, connectAgentACL(t, url, "recorder", "rec_pass", "_INBOX_recorder"), kinds...)
	users := map[string]struct{ pass, kind string }{
		"gateway":  {"gw_pass", IdentityKindCell},
		"operator": {"op_pass", IdentityKindOperator},
		"bff":      {"bff_pass", IdentityKindAssistant},
	}
	for user, own := range users {
		t.Run(user, func(t *testing.T) {
			conn := connectAgentACL(t, url, user, own.pass, "_INBOX_"+user)
			subject := LedgerIdentitySubject("core", own.kind)
			msg, err := conn.Request(subject, []byte("{}"), identityWait)
			if err != nil || string(msg.Data) != subject {
				t.Fatalf("the own request: %v", err)
			}
			for _, kind := range kinds {
				subject := LedgerIdentitySubject("core", kind)
				if kind != own.kind {
					waitDenied(t, url, user, own.pass, subject, func(nc *nats.Conn) error {
						return nc.Publish(subject, []byte("{}"))
					})
				}
				waitDenied(t, url, user, own.pass, subject, func(nc *nats.Conn) error {
					_, err := nc.Subscribe(subject, func(*nats.Msg) {})
					return err
				})
			}
		})
	}

	t.Run("agentrunner", func(t *testing.T) {
		url := startAgentRunnerACLServer(t).ClientURL()
		identityAnswerer(t, connectAgentACL(t, url, "recorder", "rec_pass", "_INBOX_recorder"), IdentityKindAssistant)
		runner := connectAgentACL(t, url, "agentrunner", "ar_pass", "_INBOX_agentrunner")
		own := LedgerIdentitySubject("core", IdentityKindAssistant)
		if _, err := runner.Request(own, []byte("{}"), identityWait); err != nil {
			t.Fatalf("the own request: %v", err)
		}
		for _, kind := range []string{IdentityKindCell, IdentityKindOperator} {
			subject := LedgerIdentitySubject("core", kind)
			waitDenied(t, url, "agentrunner", "ar_pass", subject, func(nc *nats.Conn) error {
				return nc.Publish(subject, []byte("{}"))
			})
		}
	})
}

// TestIdentityReachesNoStream makes each stream of the bus and a key-value
// bucket, and sends requests of each kind with good and with bad reply subjects.
func TestIdentityReachesNoStream(t *testing.T) {
	srv, err := server.NewServer(&server.Options{Port: -1, JetStream: true, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	t.Cleanup(srv.Shutdown)
	if !srv.ReadyForConnections(identityWait) {
		t.Fatal("nats server not ready")
	}
	conn, err := Connect(srv.ClientURL(), Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	js := conn.JetStream()
	for i, filter := range streamSubjectFilters {
		if strings.HasPrefix(filter, "$") {
			continue
		}
		if _, err := js.AddStream(&nats.StreamConfig{Name: fmt.Sprintf("s%d", i), Subjects: []string{filter}, Storage: nats.MemoryStorage}); err != nil {
			t.Fatalf("stream %s: %v", filter, err)
		}
	}
	if _, err := js.CreateKeyValue(&nats.KeyValueConfig{Bucket: "bucket", Storage: nats.MemoryStorage}); err != nil {
		t.Fatal(err)
	}
	kinds := []string{IdentityKindCell, IdentityKindOperator, IdentityKindAssistant}
	var ran atomic.Int64
	for _, kind := range kinds {
		r, err := conn.ServeSubjectRequests(LedgerIdentitySubject("*", kind), "recorder", 4,
			func(string, []byte, time.Time) []byte { ran.Add(1); return []byte("answer") })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.Unsubscribe() })
	}
	// The requester chooses the subject of the answer. Each of these is in a
	// stream, or is the inbox of a user that cannot ask for the kind.
	refused := []string{
		"activity.x", "activity._INBOX_gateway.x", "runs.core.x", "builds.core.x", "varroa.x", "mite.core.x", "events.brood.x",
		"$JS.API.INFO", "$KV.bucket.x", "agenttasks.start.x", "_INBOX.x", "_INBOX_recorder.x", "_INBOX_gateway",
		"_INBOX_gatewayx.y", "_INBOX_gateway.>",
	}
	want := int64(0)
	for _, kind := range kinds {
		subject := LedgerIdentitySubject("core", kind)
		if err := conn.nc.Publish(subject, []byte("{}")); err != nil {
			t.Fatal(err)
		}
		for _, reply := range refused {
			if err := conn.nc.PublishRequest(subject, reply, []byte("{}")); err != nil {
				t.Fatal(err)
			}
		}
		for other, prefixes := range identityInboxes {
			for _, prefix := range prefixes {
				inbox := prefix + "test-" + kind
				answers, err := conn.nc.SubscribeSync(inbox)
				if err != nil {
					t.Fatal(err)
				}
				if err := conn.nc.PublishRequest(subject, inbox, []byte("{}")); err != nil {
					t.Fatal(err)
				}
				if other == kind {
					want++
					if _, err := answers.NextMsg(identityWait); err != nil {
						t.Errorf("%s with the inbox %s: %v", kind, inbox, err)
					}
				}
			}
		}
	}
	// One subscription delivers in order, so each refused request came before
	// the last answer of its kind or the flush.
	if err := conn.nc.FlushTimeout(identityWait); err != nil {
		t.Fatal(err)
	}
	for _, kind := range kinds {
		want++
		inbox := identityInboxes[kind][0] + "last"
		answers, err := conn.nc.SubscribeSync(inbox)
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.nc.PublishRequest(LedgerIdentitySubject("core", kind), inbox, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := answers.NextMsg(identityWait); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
	}
	if ran.Load() != want {
		t.Errorf("the handler ran %d times, want %d", ran.Load(), want)
	}
	n := 0
	for info := range js.Streams() {
		n++
		if info.State.Msgs != 0 {
			t.Errorf("the stream %s holds %d messages", info.Config.Name, info.State.Msgs)
		}
	}
	if n < 7 {
		t.Errorf("%d streams, want each stream and the bucket", n)
	}
}

// TestIdentityInboxes compares the table with the list that the chart test reads.
func TestIdentityInboxes(t *testing.T) {
	var got []string
	for kind, prefixes := range identityInboxes {
		for _, prefix := range prefixes {
			got = append(got, kind+" "+prefix+">\n")
		}
	}
	slices.Sort(got)
	want, err := os.ReadFile("testdata/identity-inboxes.txt")
	if err != nil {
		t.Fatal(err)
	}
	if text := strings.Join(got, ""); text != string(want) {
		t.Errorf("the table is\n%s\nand the list for the chart is\n%s", text, want)
	}
}

func TestIdentityReplyAllowed(t *testing.T) {
	const cell = "varroa.ledger.identity.core.cell"
	for _, tc := range []struct {
		subject, reply string
		want           bool
	}{
		{cell, "_INBOX_gateway.a.b", true},
		{cell, "_INBOX_gateway.", false},
		{cell, "_INBOX_gateway.*", false},
		{cell, "_INBOX_operator.a", false},
		{"varroa.ledger.claim", "_INBOX_gateway.a", false},
	} {
		if got := identityReplyAllowed(tc.subject, tc.reply); got != tc.want {
			t.Errorf("%s with the reply subject %q: %v, want %v", tc.subject, tc.reply, got, tc.want)
		}
	}
}

func TestServeSubjectRequests(t *testing.T) {
	const wildcard, one, two = "varroa.ledger.identity.*.cell", "varroa.ledger.identity.core.cell", "varroa.ledger.identity.member-b.cell"
	gateway := func(d *responderServer) *Conn {
		return connectAgentACL(t, d.URL(), bustest.ClientUser, bustest.ClientPassword, "_INBOX_gateway")
	}

	t.Run("subject and arrival", func(t *testing.T) {
		d := startResponderServer(t)
		before := time.Now()
		var arrivals atomic.Int64
		r, err := d.restricted().ServeSubjectRequests(wildcard, "recorder", 2, func(subject string, data []byte, arrived time.Time) []byte {
			if !arrived.Before(before) && !arrived.After(time.Now()) {
				arrivals.Add(1)
			}
			if string(data) == "quiet" {
				return nil
			}
			return []byte(subject + " " + string(data))
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Unsubscribe() }()
		client := gateway(d)
		for _, subject := range []string{one, two} {
			msg, err := client.Request(subject, []byte("x"), identityWait)
			if err != nil || string(msg.Data) != subject+" x" {
				t.Errorf("%s: %v", subject, err)
			}
		}
		if _, err := client.Request(one, []byte("quiet"), 200*time.Millisecond); !errors.Is(err, nats.ErrTimeout) {
			t.Errorf("a nil answer: %v, want a timeout", err)
		}
		if arrivals.Load() != 3 {
			t.Errorf("%d good times of arrival, want 3", arrivals.Load())
		}
	})

	t.Run("limit", func(t *testing.T) {
		d := startResponderServer(t)
		slots := newRequestSlots(2)
		release := make(chan struct{})
		started := make(chan struct{}, 8)
		var running, peak atomic.Int64
		// The time of the start, less the time of arrival, is the wait of a
		// request. Both come from one monotonic clock.
		waits := make(chan time.Duration, 8)
		r, err := d.restricted().serveSubjectRequests(wildcard, "recorder", slots, func(_ string, _ []byte, arrived time.Time) []byte {
			n := running.Add(1)
			defer running.Add(-1)
			if n > peak.Load() {
				peak.Store(n)
			}
			waits <- time.Since(arrived)
			started <- struct{}{}
			<-release
			return []byte("ok")
		}, responderTestBackoff)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Unsubscribe() }()
		client := gateway(d)
		results := make(chan error, 5)
		for range 5 {
			go func() {
				_, err := client.Request(one, nil, identityWait)
				results <- err
			}()
		}
		for range 2 {
			<-started
		}
		// Each request has arrived, and three of them wait.
		bustest.Eventually(t, "the requests do not wait outside the callback", func() bool { return len(slots.known) == 5 })
		if len(started) != 0 {
			t.Error("a request over the limit runs")
		}
		<-waits
		<-waits
		held := 50 * time.Millisecond
		time.Sleep(held)
		close(release)
		for range 5 {
			if err := <-results; err != nil {
				t.Errorf("a request that waited: %v", err)
			}
		}
		if peak.Load() != 2 {
			t.Errorf("%d calls at a time, want 2", peak.Load())
		}
		for range 3 {
			if w := <-waits; w < held {
				t.Errorf("the time of arrival is after the wait: %v", w)
			}
		}
	})

	t.Run("full queue", func(t *testing.T) {
		slots := &requestSlots{running: make(chan struct{}, 1), known: make(chan struct{}, 2)}
		release, ran := make(chan struct{}), make(chan struct{}, 3)
		for range 3 {
			slots.run(func() { <-release; ran <- struct{}{} })
		}
		close(release)
		<-ran
		<-ran
		bustest.Eventually(t, "a call does not end", func() bool { return len(slots.known) == 0 })
		if len(ran) != 0 {
			t.Error("a call over the bound ran")
		}
	})

	t.Run("denied subscription", func(t *testing.T) {
		d := startResponderServer(t, wildcard)
		r, err := d.restricted().serveSubjectRequests(wildcard, "recorder", newRequestSlots(2),
			func(string, []byte, time.Time) []byte { return []byte("ok") }, responderTestBackoff)
		if err != nil {
			t.Fatalf("a denied subscribe is an error: %v", err)
		}
		defer func() { _ = r.Unsubscribe() }()
		client := gateway(d)
		if _, err := client.Request(one, nil, 200*time.Millisecond); err == nil {
			t.Fatal("a denied responder answered")
		}
		d.setDeny()
		bustest.Eventually(t, "the responder does not subscribe again", func() bool {
			_, err := client.Request(one, nil, 200*time.Millisecond)
			return err == nil
		})
	})
}
