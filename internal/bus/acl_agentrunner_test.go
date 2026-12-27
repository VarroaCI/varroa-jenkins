package bus

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

// startAgentRunnerACLServer starts an embedded nats-server with the agentrunner
// and gateway grants that the chart renders with agentTasks.enabled and
// secretsEngine.enabled, the agent task grants of the bff and the operator, the
// agent task and assistant identity grants of the recorder, and an admin user that
// creates the activity stream. The grants match charts/varroa/templates/nats-auth-config.yaml.
func startAgentRunnerACLServer(t *testing.T) *server.Server {
	t.Helper()
	perms := func(pub, sub []string) *server.Permissions {
		return &server.Permissions{
			Publish:   &server.SubjectPermission{Allow: pub},
			Subscribe: &server.SubjectPermission{Allow: sub},
		}
	}
	opts := &server.Options{
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
		Users: []*server.User{
			{
				Username:    "admin",
				Password:    "admin_pass",
				Permissions: perms([]string{">"}, []string{">"}),
			},
			{
				Username: "agentrunner",
				Password: "ar_pass",
				Permissions: perms(
					[]string{
						"agentsessions.>",
						"operator.*.forge.read",
						"operator.*.forge.issue",
						"varroa.recordstore.notes.post",
						"operator.*.sandbox.status",
						"operator.*.sandbox.start",
						"operator.*.sandbox.get",
						"operator.*.sandbox.stop",
						"operator.*.forge.permission",
						"operator.*.forge.pullinfo",
						"operator.*.forge.bundlecheck",
						"operator.*.forge.pullrequest",
						"operator.*.forge.pullupdate",
						"operator.*.forge.reviewinfo",
						"operator.*.forge.mergecheck",
						"$JS.API.INFO",
						"$JS.API.STREAM.INFO.varroa_activity",
						"$JS.API.CONSUMER.CREATE.varroa_activity.>",
						"$JS.API.CONSUMER.DURABLE.CREATE.varroa_activity.>",
						"$JS.API.CONSUMER.INFO.varroa_activity.>",
						"$JS.API.CONSUMER.MSG.NEXT.varroa_activity.>",
						"$JS.ACK.varroa_activity.>",
						"agenttasks.start.>",
						"$JS.API.STREAM.INFO.varroa_agent_tasks",
						"$JS.API.CONSUMER.CREATE.varroa_agent_tasks.>",
						"$JS.API.CONSUMER.DURABLE.CREATE.varroa_agent_tasks.>",
						"$JS.API.CONSUMER.INFO.varroa_agent_tasks.>",
						"$JS.API.CONSUMER.MSG.NEXT.varroa_agent_tasks.>",
						"$JS.ACK.varroa_agent_tasks.>",
						"_INBOX_operator.>",
						"_INBOX_recorder.>",
						"varroa.ledger.identity.*.assistant",
					},
					[]string{"varroa.assistant.control", "_INBOX_agentrunner.>", "agenttasks.token", "agenttasks.pipeline.>"},
				),
			},
			{
				Username: "operator",
				Password: "op_pass",
				Permissions: perms(
					[]string{"$JS.API.INFO", "_INBOX_agentrunner.>", "agenttasks.token"},
					[]string{"operator.>", "_INBOX_operator.>"},
				),
			},
			{
				Username: "recorder",
				Password: "rec_pass",
				Permissions: perms(
					[]string{"$JS.API.INFO", "_INBOX_agentrunner.>", "agenttasks.pipeline.>"},
					[]string{"varroa.ledger.identity.*.assistant", "agentsessions.>", "_INBOX_recorder.>"},
				),
			},
			{
				Username: "bff",
				Password: "bff_pass",
				Permissions: perms(
					[]string{
						"$JS.API.INFO",
						"agenttasks.start.>",
						"agenttasks.conflict.>",
						"$JS.API.STREAM.CREATE.varroa_agent_tasks",
						"$JS.API.STREAM.UPDATE.varroa_agent_tasks",
						"$JS.API.STREAM.INFO.varroa_agent_tasks",
					},
					[]string{"_INBOX_bff.>"},
				),
			},
			{
				Username: "gateway",
				Password: "gw_pass",
				Permissions: perms(
					[]string{"mite.*.*.*.in", "builds.>", "varroa.ledger.claim", "_INBOX_gateway.>"},
					[]string{"mite.*.*.*.desired", "_INBOX_gateway.>"},
				),
			},
		},
	}
	srv, err := server.NewServer(opts)
	if err != nil {
		t.Fatalf("new nats server: %v", err)
	}
	go srv.Start()
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats server did not start")
	}
	t.Cleanup(srv.Shutdown)
	return srv
}

