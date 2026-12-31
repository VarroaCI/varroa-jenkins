package transport

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

func startNATS(t *testing.T) *server.Server {
	t.Helper()
	s, err := server.NewServer(&server.Options{Port: -1, JetStream: true, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatalf("new nats server: %v", err)
	}
	s.Start()
	if !s.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats server not ready")
	}
	t.Cleanup(s.Shutdown)
	return s
}

func newBusTransport(t *testing.T, s *server.Server) *BusTransport {
	t.Helper()
	conn, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("bus connect: %v", err)
	}
	t.Cleanup(conn.Close)
	snap, err := conn.EnsureKV(bus.KVSnapshotBucket, 5*time.Minute)
	if err != nil {
		t.Fatalf("snapshot kv: %v", err)
	}
	pres, err := conn.EnsureKV(bus.KVPresenceBucket, 90*time.Second)
	if err != nil {
		t.Fatalf("presence kv: %v", err)
	}
	return NewBusTransport(bus.DefaultCluster, conn, snap, pres)
}

// Send delivers the command as a request to the gateway subscriber and
// stores no copy in JetStream: no KV bucket and no stream holds it.
func TestBusTransport_SendRequestsGatewayAndStoresNothing(t *testing.T) {
	s := startNATS(t)
	tr := newBusTransport(t, s)
	ctx := context.Background()

	gw, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("gateway connect: %v", err)
	}
	t.Cleanup(gw.Close)
	got := make(chan []byte, 1)
	sub, err := gw.Subscribe(bus.MiteDesiredSubject(bus.DefaultCluster, "ns", "c1"), func(m *nats.Msg) {
		got <- m.Data
		_ = m.Respond(nil)
	})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	// The server must register the subscription before the request.
	if err := gw.NATSConn().Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	msg := &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_DesiredState{
		DesiredState: &mitev1.DesiredStateCommand{DesiredStateHash: "v1", ItemsYaml: "password: s3cr3t"},
	}}
	if err := tr.Send(ctx, "ns", "c1", msg); err != nil {
		t.Fatalf("send: %v", err)
	}

	var op mitev1.OperatorMessage
	if err := json.Unmarshal(<-got, &op); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if ds := op.GetDesiredState(); ds == nil || ds.DesiredStateHash != "v1" {
		t.Fatalf("gateway received %+v, want hash v1", ds)
	}

	js, err := gw.NATSConn().JetStream()
	if err != nil {
		t.Fatalf("jetstream: %v", err)
	}
	if _, err := js.KeyValue("mite_desired"); !errors.Is(err, nats.ErrBucketNotFound) {
		t.Fatalf("mite_desired bucket lookup: err=%v, want ErrBucketNotFound", err)
	}
	if name, err := js.StreamNameBySubject(bus.MiteDesiredSubject(bus.DefaultCluster, "ns", "c1")); err == nil {
		t.Fatalf("stream %q captures the desired-state subject", name)
	}
}

// Send with no gateway subscriber answers ErrMiteUnreachable at once.
func TestBusTransport_SendNoResponderReturnsErrMiteUnreachable(t *testing.T) {
	tr := newBusTransport(t, startNATS(t))
	start := time.Now()
	err := tr.Send(context.Background(), "ns", "nobody", &mitev1.OperatorMessage{
		Message: &mitev1.OperatorMessage_DesiredState{DesiredState: &mitev1.DesiredStateCommand{}},
	})
	if !errors.Is(err, ErrMiteUnreachable) {
		t.Fatalf("send err = %v, want ErrMiteUnreachable", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("send took %v; a missing responder must fail at once", time.Since(start))
	}
}

// Send refuses a command above the NATS max payload and names its size.
func TestBusTransport_SendOversizeNamesTheSize(t *testing.T) {
	tr := newBusTransport(t, startNATS(t))
	msg := &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_DesiredState{
		DesiredState: &mitev1.DesiredStateCommand{ItemsYaml: strings.Repeat("x", 1100*1024)},
	}}
	err := tr.Send(context.Background(), "ns", "c1", msg)
	if !errors.Is(err, nats.ErrMaxPayload) {
		t.Fatalf("send err = %v, want nats.ErrMaxPayload", err)
	}
	if errors.Is(err, ErrMiteUnreachable) {
		t.Fatalf("send err = %v; an oversize command is not an unreachable mite", err)
	}
	if !strings.Contains(err.Error(), "above the NATS max payload") {
		t.Errorf("send err = %q, want the size message", err)
	}
}

