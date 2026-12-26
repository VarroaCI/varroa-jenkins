package mite

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// TestBusHandler_OnJenkinsActivity verifies that OnJenkinsActivity builds
// a correct bus.ActivityPayload with source:"jenkins", name==controller,
// event==type, and the Jenkins fields, and that nothing is published to
// events.brood. It also covers the dispatch path from server.go's type-switch.
func TestBusHandler_OnJenkinsActivity(t *testing.T) {
	t.Parallel()

	ns := startNATS(t)
	busConn, err := bus.Connect(ns.ClientURL())
	if err != nil {
		t.Fatalf("bus connect: %v", err)
	}
	t.Cleanup(busConn.Close)

	// Subscribe to capture published events on activity subjects and brood.
	var mu sync.Mutex
	var activityPayloads []bus.ActivityPayload

	sub, err := busConn.NATSConn().Subscribe("activity.>", func(msg *nats.Msg) {
		var p bus.ActivityPayload
		if err := json.Unmarshal(msg.Data, &p); err != nil {
			return
		}
		mu.Lock()
		activityPayloads = append(activityPayloads, p)
		mu.Unlock()
	})
	if err != nil {
		t.Fatalf("subscribe activity: %v", err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	// Subscribe to events.brood to verify nothing lands there.
	var broodMu sync.Mutex
	var broodCount int
	broodSub, err := busConn.NATSConn().Subscribe("events.brood", func(msg *nats.Msg) {
		broodMu.Lock()
		broodCount++
		broodMu.Unlock()
	})
	if err != nil {
		t.Fatalf("subscribe brood: %v", err)
	}
	t.Cleanup(func() { _ = broodSub.Unsubscribe() })

	snapshotKV, err := busConn.EnsureKV(bus.KVSnapshotBucket, 0)
	if err != nil {
		t.Fatalf("ensure snapshot kv: %v", err)
	}
	presenceKV, err := busConn.EnsureKV(bus.KVPresenceBucket, 90*time.Second)
	if err != nil {
		t.Fatalf("ensure presence kv: %v", err)
	}

	handler := mustNewBusHandler(t, busConn, snapshotKV, presenceKV)
	handler.Logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	t.Cleanup(handler.Close)

	evt := &mitev1.JenkinsActivityEvent{
		Type:        "build.started",
		Actor:       "alice",
		Message:     "Build #42 started",
		ItemPath:    "team-a/my-job",
		BuildNumber: 42,
		Result:      "",
		URL:         "job/my-job/42/",
		Timestamp:   "2024-06-01T12:00:00Z",
	}

	handler.OnJenkinsActivity("my-controller", "my-namespace", evt)

	// Allow async publish to settle.
	time.Sleep(200 * time.Millisecond)

	mu.Lock()
	payloads := make([]bus.ActivityPayload, len(activityPayloads))
	copy(payloads, activityPayloads)
	mu.Unlock()

	if len(payloads) == 0 {
		t.Fatal("expected at least one activity payload")
	}

	p := payloads[len(payloads)-1] // the last one should be our Jenkins event

	if p.Source != "jenkins" {
		t.Errorf("Source = %q, want %q", p.Source, "jenkins")
	}
	if p.Name != "my-controller" {
		t.Errorf("Name = %q, want %q", p.Name, "my-controller")
	}
	if p.Controller != "my-controller" {
		t.Errorf("Controller = %q, want %q", p.Controller, "my-controller")
	}
	if p.Namespace != "my-namespace" {
		t.Errorf("Namespace = %q, want %q", p.Namespace, "my-namespace")
	}
	if p.Event != "build.started" {
		t.Errorf("Event = %q, want %q", p.Event, "build.started")
	}
	if p.Type != "build.started" {
		t.Errorf("Type = %q, want %q", p.Type, "build.started")
	}
	if p.Actor != "alice" {
		t.Errorf("Actor = %q, want %q", p.Actor, "alice")
	}
	if p.Message != "Build #42 started" {
		t.Errorf("Message = %q, want %q", p.Message, "Build #42 started")
	}
	if p.ItemPath != "team-a/my-job" {
		t.Errorf("ItemPath = %q, want %q", p.ItemPath, "team-a/my-job")
	}
	if p.BuildNumber != 42 {
		t.Errorf("BuildNumber = %d, want %d", p.BuildNumber, 42)
	}
	if p.Result != "" {
		t.Errorf("Result = %q, want %q", p.Result, "")
	}
	if p.URL != "job/my-job/42/" {
		t.Errorf("URL = %q, want %q", p.URL, "job/my-job/42/")
	}
	if p.Timestamp != "2024-06-01T12:00:00Z" {
		t.Errorf("Timestamp = %q, want %q", p.Timestamp, "2024-06-01T12:00:00Z")
	}

	// Verify nothing published to events.brood.
	broodMu.Lock()
	fc := broodCount
	broodMu.Unlock()
	if fc != 0 {
		t.Errorf("published %d events to events.brood, want 0", fc)
	}
}

// TestDispatchRoutesToOnJenkinsActivity asserts that server.go's CommandStream
// read loop routes a MiteMessage_JenkinsActivity to OnJenkinsActivity with the
// stream identity. It sends the message over a real gRPC stream.
func TestDispatchRoutesToOnJenkinsActivity(t *testing.T) {
	rec, lis, certAuth := startRecordingGateway(t)
	rec.jenkinsActivityCh = make(chan recordedJenkinsActivity, 4)

	name, ns := "actctl", "actns"
	gconn := dialWithMiteCert(t, lis.Addr().String(), certAuth, name, ns)
	stream, err := mitev1.NewMiteClient(gconn).CommandStream(context.Background())
	if err != nil {
		t.Fatalf("command stream: %v", err)
	}
	if err := stream.Send(&mitev1.MiteMessage{
		Message: &mitev1.MiteMessage_Hello{
			Hello: &mitev1.Hello{ControllerName: name, Namespace: ns, Version: "test-v1"},
		},
	}); err != nil {
		t.Fatalf("send hello: %v", err)
	}

	want := &mitev1.JenkinsActivityEvent{
		Type:    "build.completed",
		Actor:   "bob",
		Message: "Build #7 completed",
	}
	if err := stream.Send(&mitev1.MiteMessage{
		Message: &mitev1.MiteMessage_JenkinsActivity{JenkinsActivity: want},
	}); err != nil {
		t.Fatalf("send jenkins activity: %v", err)
	}

	select {
	case got := <-rec.jenkinsActivityCh:
		if got.name != name || got.ns != ns {
			t.Errorf("OnJenkinsActivity identity = (%q, %q), want (%q, %q)", got.name, got.ns, name, ns)
		}
		if got.evt.Type != want.Type || got.evt.Message != want.Message {
			t.Errorf("OnJenkinsActivity event = %+v, want %+v", got.evt, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for OnJenkinsActivity")
	}
}

// recordingHandler implements StreamHandler to record calls.
type recordingHandler struct {
	// superseded flips this handler's connection identity from the test
	// goroutine while the server's read loop is running, so it has to be
	// atomic to stay race-clean.
	superseded            atomic.Bool
	jenkinsActivityCalled bool
	jenkinsActivityName   string
	jenkinsActivityNS     string
	jenkinsActivityEvt    *mitev1.JenkinsActivityEvent
	secretEventCh         chan recordedSecretEvent

	// logChunkCh and tailAckCh carry every OnLogChunk/OnTailAck call, so a
	// test driving the real gRPC dispatch can wait on them instead of
	// racing a plain field against the server's read-loop goroutine.
	logChunkCh chan recordedLogChunk
	tailAckCh  chan recordedTailAck

	// jenkinsActivityCh carries every OnJenkinsActivity call for the same reason.
	jenkinsActivityCh chan recordedJenkinsActivity
}

// recordedJenkinsActivity is one OnJenkinsActivity call captured by recordingHandler.
type recordedJenkinsActivity struct {
	name string
	ns   string
	evt  *mitev1.JenkinsActivityEvent
}

// recordedLogChunk is one OnLogChunk call captured by recordingHandler.
type recordedLogChunk struct {
	name  string
	ns    string
	chunk *mitev1.LogChunk
}

// recordedTailAck is one OnTailAck call captured by recordingHandler.
type recordedTailAck struct {
	name string
	ns   string
	ack  *mitev1.TailAck
}

func (r *recordingHandler) OnConnect(_, _, _ string, _ interface{}, _ Sender) int64 {
	return 0
}
func (r *recordingHandler) OnHeartbeat(_, _ string, _ *mitev1.Heartbeat)                     {}
func (r *recordingHandler) OnSnapshot(_, _ string, _ *mitev1.StateSnapshot)                  {}
func (r *recordingHandler) OnCommandResult(_, _ string, _ *mitev1.CommandResult)             {}
func (r *recordingHandler) OnTokenRefreshRequest(_, _ string, _ *mitev1.TokenRefreshRequest) {}
func (r *recordingHandler) OnObservabilityReport(_, _ string, _ *mitev1.ObservabilityReport) {}
func (r *recordingHandler) OnContentResponse(_ string, _ *mitev1.ContentResponse)            {}
func (r *recordingHandler) OnJenkinsActivity(name, ns string, evt *mitev1.JenkinsActivityEvent) {
	r.jenkinsActivityCalled = true
	r.jenkinsActivityName = name
	r.jenkinsActivityNS = ns
	r.jenkinsActivityEvt = evt
	if r.jenkinsActivityCh != nil {
		r.jenkinsActivityCh <- recordedJenkinsActivity{name: name, ns: ns, evt: evt}
	}
}
func (r *recordingHandler) OnPluginInventory(_, _ string, _ *mitev1.PluginInventory) {}
func (r *recordingHandler) IsCurrentConnection(_, _ string, _ int64) bool {
	return !r.superseded.Load()
}
func (r *recordingHandler) OnDisconnect(_, _ string, _ int64) {}
func (r *recordingHandler) OnBuildEvent(_, _ string, _ int64, _ *mitev1.BuildEvent) error {
	return nil
}
func (r *recordingHandler) OnClaimRequest(_, _ string, _ int64, _ *mitev1.ClaimRequest, _ Sender) {}
func (r *recordingHandler) OnLogChunk(name, ns string, chunk *mitev1.LogChunk) {
	if r.logChunkCh != nil {
		r.logChunkCh <- recordedLogChunk{name: name, ns: ns, chunk: chunk}
	}
}
func (r *recordingHandler) OnTailAck(name, ns string, ack *mitev1.TailAck) {
	if r.tailAckCh != nil {
		r.tailAckCh <- recordedTailAck{name: name, ns: ns, ack: ack}
	}
}
func (r *recordingHandler) OnCrossTenantRequest(_, _ string, _ int64, _ *mitev1.CrossTenantRequest, _ Sender) {
}

func (r *recordingHandler) OnIdentityRequest(_, _ string, _ int64, _ *mitev1.IdentityRequest, _ Sender) {
}

func (r *recordingHandler) OnSecretEvent(name, ns string, evt *mitev1.SecretEvent) {
	if r.secretEventCh != nil {
		r.secretEventCh <- recordedSecretEvent{name: name, ns: ns, evt: evt}
	}
}

// recordedSecretEvent is one OnSecretEvent call.
type recordedSecretEvent struct {
	name, ns string
	evt      *mitev1.SecretEvent
}

func (r *recordingHandler) OnRunStateChunk(_, _ string, _ *mitev1.RunStateChunk) {}

func (r *recordingHandler) OnRunStateRequest(_, _ string, _ *mitev1.RunStateRequest, _ Sender) {}

// Ensure recordingHandler implements StreamHandler.
var _ StreamHandler = (*recordingHandler)(nil)

// TestJenkinsActivity_AntiSpoof verifies that the controller/namespace in the
// published payload come from the handler args (mTLS stream identity), not from
// the event payload. Even if the event body claims a different controller, the
// published payload should reflect the handler args.
func TestJenkinsActivity_AntiSpoof(t *testing.T) {
	t.Parallel()

	ns := startNATS(t)
	busConn, err := bus.Connect(ns.ClientURL())
	if err != nil {
		t.Fatalf("bus connect: %v", err)
	}
	t.Cleanup(busConn.Close)

	var mu sync.Mutex
	var lastPayload bus.ActivityPayload

	sub, err := busConn.NATSConn().Subscribe("activity.>", func(msg *nats.Msg) {
		var p bus.ActivityPayload
		if err := json.Unmarshal(msg.Data, &p); err != nil {
			return
		}
		mu.Lock()
		lastPayload = p
		mu.Unlock()
	})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	snapshotKV, err := busConn.EnsureKV(bus.KVSnapshotBucket, 0)
	if err != nil {
		t.Fatalf("ensure snapshot kv: %v", err)
	}
	presenceKV, err := busConn.EnsureKV(bus.KVPresenceBucket, 90*time.Second)
	if err != nil {
		t.Fatalf("ensure presence kv: %v", err)
	}

	handler := mustNewBusHandler(t, busConn, snapshotKV, presenceKV)
	handler.Logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	t.Cleanup(handler.Close)

	// Event payload claims a different controller (spoof attempt).
	evt := &mitev1.JenkinsActivityEvent{
		Type:     "build.completed",
		ItemPath: "other-ctrl/job",
		URL:      "http://other-ctrl/job/1/",
	}

	// Handler args are the mTLS stream identity.
	handler.OnJenkinsActivity("real-controller", "real-namespace", evt)

	time.Sleep(200 * time.Millisecond)

	mu.Lock()
	p := lastPayload
	mu.Unlock()

	if p.Controller != "real-controller" {
		t.Errorf("Controller = %q, want %q (mTLS identity)", p.Controller, "real-controller")
	}
	if p.Namespace != "real-namespace" {
		t.Errorf("Namespace = %q, want %q (mTLS identity)", p.Namespace, "real-namespace")
	}
	if p.Name != "real-controller" {
		t.Errorf("Name = %q, want %q", p.Name, "real-controller")
	}
	if p.ItemPath != "other-ctrl/job" {
		t.Errorf("ItemPath = %q, want %q (event field should be preserved)", p.ItemPath, "other-ctrl/job")
	}
}

// TestBusHandler_OnJenkinsActivity_AckedPublisherStoresEvent checks that a
// Jenkins event reaches the activity stream through the ack-mode publisher.
func TestBusHandler_OnJenkinsActivity_AckedPublisherStoresEvent(t *testing.T) {
	t.Parallel()

	ns := startNATS(t)
	busConn, err := bus.Connect(ns.ClientURL())
	if err != nil {
		t.Fatalf("bus connect: %v", err)
	}
	t.Cleanup(busConn.Close)

	if err := busConn.EnsureStream(&nats.StreamConfig{
		Name:     bus.ActivityStreamName,
		Subjects: []string{"activity.>"},
		Storage:  nats.MemoryStorage,
	}); err != nil {
		t.Fatalf("ensure activity stream: %v", err)
	}
	snapshotKV, err := busConn.EnsureKV(bus.KVSnapshotBucket, 0)
	if err != nil {
		t.Fatalf("ensure snapshot kv: %v", err)
	}
	presenceKV, err := busConn.EnsureKV(bus.KVPresenceBucket, 90*time.Second)
	if err != nil {
		t.Fatalf("ensure presence kv: %v", err)
	}

	pub := activity.NewAckedPublisher(bus.DefaultCluster, busConn, activity.AckedOptions{})
	handler, err := NewBusHandler(noop.NewMeterProvider(), bus.DefaultCluster, busConn, snapshotKV, presenceKV, pub)
	if err != nil {
		t.Fatalf("NewBusHandler: %v", err)
	}
	t.Cleanup(handler.Close)

	handler.OnJenkinsActivity("my-controller", "my-namespace", &mitev1.JenkinsActivityEvent{
		Type:      "build.started",
		Timestamp: "2024-06-01T12:00:00Z",
	})
	pub.Close(time.Second)

	subj := bus.ActivitySubject(bus.DefaultCluster, "my-namespace", "my-controller")
	msg, err := busConn.JetStream().GetLastMsg(bus.ActivityStreamName, subj)
	if err != nil {
		t.Fatalf("stored activity event on %s: %v", subj, err)
	}
	var p bus.ActivityPayload
	if err := json.Unmarshal(msg.Data, &p); err != nil {
		t.Fatalf("decode stored event: %v", err)
	}
	if p.Source != "jenkins" {
		t.Errorf("Source = %q, want %q", p.Source, "jenkins")
	}
}