// connectAgentACL connects one user and closes the connection at the test end.
func connectAgentACL(t *testing.T, url, user, pass, inbox string) *Conn {
	t.Helper()
	conn, err := Connect(url, Config{Username: user, Password: pass, InboxPrefix: inbox})
	if err != nil {
		t.Fatalf("connect %s: %v", user, err)
	}
	t.Cleanup(conn.Close)
	return conn
}

// asyncDenial connects as user and returns a function that reports the first
// permissions violation. nats.go delivers a violation through the error handler
// after the server rejects the operation.
func asyncDenial(t *testing.T, url, user, pass string) (*nats.Conn, func() error) {
	t.Helper()
	var mu sync.Mutex
	var first error
	nc, err := nats.Connect(url, nats.UserInfo(user, pass), nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) {
		mu.Lock()
		defer mu.Unlock()
		if first == nil {
			first = err
		}
	}))
	if err != nil {
		t.Fatalf("connect %s: %v", user, err)
	}
	t.Cleanup(nc.Close)
	return nc, func() error {
		mu.Lock()
		defer mu.Unlock()
		return first
	}
}

// agentTriggersConsumer and agentTriggersConfig mirror the durable consumer that
// internal/tenantagent/triggers creates. The bus package cannot import that package.
const agentTriggersConsumer = "agent-triggers"

func agentTriggersConfig() *nats.ConsumerConfig {
	return &nats.ConsumerConfig{
		Durable:       agentTriggersConsumer,
		FilterSubject: "activity.>",
		DeliverPolicy: nats.DeliverNewPolicy,
		AckPolicy:     nats.AckExplicitPolicy,
		AckWait:       60 * time.Second,
		MaxDeliver:    -1,
		MaxAckPending: 256,
	}
}