// Connected/Info read the real presence record (not time.Now()).
func TestBusTransport_PresenceInfo(t *testing.T) {
	tr := newBusTransport(t, startNATS(t))

	if tr.Connected("ns", "c1") {
		t.Fatal("should not be connected before presence write")
	}
	hb := time.Now().Add(-30 * time.Second).Truncate(time.Second)
	ce := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	p, err := json.Marshal(bus.Presence{Version: "2.4", LastHeartbeat: hb, CertExpiry: ce})
	if err != nil {
		t.Fatalf("marshal presence: %v", err)
	}
	if err := tr.presenceKV.Put(bus.PresenceKey(bus.DefaultCluster, "ns", "c1"), p); err != nil {
		t.Fatalf("put presence: %v", err)
	}

	if !tr.Connected("ns", "c1") {
		t.Fatal("should be connected after presence write")
	}
	info, ok, err := tr.Info("ns", "c1")
	if err != nil || !ok || info.Version != "2.4" || !info.LastHeartbeat.Equal(hb) || !info.CertExpiry.Equal(ce) {
		t.Fatalf("Info mismatch: info=%+v ok=%v err=%v", info, ok, err)
	}
	if info.ReadLoop != "" || !info.ReadLoopSince.IsZero() {
		t.Errorf("Info ReadLoop = %q since %s for a record with no read-loop note, want none", info.ReadLoop, info.ReadLoopSince)
	}
}

// TestPresenceSilentOpenStream asserts that both presence readers report a
// record of a silent open stream: Info carries StreamOpen and the state of
// the gateway read loop, and Connected answers false, because the heartbeat
// is stale.
func TestPresenceSilentOpenStream(t *testing.T) {
	s := startNATS(t)
	tr := newBusTransport(t, s)
	m := newBusReadModel(t, s)
	since := time.Now().Add(-3 * time.Minute).Truncate(time.Second)
	silent, err := json.Marshal(bus.Presence{Version: "2.4", LastHeartbeat: time.Now().Add(-2 * bus.PresenceStaleAfter),
		StreamOpen: true, ReadLoop: "log_chunk", ReadLoopSince: since})
	if err != nil {
		t.Fatalf("marshal presence: %v", err)
	}
	if err := tr.presenceKV.Put(bus.PresenceKey(bus.DefaultCluster, "ns", "c1"), silent); err != nil {
		t.Fatalf("put presence: %v", err)
	}

	for _, reader := range []struct {
		name string
		info func() (MiteInfo, bool, error)
		conn func() bool
	}{
		{"operator", func() (MiteInfo, bool, error) { return tr.Info("ns", "c1") }, func() bool { return tr.Connected("ns", "c1") }},
		{"read model", func() (MiteInfo, bool, error) { return m.Info("ns", "c1") }, func() bool { return m.Connected("ns", "c1") }},
	} {
		info, ok, err := reader.info()
		if err != nil || !ok || !info.StreamOpen || !info.HeartbeatStale(time.Now()) {
			t.Errorf("%s: Info = %+v ok=%v err=%v, want a stale record with StreamOpen", reader.name, info, ok, err)
		}
		if info.ReadLoop != "log_chunk" || !info.ReadLoopSince.Equal(since) {
			t.Errorf("%s: Info ReadLoop = %q since %s, want log_chunk since %s", reader.name, info.ReadLoop, info.ReadLoopSince, since)
		}
		if reader.conn() {
			t.Errorf("%s: Connected = true for a silent open stream", reader.name)
		}
	}
}

