package startreq

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

func request() StartRequest {
	return StartRequest{Namespace: "ns-a", Name: "review", Tenant: "tenant-a", TenantUID: "tenant-uid", TriggerType: "webhook", TriggerKey: "webhook:u:1"}
}

func TestKeys(t *testing.T) {
	id := uuid.MustParse("0198f000-0000-7000-8000-000000000001")
	fire := time.Date(2026, 10, 18, 14, 5, 0, 0, time.FixedZone("x", 2*3600))
	for got, want := range map[string]string{
		ManualKey(id):                         "manual:0198f000-0000-7000-8000-000000000001",
		CronKey("u", 2, fire):                 "cron:u:2:2026-10-18T12:05:00Z",
		WebhookKey("u", "d"):                  "webhook:u:d",
		ForgeKey("u", "d"):                    "forge:u:d",
		PlatformKey("u", "run.failed", "a/b"): "platform:u:run.failed:a/b",
		Subject("tenant-a", "review"):         "agenttasks.start.tenant-a.review",
		MsgID(""):                             "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestManualID(t *testing.T) {
	id := uuid.MustParse("0198f000-0000-7000-8000-000000000001")
	for key, want := range map[string]string{ManualKey(id): id.String(), CronKey("u", 0, time.Now()): "", WebhookKey("u", "manual:x"): "", "": ""} {
		if got := ManualID(key); got != want {
			t.Errorf("ManualID(%q) = %q, want %q", key, got, want)
		}
	}
}

func TestEncode(t *testing.T) {
	r := request()
	r.TenantUID = ""
	if _, err := Encode(r); err == nil {
		t.Error("an empty Tenant UID gave no error")
	}
	r = request()
	r.Inputs = map[string]any{"body": strings.Repeat("a", maxMessage)}
	if _, err := Encode(r); !errors.Is(err, ErrTooLarge) {
		t.Errorf("error = %v, want ErrTooLarge", err)
	}
	r.Inputs = map[string]any{"b": "x<y>"}
	raw, err := Encode(r)
	if err != nil {
		t.Fatal(err)
	}
	if text := string(raw); !strings.Contains(text, "<y>") {
		t.Errorf("encoded = %s", text)
	}
	var back StartRequest
	if err := json.Unmarshal(raw, &back); err != nil || back.TenantUID != "tenant-uid" {
		t.Errorf("decoded = %+v, %v", back, err)
	}
}

// TestPublish proves that the server accepts the stream config, that it accepts
// the largest request, and that one trigger key gives one message.
func TestPublish(t *testing.T) {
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
	if err := conn.EnsureStream(StreamConfig(conn.Replicas())); err != nil {
		t.Fatal(err)
	}
	r := request()
	r.Inputs = map[string]any{"body": ""}
	raw, err := Encode(r)
	if err != nil {
		t.Fatal(err)
	}
	r.Inputs["body"] = strings.Repeat("a", maxMessage-headerReserve-len(raw))
	for range 2 {
		if err := Publish(context.Background(), conn, r); err != nil {
			t.Fatal(err)
		}
	}
	info, err := conn.StreamInfo(StreamName)
	if err != nil {
		t.Fatal(err)
	}
	if info.State.Msgs != 1 {
		t.Errorf("messages = %d, want 1", info.State.Msgs)
	}
	cfg := info.Config
	if cfg.Retention != nats.WorkQueuePolicy || cfg.MaxAge != time.Hour || cfg.MaxMsgSize != 128<<10 || cfg.Duplicates != 5*time.Minute ||
		!slices.Equal(cfg.Subjects, []string{SubjectWildcard, ConflictWildcard}) {
		t.Errorf("stream config = %+v", cfg)
	}
	c := ConflictCheck{Tenant: "tenant-a", Name: "fix", TaskUID: "uid-1", PullRequest: 58, Target: "main-2"}
	for _, target := range []string{"main-2", "main-2", "main-3"} {
		c.Target = target
		if err := PublishConflict(context.Background(), conn, c); err != nil {
			t.Fatal(err)
		}
	}
	if info, err := conn.StreamInfo(StreamName); err != nil || info.State.Msgs != 3 {
		t.Errorf("messages = %d, %v; want one start and two checks", info.State.Msgs, err)
	}
	r.Inputs["body"] = strings.Repeat("a", maxMessage)
	if err := Publish(context.Background(), conn, r); !errors.Is(err, ErrTooLarge) {
		t.Errorf("error = %v, want ErrTooLarge", err)
	}
}

// TestStreamCapturesNoRequestSubject checks the real filters of the stream against the
// core NATS subjects of the agent tasks. A stream that holds one of them would store a
// token reply, or answer the recorder in place of the runner.
func TestStreamCapturesNoRequestSubject(t *testing.T) {
	for _, filter := range StreamConfig(1).Subjects {
		for _, subject := range []string{bus.AgentTasksTokenSubject, bus.AgentTasksPipelineStartSubject, bus.AgentTasksPipelineCancelSubject} {
			if server.SubjectsCollide(filter, subject) {
				t.Errorf("the filter %q captures %q", filter, subject)
			}
		}
	}
}