// TestACL_AgentRunner proves that the agentrunner user reads its own durable
// consumer on the activity stream, and that it cannot publish on activity.* or
// create the stream.
func TestACL_AgentRunner(t *testing.T) {
	srv := startAgentRunnerACLServer(t)
	url := srv.ClientURL()

	admin := connectAgentACL(t, url, "admin", "admin_pass", "_INBOX_admin")
	js, err := admin.NATSConn().JetStream()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.AddStream(&nats.StreamConfig{Name: "varroa_activity", Subjects: []string{"activity.>"}}); err != nil {
		t.Fatalf("admin creates the activity stream: %v", err)
	}

	ar := connectAgentACL(t, url, "agentrunner", "ar_pass", "_INBOX_agentrunner")
	t.Run("bus health probe", func(t *testing.T) {
		if _, err := ar.JetStream().AccountInfo(); err != nil {
			t.Fatalf("AccountInfo: %v", err)
		}
	})
	t.Run("consumer create, fetch, and ack", func(t *testing.T) {
		if err := ar.EnsureConsumer("varroa_activity", agentTriggersConsumer, agentTriggersConfig()); err != nil {
			t.Fatalf("EnsureConsumer: %v", err)
		}
		// The consumer starts at DeliverNew, so the row is published after it.
		if _, err := js.Publish("activity.build.failed", []byte(`{"type":"build.failed"}`)); err != nil {
			t.Fatalf("admin publishes an activity row: %v", err)
		}
		sub, err := ar.PullSubscribe("activity.>", "varroa_activity", agentTriggersConsumer)
		if err != nil {
			t.Fatalf("PullSubscribe: %v", err)
		}
		msgs, err := sub.Fetch(1, nats.MaxWait(5*time.Second))
		if err != nil || len(msgs) != 1 {
			t.Fatalf("Fetch = %d, %v; want one message", len(msgs), err)
		}
		if err := msgs[0].Ack(); err != nil {
			t.Fatalf("Ack: %v", err)
		}
	})

	t.Run("publish on activity is denied", func(t *testing.T) {
		nc, denied := asyncDenial(t, url, "agentrunner", "ar_pass")
		if err := nc.Publish("activity.forged", []byte("x")); err != nil {
			t.Fatalf("Publish itself returns nil on the async path: %v", err)
		}
		nc.Flush()
		time.Sleep(200 * time.Millisecond)
		if denied() == nil {
			t.Fatal("publish on activity.forged was not denied")
		}
	})

	t.Run("stream create is denied", func(t *testing.T) {
		nc, _ := asyncDenial(t, url, "agentrunner", "ar_pass")
		njs, err := nc.JetStream(nats.MaxWait(2 * time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := njs.AddStream(&nats.StreamConfig{Name: "varroa_activity_forged", Subjects: []string{"forged.>"}}); err == nil {
			t.Fatal("agentrunner created a stream")
		}
	})
}

// TestACL_AgentTaskStarts proves that the bff creates and updates the start
// stream, and that the agentrunner publishes to it and reads it but cannot
// create it.
func TestACL_AgentTaskStarts(t *testing.T) {
	url := startAgentRunnerACLServer(t).ClientURL()
	const stream, consumer, subject = "varroa_agent_tasks", "agent-task-starts", "agenttasks.start.tenant-a.review"
	config := &nats.StreamConfig{Name: stream, Subjects: []string{"agenttasks.start.>", "agenttasks.conflict.>"}, Retention: nats.WorkQueuePolicy}

	nc, err := nats.Connect(url, nats.UserInfo("agentrunner", "ar_pass"), nats.CustomInboxPrefix("_INBOX_agentrunner"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := nc.JetStream(nats.MaxWait(2 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.AddStream(config); err == nil {
		t.Fatal("agentrunner created the start stream")
	}

	bff := connectAgentACL(t, url, "bff", "bff_pass", "_INBOX_bff")
	if err := bff.EnsureStream(config); err != nil {
		t.Fatalf("bff creates the stream: %v", err)
	}
	config.MaxAge = time.Hour
	if err := bff.EnsureStream(config); err != nil {
		t.Fatalf("bff updates the stream: %v", err)
	}
	if _, err := bff.PublishJetStream(subject, []byte("{}")); err != nil {
		t.Fatalf("bff publishes: %v", err)
	}

	ar := connectAgentACL(t, url, "agentrunner", "ar_pass", "_INBOX_agentrunner")
	if _, err := ar.PublishJetStream(subject, []byte("{}")); err != nil {
		t.Fatalf("agentrunner publishes: %v", err)
	}
	if _, err := ar.StreamInfo(stream); err != nil {
		t.Fatalf("agentrunner reads the stream state: %v", err)
	}
	if err := ar.EnsureConsumer(stream, consumer, &nats.ConsumerConfig{
		Durable: consumer, FilterSubject: "agenttasks.start.>", AckPolicy: nats.AckExplicitPolicy, AckWait: time.Minute, MaxDeliver: -1,
	}); err != nil {
		t.Fatalf("EnsureConsumer: %v", err)
	}
	sub, err := ar.PullSubscribe("agenttasks.start.>", stream, consumer)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		msgs, err := sub.Fetch(1, nats.MaxWait(5*time.Second))
		if err != nil || len(msgs) != 1 {
			t.Fatalf("Fetch = %d, %v; want one message", len(msgs), err)
		}
		if err := msgs[0].AckSync(); err != nil {
			t.Fatalf("Ack: %v", err)
		}
	}

	// The conflict checks: the BFF publishes them, and the agent runner reads them
	// through its own consumer. The agent runner publishes none.
	const conflictSubject = "agenttasks.conflict.tenant-a.review"
	if _, err := bff.PublishJetStream(conflictSubject, []byte("{}")); err != nil {
		t.Fatalf("bff publishes a conflict check: %v", err)
	}
	if err := ar.EnsureConsumer(stream, "agent-task-conflicts", &nats.ConsumerConfig{
		Durable: "agent-task-conflicts", FilterSubject: "agenttasks.conflict.>", AckPolicy: nats.AckExplicitPolicy, AckWait: 150 * time.Second, MaxDeliver: -1,
	}); err != nil {
		t.Fatalf("EnsureConsumer agent-task-conflicts: %v", err)
	}
	conflicts, err := ar.PullSubscribe("agenttasks.conflict.>", stream, "agent-task-conflicts")
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := conflicts.Fetch(1, nats.MaxWait(5*time.Second))
	if err != nil || len(msgs) != 1 || msgs[0].Subject != conflictSubject {
		t.Fatalf("Fetch conflict = %d, %v; want one check on %s", len(msgs), err, conflictSubject)
	}
	if err := msgs[0].AckSync(); err != nil {
		t.Fatalf("Ack conflict: %v", err)
	}
	denied := make(chan error, 4)
	ar2, err := nats.Connect(url, nats.UserInfo("agentrunner", "ar_pass"), nats.CustomInboxPrefix("_INBOX_agentrunner"),
		nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) { denied <- err }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ar2.Close)
	if err := ar2.Publish(conflictSubject, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	ar2.Flush()
	select {
	case err := <-denied:
		if !strings.Contains(err.Error(), "Permissions Violation") {
			t.Errorf("agentrunner publishes a conflict check: %v, want a permissions violation", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("agentrunner published a conflict check without a denial")
	}
}

// TestACL_GatewayCannotPublishForgeIssue proves the gateway holds no grant on
// the forge issue verb. The issue verb belongs to the BFF and the agent runner.
func TestACL_GatewayCannotPublishForgeIssue(t *testing.T) {
	srv := startAgentRunnerACLServer(t)
	nc, denied := asyncDenial(t, srv.ClientURL(), "gateway", "gw_pass")
	if err := nc.Publish("operator.core.forge.issue", []byte("{}")); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	nc.Flush()
	time.Sleep(200 * time.Millisecond)
	if denied() == nil {
		t.Fatal("gateway published operator.core.forge.issue")
	}
}

// TestACL_Sandbox proves that the agentrunner user publishes each sandbox verb,
// and that the gateway user, which each mite reaches, publishes none.
func TestACL_Sandbox(t *testing.T) {
	srv := startAgentRunnerACLServer(t)
	for _, verb := range []string{"status", "start", "get", "stop"} {
		for _, tc := range []struct {
			user, pass string
			denied     bool
		}{{"agentrunner", "ar_pass", false}, {"gateway", "gw_pass", true}} {
			nc, denied := asyncDenial(t, srv.ClientURL(), tc.user, tc.pass)
			if err := nc.Publish(OperatorSandboxSubject("core", verb), []byte("{}")); err != nil {
				t.Fatalf("Publish: %v", err)
			}
			nc.Flush()
			time.Sleep(200 * time.Millisecond)
			if got := denied() != nil; got != tc.denied {
				t.Errorf("%s publishes sandbox.%s: denied = %v, want %v", tc.user, verb, got, tc.denied)
			}
		}
	}
}

// TestACL_AgentTaskForge proves that the agentrunner user reads the permission of
// a person, a pull request, and the text of a review, asks for a bundle check and a
// push, and that only the BFF tier can ask for a review comment.
func TestACL_AgentTaskForge(t *testing.T) {
	srv := startAgentRunnerACLServer(t)
	for _, tc := range []struct {
		user, pass, verb string
		denied           bool
	}{
		{"agentrunner", "ar_pass", "permission", false},
		{"agentrunner", "ar_pass", "pullinfo", false},
		{"agentrunner", "ar_pass", "bundlecheck", false},
		{"agentrunner", "ar_pass", "pullrequest", false},
		{"agentrunner", "ar_pass", "pullupdate", false},
		{"agentrunner", "ar_pass", "reviewinfo", false},
		{"agentrunner", "ar_pass", "mergecheck", false},
		{"agentrunner", "ar_pass", "review", true},
		{"gateway", "gw_pass", "mergecheck", true},
		{"gateway", "gw_pass", "reviewinfo", true},
		{"gateway", "gw_pass", "bundlecheck", true},
		{"gateway", "gw_pass", "pullrequest", true},
		{"gateway", "gw_pass", "pullupdate", true},
		{"gateway", "gw_pass", "pullinfo", true},
		{"gateway", "gw_pass", "review", true},
	} {
		t.Run(tc.user+" "+tc.verb, func(t *testing.T) {
			nc, denied := asyncDenial(t, srv.ClientURL(), tc.user, tc.pass)
			if err := nc.Publish(OperatorForgeSubject("core", tc.verb), []byte("{}")); err != nil {
				t.Fatalf("Publish: %v", err)
			}
			nc.Flush()
			time.Sleep(200 * time.Millisecond)
			if got := denied() != nil; got != tc.denied {
				t.Errorf("%s publishes forge.%s: denied = %v, want %v", tc.user, tc.verb, got, tc.denied)
			}
		})
	}
}

// TestACL_AgentTaskToken proves that the operator asks for a token and gets the
// reply of the agentrunner, and that no other user can ask.
func TestACL_AgentTaskToken(t *testing.T) {
	url := startAgentRunnerACLServer(t).ClientURL()
	ar := connectAgentACL(t, url, "agentrunner", "ar_pass", "_INBOX_agentrunner")
	if _, err := ar.ServeRequests(AgentTasksTokenSubject, "agent-task-token", func([]byte) []byte { return []byte("reply") }); err != nil {
		t.Fatal(err)
	}
	op := connectAgentACL(t, url, "operator", "op_pass", "_INBOX_operator")
	msg, err := op.Request(AgentTasksTokenSubject, []byte("{}"), 5*time.Second)
	if err != nil || string(msg.Data) != "reply" {
		t.Fatalf("operator asks for a token: %v", err)
	}
	for user, pass := range map[string]string{"bff": "bff_pass", "gateway": "gw_pass", "agentrunner": "ar_pass"} {
		nc, denied := asyncDenial(t, url, user, pass)
		if err := nc.Publish(AgentTasksTokenSubject, []byte("{}")); err != nil {
			t.Fatalf("Publish: %v", err)
		}
		nc.Flush()
		time.Sleep(200 * time.Millisecond)
		if denied() == nil {
			t.Errorf("%s published on %s", user, AgentTasksTokenSubject)
		}
	}
}

// aclDenied connects as user, runs op, and reports whether the server denied it. The
// client stores a violation before it reads the answer to the flush, so no wait is needed.
func aclDenied(t *testing.T, url, user, pass string, op func(*nats.Conn) error) bool {
	t.Helper()
	nc, _ := asyncDenial(t, url, user, pass)
	if err := op(nc); err != nil {
		t.Fatalf("%s: %v", user, err)
	}
	if err := nc.FlushTimeout(5 * time.Second); err != nil && !errors.Is(err, nats.ErrPermissionViolation) {
		t.Fatalf("%s: flush: %v", user, err)
	}
	return errors.Is(nc.LastError(), nats.ErrPermissionViolation)
}

// TestPipelineSubjectsACL proves that the recorder alone asks for a start and a cancel,
// that the agentrunner alone reads and answers them, and that the recorder reads the
// session notices and sends none.
func TestPipelineSubjectsACL(t *testing.T) {
	url := startAgentRunnerACLServer(t).ClientURL()
	subjects := []string{AgentTasksPipelineStartSubject, AgentTasksPipelineCancelSubject}
	passwords := map[string]string{"recorder": "rec_pass", "agentrunner": "ar_pass", "gateway": "gw_pass", "bff": "bff_pass", "operator": "op_pass"}
	publish := func(subject string) func(*nats.Conn) error {
		return func(nc *nats.Conn) error { return nc.Publish(subject, []byte("{}")) }
	}
	subscribe := func(subject string) func(*nats.Conn) error {
		return func(nc *nats.Conn) error { _, err := nc.SubscribeSync(subject); return err }
	}
	check := func(user, what string, op func(*nats.Conn) error, want bool) {
		t.Helper()
		if got := aclDenied(t, url, user, passwords[user], op); got != want {
			t.Errorf("%s %s: denied = %v, want %v", user, what, got, want)
		}
	}

	t.Run("the recorder asks and one runner answers", func(t *testing.T) {
		replies := make(chan struct{}, 4)
		for range 2 {
			ar := connectAgentACL(t, url, "agentrunner", "ar_pass", "_INBOX_agentrunner")
			for _, subject := range subjects {
				if _, err := ar.ServeRequests(subject, "agentrunner", func([]byte) []byte {
					replies <- struct{}{}
					return []byte("reply of " + subject)
				}); err != nil {
					t.Fatal(err)
				}
			}
		}
		rec := connectAgentACL(t, url, "recorder", "rec_pass", "_INBOX_recorder")
		for _, subject := range subjects {
			msg, err := rec.Request(subject, []byte("{}"), 5*time.Second)
			if err != nil || string(msg.Data) != "reply of "+subject {
				t.Fatalf("the recorder asks on %s: %v", subject, err)
			}
		}
		if got := len(replies); got != len(subjects) {
			t.Errorf("the two replicas handled %d requests, want %d", got, len(subjects))
		}
	})

	t.Run("no other user asks", func(t *testing.T) {
		for _, user := range []string{"gateway", "bff", "operator", "agentrunner"} {
			for _, subject := range subjects {
				check(user, "publishes "+subject, publish(subject), true)
			}
		}
	})

	t.Run("only the runner reads the requests", func(t *testing.T) {
		for user := range passwords {
			check(user, "subscribes agenttasks.pipeline.>", subscribe("agenttasks.pipeline.>"), user != "agentrunner")
		}
	})

	t.Run("the recorder reads the session notices and sends none", func(t *testing.T) {
		const notice = "agentsessions.core.payments"
		check("recorder", "subscribes agentsessions.>", subscribe("agentsessions.>"), false)
		check("recorder", "publishes "+notice, publish(notice), true)
		check("recorder", "publishes agenttasks.start.payments.fix", publish("agenttasks.start.payments.fix"), true)
		check("recorder", "publishes "+AgentTasksTokenSubject, publish(AgentTasksTokenSubject), true)
	})

	t.Run("the runner answers in the inbox of the recorder", func(t *testing.T) {
		check("agentrunner", "publishes _INBOX_recorder.x", publish("_INBOX_recorder.x"), false)
	})
}