// TestBusTransport_InfoMissingRecord asserts that a key with no record is a
// clean miss: no error, so the caller can count it as a lost presence.
func TestBusTransport_InfoMissingRecord(t *testing.T) {
	tr := newBusTransport(t, startNATS(t))
	_, ok, err := tr.Info("ns", "absent")
	if ok || err != nil {
		t.Fatalf("Info on a missing record = ok %v err %v, want false and nil", ok, err)
	}
}

// TestBusTransport_InfoReadError asserts that a failed KV read is reported
// as an error, not as a missing record.
func TestBusTransport_InfoReadError(t *testing.T) {
	tr := newBusTransport(t, startNATS(t))
	tr.conn.Close()
	_, ok, err := tr.Info("ns", "c1")
	if ok || err == nil {
		t.Fatalf("Info after close = ok %v err %v, want false and an error", ok, err)
	}
}

// TestBusTransport_InfoDecodeError asserts that an undecodable record is
// reported as an error.
func TestBusTransport_InfoDecodeError(t *testing.T) {
	tr := newBusTransport(t, startNATS(t))
	if err := tr.presenceKV.Put(bus.PresenceKey(bus.DefaultCluster, "ns", "c1"), []byte("not-json")); err != nil {
		t.Fatalf("put presence: %v", err)
	}
	_, ok, err := tr.Info("ns", "c1")
	if ok || err == nil {
		t.Fatalf("Info on a bad record = ok %v err %v, want false and an error", ok, err)
	}
}

// TestBusTransport_InfoReadsFromStreamLeader asserts that Info reads the
// presence record through the stream leader, not a direct get, so a stale
// replica never answers it.
func TestBusTransport_InfoReadsFromStreamLeader(t *testing.T) {
	s := startNATS(t)
	tr := newBusTransport(t, s)
	key := bus.PresenceKey(bus.DefaultCluster, "ns", "c1")
	if err := tr.presenceKV.Put(key, []byte(`{"version":"2.4"}`)); err != nil {
		t.Fatalf("put presence: %v", err)
	}

	mon, err := nats.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("monitor connect: %v", err)
	}
	t.Cleanup(mon.Close)
	leader, err := mon.SubscribeSync("$JS.API.STREAM.MSG.GET.KV_mite_presence")
	if err != nil {
		t.Fatalf("subscribe leader: %v", err)
	}
	direct, err := mon.SubscribeSync("$JS.API.DIRECT.GET.KV_mite_presence.>")
	if err != nil {
		t.Fatalf("subscribe direct: %v", err)
	}
	if err := mon.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	info, ok, err := tr.Info("ns", "c1")
	if err != nil || !ok || info.Version != "2.4" {
		t.Fatalf("Info = %+v ok=%v err=%v, want version 2.4", info, ok, err)
	}
	if _, err := leader.NextMsg(2 * time.Second); err != nil {
		t.Fatalf("Info sent no leader request: %v", err)
	}
	if _, err := direct.NextMsg(200 * time.Millisecond); err == nil {
		t.Fatal("Info sent a direct get")
	}
}

// TestBusTransport_InfoDeletedRecordIsMissing asserts that a record the
// gateway deleted on disconnect reads as a clean miss.
func TestBusTransport_InfoDeletedRecordIsMissing(t *testing.T) {
	tr := newBusTransport(t, startNATS(t))
	key := bus.PresenceKey(bus.DefaultCluster, "ns", "c1")
	if err := tr.presenceKV.Put(key, []byte(`{"version":"2.4"}`)); err != nil {
		t.Fatalf("put presence: %v", err)
	}
	if err := tr.presenceKV.Delete(key); err != nil {
		t.Fatalf("delete presence: %v", err)
	}
	_, ok, err := tr.Info("ns", "c1")
	if ok || err != nil {
		t.Fatalf("Info after delete = ok %v err %v, want false and nil", ok, err)
	}
}

// fakeGatewayDesired answers the desired-state request subject of one mite as
// a gateway would. Each request body arrives on the returned channel.
func fakeGatewayDesired(t *testing.T, s *server.Server, ns, name string) <-chan []byte {
	t.Helper()
	gw, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("gateway connect: %v", err)
	}
	t.Cleanup(gw.Close)
	got := make(chan []byte, 8)
	sub, err := gw.Subscribe(bus.MiteDesiredSubject(bus.DefaultCluster, ns, name), func(m *nats.Msg) {
		got <- m.Data
		_ = m.Respond(nil)
	})
	if err != nil {
		t.Fatalf("gateway subscribe: %v", err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	if err := gw.NATSConn().Flush(); err != nil {
		t.Fatalf("gateway flush: %v", err)
	}
	return got
}

// TestBusTransport_TokenRefreshGrant verifies that in bus mode a mite's
// TokenRefreshRequest (published on the mite→operator subject) is answered
// with a freshly minted TokenGrant sent as a core NATS request on the
// desired-state subject. No stream may hold the grant.
func TestBusTransport_TokenRefreshGrant(t *testing.T) {
	s := startNATS(t)
	tr := newBusTransport(t, s)

	// The stream exists, so a stray JetStream publish of the grant would land in it.
	if err := tr.conn.EnsureStream(bus.StreamConfig("varroa")); err != nil {
		t.Fatalf("ensure stream: %v", err)
	}

	called := make(chan string, 1)
	tr.TokenGrantFunc = func(ns, name string) (string, int64, error) {
		called <- ns + "/" + name
		return "minted-token", 4242, nil
	}

	ns, name := "ns", "ctrl"
	granted := fakeGatewayDesired(t, s, ns, name)

	// Create the inbound subscription, then publish a TokenRefreshRequest.
	tr.DrainResults(ns, name)
	data, err := json.Marshal(&mitev1.MiteMessage{
		Message: &mitev1.MiteMessage_TokenRefreshRequest{TokenRefreshRequest: &mitev1.TokenRefreshRequest{}},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	if err := tr.conn.Publish(bus.MiteInSubject(bus.DefaultCluster, ns, name), data); err != nil {
		t.Fatalf("publish request: %v", err)
	}

	select {
	case got := <-called:
		if got != "ns/ctrl" {
			t.Errorf("TokenGrantFunc called with %q, want ns/ctrl", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("TokenGrantFunc was not called for the TokenRefreshRequest")
	}

	select {
	case body := <-granted:
		var om mitev1.OperatorMessage
		if err := json.Unmarshal(body, &om); err != nil {
			t.Fatalf("unmarshal grant: %v", err)
		}
		tg := om.GetTokenGrant()
		if tg == nil || tg.MiteJenkinsToken != "minted-token" || tg.MiteJenkinsTokenExp != 4242 {
			t.Errorf("unexpected token grant: %+v", tg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no TokenGrant reached the desired-state subject")
	}

	info, err := tr.conn.JetStream().StreamInfo(bus.DefaultStreamName)
	if err != nil {
		t.Fatalf("stream info: %v", err)
	}
	if info.State.Msgs != 0 {
		t.Errorf("stream holds %d messages after a token grant, want 0", info.State.Msgs)
	}
	if _, err := tr.conn.JetStream().StreamNameBySubject(bus.MiteDesiredSubject(bus.DefaultCluster, ns, name)); err == nil {
		t.Error("the desired-state subject is captured by a stream")
	}
}

func TestBusTransport_TokenRefreshBeforeSendAnsweredAfterEnsureInbound(t *testing.T) {
	s := startNATS(t)
	tr := newBusTransport(t, s)

	called := make(chan string, 4)
	tr.TokenGrantFunc = func(ns, name string) (string, int64, error) {
		called <- ns + "/" + name
		return "minted-token", 4242, nil
	}

	ns, name := "ns", "ctrl"
	granted := fakeGatewayDesired(t, s, ns, name)

	data, err := json.Marshal(&mitev1.MiteMessage{
		Message: &mitev1.MiteMessage_TokenRefreshRequest{TokenRefreshRequest: &mitev1.TokenRefreshRequest{}},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	publish := func() {
		t.Helper()
		if err := tr.conn.Publish(bus.MiteInSubject(bus.DefaultCluster, ns, name), data); err != nil {
			t.Fatalf("publish request: %v", err)
		}
	}

	// No Send, DrainResults, or EnsureInbound yet: the request has no subscriber.
	publish()
	select {
	case got := <-called:
		t.Fatalf("TokenGrantFunc called before EnsureInbound with %q", got)
	case <-time.After(300 * time.Millisecond):
	}

	tr.EnsureInbound(ns, name)
	publish()
	select {
	case got := <-called:
		if got != "ns/ctrl" {
			t.Errorf("TokenGrantFunc called with %q, want ns/ctrl", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("TokenGrantFunc was not called after EnsureInbound")
	}

	select {
	case body := <-granted:
		var om mitev1.OperatorMessage
		if err := json.Unmarshal(body, &om); err != nil {
			t.Fatalf("unmarshal grant: %v", err)
		}
		if tg := om.GetTokenGrant(); tg == nil || tg.MiteJenkinsToken != "minted-token" {
			t.Errorf("unexpected token grant: %+v", tg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no TokenGrant reached the desired-state subject")
	}

	// A second EnsureInbound keeps the one subscription, so one request yields one grant.
	tr.EnsureInbound(ns, name)
	publish()
	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatal("TokenGrantFunc was not called after the second EnsureInbound")
	}
	select {
	case <-granted:
	case <-time.After(2 * time.Second):
		t.Fatal("no second TokenGrant reached the desired-state subject")
	}
	select {
	case got := <-called:
		t.Errorf("duplicate TokenGrantFunc call %q for one request", got)
	case <-time.After(300 * time.Millisecond):
	}
	select {
	case body := <-granted:
		t.Errorf("duplicate TokenGrant sent: %q", body)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestBusTransport_TokenGrantWithoutGatewayIsDropped verifies that a grant with
// no gateway to confirm it returns at once and keeps no copy in a stream.
func TestBusTransport_TokenGrantWithoutGatewayIsDropped(t *testing.T) {
	tr := newBusTransport(t, startNATS(t))
	if err := tr.conn.EnsureStream(bus.StreamConfig("varroa")); err != nil {
		t.Fatalf("ensure stream: %v", err)
	}
	var logs lockedBuffer
	tr.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	tr.TokenGrantFunc = func(ns, name string) (string, int64, error) {
		return "minted-token", 4242, nil
	}

	start := time.Now()
	tr.handleTokenRefresh("ns", "gone")
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("handleTokenRefresh took %v with no gateway, want under 2s", elapsed)
	}
	if !strings.Contains(logs.String(), "token grant not delivered") {
		t.Errorf("missing drop log, got: %s", logs.String())
	}
	info, err := tr.conn.JetStream().StreamInfo(bus.DefaultStreamName)
	if err != nil {
		t.Fatalf("stream info: %v", err)
	}
	if info.State.Msgs != 0 {
		t.Errorf("stream holds %d messages for a dropped grant, want 0", info.State.Msgs)
	}
}

func TestBusReadModel_NoInboundSubscription(t *testing.T) {
	s := startNATS(t)
	busConn, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("bus connect: %v", err)
	}
	t.Cleanup(busConn.Close)

	snapshotKV, err := busConn.EnsureKV(bus.KVSnapshotBucket, 0)
	if err != nil {
		t.Fatalf("ensure snapshot kv: %v", err)
	}
	presenceKV, err := busConn.EnsureKV(bus.KVPresenceBucket, 90*time.Second)
	if err != nil {
		t.Fatalf("ensure presence kv: %v", err)
	}

	m := NewBusReadModel(bus.DefaultCluster, busConn, snapshotKV, presenceKV)

	ns, name := "ns", "ctrl"

	// EnsureInbound on the read model is a no-op and must not panic.
	NewBusReadModelTransport(m).EnsureInbound(ns, name)

	if m.Connected(ns, name) {
		t.Error("BusReadModel.Connected should not subscribe nor report connected without presence data")
	}
	_, ok, err := m.Info(ns, name)
	if ok || err != nil {
		t.Error("BusReadModel.Info should not subscribe and should find no record")
	}
	snap := m.Snapshot(ns, name)
	if snap != nil {
		t.Error("BusReadModel.Snapshot should not subscribe")
	}
	report := m.ObservabilityReport(ns, name)
	if report != nil {
		t.Error("BusReadModel.ObservabilityReport should not subscribe")
	}
	health := m.Health(ns, name)
	if health != "unreachable" {
		t.Errorf("BusReadModel.Health should be unreachable without data, got %q", health)
	}

	if err := m.PublishSafeRestart(context.Background(), ns, name, &mitev1.ImperativeCommand{
		CommandId: "read-model-test",
		Type:      mitev1.CommandTypeSafeRestart,
	}); err == nil {
		t.Error("BusReadModel.PublishSafeRestart on non-existent stream should have failed (no JetStream stream)")
	}
}

func TestBusReadModelTransport_PublishSafeRestart(t *testing.T) {
	s := startNATS(t)
	busConn, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("bus connect: %v", err)
	}
	t.Cleanup(busConn.Close)

	if err := busConn.EnsureStream(bus.StreamConfig("varroa")); err != nil {
		t.Fatalf("ensure stream: %v", err)
	}

	snapshotKV, err := busConn.EnsureKV(bus.KVSnapshotBucket, 0)
	if err != nil {
		t.Fatalf("ensure snapshot kv: %v", err)
	}
	presenceKV, err := busConn.EnsureKV(bus.KVPresenceBucket, 90*time.Second)
	if err != nil {
		t.Fatalf("ensure presence kv: %v", err)
	}

	model := NewBusReadModel(bus.DefaultCluster, busConn, snapshotKV, presenceKV)
	tr := NewBusReadModelTransport(model)

	ns, name := "ns", "ctrl"
	cmdID := "safe-restart-test-1"
	err = tr.SendImperative(context.Background(), ns, name, &mitev1.ImperativeCommand{
		CommandId: cmdID,
		Type:      mitev1.CommandTypeSafeRestart,
	})
	if err != nil {
		t.Fatalf("BusReadModelTransport.SendImperative: %v", err)
	}

	sub, err := busConn.JetStream().SubscribeSync(bus.MiteOutSubject(bus.DefaultCluster, ns, name))
	if err != nil {
		t.Fatalf("subscribe mite-out: %v", err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	msg, err := sub.NextMsg(2 * time.Second)
	if err != nil {
		t.Fatalf("no safe restart message published to mite-out: %v", err)
	}
	if msg == nil || len(msg.Data) == 0 {
		t.Fatal("empty safe restart message")
	}
	_ = msg.Ack()

	resultCh := tr.DrainResults(ns, name)
	if len(resultCh) != 0 {
		t.Error("BusReadModelTransport should not drain results")
	}

	if err := tr.Send(context.Background(), ns, name, nil); err == nil {
		t.Error("BusReadModelTransport.Send should return error")
	}
}

// publishDesiredResult sends one desired-state CommandResult on the mite
// inbound subject of ns/name, as a mite does.
func publishDesiredResult(t *testing.T, tr *BusTransport, ns, name, id string) {
	t.Helper()
	data, err := json.Marshal(&mitev1.MiteMessage{
		Message: &mitev1.MiteMessage_CommandResult{CommandResult: &mitev1.CommandResult{
			CommandId: id,
			Success:   true,
			Result: &mitev1.CommandResult_DesiredState{DesiredState: &mitev1.DesiredStateResult{
				RehydrationSuccess: true,
			}},
		}},
	})
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	if err := tr.conn.Publish(bus.MiteInSubject(bus.DefaultCluster, ns, name), data); err != nil {
		t.Fatalf("publish result: %v", err)
	}
}

// The hook runs after the result is buffered, so a drain inside the hook
// returns the result. A nil hook disables the call and must not panic.
func TestBusTransport_OnCommandResultRunsAfterBuffer(t *testing.T) {
	tr := newBusTransport(t, startNATS(t))
	ns, name := "ns", "ctrl"

	buffered := make(chan int, 4)
	calls := make(chan string, 4)
	tr.OnCommandResult = func(gotNS, gotName string, res *mitev1.CommandResult) {
		calls <- gotNS + "/" + gotName
		buffered <- len(tr.DrainResults(ns, name))
	}

	// Create the inbound subscription before the mite publishes.
	tr.DrainResults(ns, name)
	publishDesiredResult(t, tr, ns, name, "cmd-1")

	select {
	case got := <-calls:
		if got != "ns/ctrl" {
			t.Errorf("hook called for %q, want ns/ctrl", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("OnCommandResult was not called for a desired-state result")
	}
	select {
	case n := <-buffered:
		if n != 1 {
			t.Errorf("drain inside the hook returned %d results, want 1", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("hook did not finish its drain")
	}

	tr.OnCommandResult = nil
	publishDesiredResult(t, tr, ns, name, "cmd-2")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := tr.DrainResults(ns, name); len(got) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("result with a nil hook was not buffered")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestBusTransport_SendImperativeRefusesAnEndedContext pins that an ended
// context publishes no imperative command.
func TestBusTransport_SendImperativeRefusesAnEndedContext(t *testing.T) {
	s := startNATS(t)
	tr := newBusTransport(t, s)
	if err := tr.conn.EnsureStream(bus.StreamConfig("varroa")); err != nil {
		t.Fatalf("ensure stream: %v", err)
	}
	ns, name := "ns", "ctrl"
	sub, err := tr.conn.JetStream().SubscribeSync(bus.MiteOutSubject(bus.DefaultCluster, ns, name))
	if err != nil {
		t.Fatalf("subscribe mite-out: %v", err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = tr.SendImperative(ctx, ns, name, &mitev1.ImperativeCommand{
		CommandId: "delete-1",
		Type:      mitev1.CommandTypeDeleteItem,
		Target:    "team/job",
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("SendImperative error = %v, want context.Canceled", err)
	}
	if msg, err := sub.NextMsg(200 * time.Millisecond); err == nil {
		t.Fatalf("an ended context published %q", msg.Data)
	}
}

// TestBusReadModel_InfoReadError asserts that a failed KV read in the read
// model is reported as an error, not as a missing record.
func TestBusReadModel_InfoReadError(t *testing.T) {
	s := startNATS(t)
	busConn, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("bus connect: %v", err)
	}
	snapshotKV, err := busConn.EnsureKV(bus.KVSnapshotBucket, 0)
	if err != nil {
		t.Fatalf("ensure snapshot kv: %v", err)
	}
	presenceKV, err := busConn.EnsureKV(bus.KVPresenceBucket, 90*time.Second)
	if err != nil {
		t.Fatalf("ensure presence kv: %v", err)
	}
	m := NewBusReadModel(bus.DefaultCluster, busConn, snapshotKV, presenceKV)
	busConn.Close()
	_, ok, err := m.Info("ns", "ctrl")
	if ok || err == nil {
		t.Fatalf("Info after close = ok %v err %v, want false and an error", ok, err)
	}
}

// offerResult runs one OfferSecretsState and waits for its result.
func offerResult(t *testing.T, tr *BusTransport, name string, state *mitev1.SecretsState) error {
	t.Helper()
	result := make(chan error, 1)
	tr.OfferSecretsState("ns", name, state, func(err error) { result <- err })
	select {
	case err := <-result:
		return err
	case <-time.After(15 * time.Second):
		t.Fatal("OfferSecretsState gave no result")
		return nil
	}
}

// TestBusTransport_OfferSecretsState proves the confirmed delivery, the missing
// gateway, and the order: a desired state that follows the command arrives
// after it.
func TestBusTransport_OfferSecretsState(t *testing.T) {
	s := startNATS(t)
	tr := newBusTransport(t, s)
	got := fakeGatewayDesired(t, s, "ns", "c1")
	state := &mitev1.SecretsState{Revision: "r1", EngineName: "main", EngineJson: "{}"}

	confirmed := make(chan error, 1)
	tr.OfferSecretsState("ns", "c1", state, func(err error) { confirmed <- err })
	if err := tr.Send(context.Background(), "ns", "c1", &mitev1.OperatorMessage{
		Message: &mitev1.OperatorMessage_DesiredState{DesiredState: &mitev1.DesiredStateCommand{DesiredStateHash: "h"}},
	}); err != nil {
		t.Fatal(err)
	}
	var first, second mitev1.OperatorMessage
	if err := json.Unmarshal(<-got, &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(<-got, &second); err != nil {
		t.Fatal(err)
	}
	if st := first.GetSecretsState(); st == nil || st.Revision != "r1" || second.GetDesiredState() == nil {
		t.Fatalf("the gateway got %T and then %T", first.Message, second.Message)
	}
	select {
	case err := <-confirmed:
		if err != nil {
			t.Fatalf("the confirmed command gave %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("no confirm")
	}
	if err := offerResult(t, tr, "nobody", state); !errors.Is(err, ErrMiteUnreachable) {
		t.Fatalf("no gateway: err = %v, want ErrMiteUnreachable", err)
	}
}

// TestBusTransport_OfferSecretsStateTooLarge proves that the caller knows a
// command above the NATS limit when the call returns.
func TestBusTransport_OfferSecretsStateTooLarge(t *testing.T) {
	tr := newBusTransport(t, startNATS(t))
	var got error
	tr.OfferSecretsState("ns", "c1", &mitev1.SecretsState{EngineJson: strings.Repeat("x", 1100*1024)}, func(err error) { got = err })
	if !errors.Is(got, nats.ErrMaxPayload) || !strings.Contains(got.Error(), "above the NATS max payload") {
		t.Fatalf("err = %v, want nats.ErrMaxPayload with the size", got)
	}
}

// TestBusTransport_OfferAgentTasksState proves that both values arrive as a message,
// because false is an answer and not an absent field, and that a mite with no
// gateway gives an error.
func TestBusTransport_OfferAgentTasksState(t *testing.T) {
	s := startNATS(t)
	tr := newBusTransport(t, s)
	got := fakeGatewayDesired(t, s, "ns", "c1")
	offer := func(name string, enabled bool) error {
		t.Helper()
		result := make(chan error, 1)
		tr.OfferAgentTasksState("ns", name, enabled, func(err error) { result <- err })
		select {
		case err := <-result:
			return err
		case <-time.After(15 * time.Second):
			t.Fatal("OfferAgentTasksState gave no result")
			return nil
		}
	}
	for _, enabled := range []bool{true, false} {
		if err := offer("c1", enabled); err != nil {
			t.Fatal(err)
		}
		var data []byte
		select {
		case data = <-got:
		default:
			t.Fatalf("the value %v has a result, and the gateway got no message", enabled)
		}
		var msg mitev1.OperatorMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			t.Fatal(err)
		}
		if state := msg.GetAgentTasksState(); state == nil || state.Enabled != enabled {
			t.Fatalf("the gateway got %+v, want the value %v", state, enabled)
		}
	}
	if err := offer("nobody", true); !errors.Is(err, ErrMiteUnreachable) {
		t.Fatalf("no gateway: err = %v, want ErrMiteUnreachable", err)
	}
}
