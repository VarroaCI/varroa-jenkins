package mite

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"google.golang.org/grpc"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

// identityWaitBound is the longest wait of these tests for one event.
const identityWaitBound = 10 * time.Second

// openTestStream opens a command stream and sends its hello.
func openTestStream(t *testing.T, gconn *grpc.ClientConn, name, ns string) mitev1.Mite_CommandStreamClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	stream, err := mitev1.NewMiteClient(gconn).CommandStream(ctx)
	if err != nil {
		t.Fatalf("command stream: %v", err)
	}
	if err := stream.Send(&mitev1.MiteMessage{Message: &mitev1.MiteMessage_Hello{
		Hello: &mitev1.Hello{ControllerName: name, Namespace: ns, Version: "test"}}}); err != nil {
		t.Fatalf("send hello: %v", err)
	}
	return stream
}

// recvOperator reads one message inside identityWaitBound.
func recvOperator(t *testing.T, stream mitev1.Mite_CommandStreamClient) *mitev1.OperatorMessage {
	t.Helper()
	type result struct {
		msg *mitev1.OperatorMessage
		err error
	}
	ch := make(chan result, 1)
	go func() {
		msg, err := stream.Recv()
		ch <- result{msg, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("receive: %v", r.err)
		}
		return r.msg
	case <-time.After(identityWaitBound):
		t.Fatal("no message of the gateway")
		return nil
	}
}

func identityMessage(id uint64, itemPath string) *mitev1.IdentityRequest {
	return &mitev1.IdentityRequest{
		RequestId: &id, Purpose: "build", Engine: "main", ItemPath: itemPath, RunId: "run-1",
		Job: "deploy", RefType: "branch", Ref: "main", Fork: "false",
		Repository: "https://git.example/repo", Script: "repository",
	}
}

// fakeIdentityLedger answers each request with the next result, and with the
// last one after that. A nil hold answers at once.
type fakeIdentityLedger struct {
	mu       sync.Mutex
	results  []ledgerResult
	requests []identity.Request
	subjects []string
	hold     chan struct{}
	entered  chan struct{}
}

type ledgerResult struct {
	reply identity.Reply
	err   error
}

func (f *fakeIdentityLedger) RequestWithContext(ctx context.Context, subject string, data []byte, _ time.Duration) (*nats.Msg, error) {
	var req identity.Request
	_ = json.Unmarshal(data, &req)
	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.subjects = append(f.subjects, subject)
	r := f.results[min(len(f.requests), len(f.results))-1]
	f.mu.Unlock()
	if f.entered != nil {
		f.entered <- struct{}{}
	}
	if f.hold != nil {
		select {
		case <-f.hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if r.err != nil {
		return nil, r.err
	}
	body, err := identity.EncodeReply(r.reply)
	return &nats.Msg{Data: body}, err
}

func (f *fakeIdentityLedger) sent() []identity.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]identity.Request(nil), f.requests...)
}

func signedReply() ledgerResult {
	return ledgerResult{reply: identity.Reply{Token: identity.NewToken("header.claims.signature", time.Unix(1700000300, 0))}}
}

// newIdentityHandler returns a handler with the relay on, for a cell "cell" that
// hosts the tenant payments.
func newIdentityHandler(t *testing.T, ledger ledgerRequester) *BusHandler {
	t.Helper()
	h := newClaimTestHandler(ledger)
	store := crdstore.NewFake()
	seedCellController(t, store, "cell", true)
	seedCellController(t, store, "plain", false)
	seedPlacedTenant(t, store, "payments", testCellNamespace, "cell", 1)
	seedPlacedTenant(t, store, "billing", testCellNamespace, "other-cell", 1)
	h.cluster = testCellCluster
	h.tenantResolver = NewCellTenantResolver(store)
	h.SetIdentityRelay(true)
	return h
}

func firstIdentityReply(t *testing.T, sender *fakeSender) *mitev1.IdentityReply {
	t.Helper()
	waitFor(t, func() bool { return sender.count() > 0 }, identityWaitBound, "no identity reply")
	return sender.first().GetIdentityReply()
}

// TestIdentityTenantFromPlacement proves that the gateway sets the cluster, the
// cell, the instance, and the tenant. It refuses a tenant that the cell does not
// host, with no request to the recorder.
func TestIdentityTenantFromPlacement(t *testing.T) {
	ledger := &fakeIdentityLedger{results: []ledgerResult{signedReply()}}
	h := newIdentityHandler(t, ledger)
	sender := &fakeSender{}
	h.OnStreamIdentityRequest("cell", testCellNamespace, "pod-of-the-certificate", 1, identityMessage(7, "payments/deploy/main"), sender.send)
	reply := firstIdentityReply(t, sender)
	if reply.RequestId == nil || *reply.RequestId != 7 || reply.Token != "header.claims.signature" ||
		reply.ExpiresAtUnix != 1700000300 || reply.Reason != "" {
		t.Fatal("the reply does not hold the request id, the token, and its end")
	}
	want := identity.Request{
		Subject: identity.Subject{Purpose: identity.PurposeBuild, Tenant: "payments", ItemPath: "payments/deploy/main",
			Job: "deploy", RefType: "branch", Ref: "main", Fork: "false", Repository: "https://git.example/repo",
			Script: "repository", RunID: "run-1"},
		Namespace: testCellNamespace, Cell: "cell", CellInstance: "pod-of-the-certificate",
	}
	if got := ledger.sent(); len(got) != 1 || got[0] != want {
		t.Fatalf("the recorder got %+v, want %+v", got, want)
	}
	if got := ledger.subjects[0]; got != "varroa.ledger.identity.core.cell" {
		t.Fatalf("subject = %s", got)
	}

	for _, tc := range []struct{ cell, itemPath string }{
		{"cell", "billing/deploy"}, {"cell", "absent/deploy"}, {"cell", ""}, {"plain", "payments/deploy"},
	} {
		sender := &fakeSender{}
		h.OnStreamIdentityRequest(tc.cell, testCellNamespace, "pod", 1, identityMessage(8, tc.itemPath), sender.send)
		if r := firstIdentityReply(t, sender); r.Reason != identity.ReasonRefused || r.Token != "" {
			t.Errorf("cell %s, item %q: reason = %q, want %s", tc.cell, tc.itemPath, r.Reason, identity.ReasonRefused)
		}
	}
	if got := len(ledger.sent()); got != 1 {
		t.Fatalf("the recorder got %d requests, want 1", got)
	}
}

// TestIdentityUnknownPlacementCanBeRepeated proves that a placement that the
// gateway cannot read gives IdentityUnavailable, not a refusal.
func TestIdentityUnknownPlacementCanBeRepeated(t *testing.T) {
	ledger := &fakeIdentityLedger{results: []ledgerResult{signedReply()}}
	h := newIdentityHandler(t, ledger)
	// The Controller does not exist, which the resolver cannot tell from a
	// read error.
	sender := &fakeSender{}
	h.OnStreamIdentityRequest("gone", testCellNamespace, "pod", 1, identityMessage(1, "payments/deploy"), sender.send)
	if r := firstIdentityReply(t, sender); r.Reason != identity.ReasonUnavailable {
		t.Fatalf("reason = %q, want %s", r.Reason, identity.ReasonUnavailable)
	}
}

// TestIdentityRelayOff proves that a gateway with the feature off sends no
// request, and that the mite gets an answer at once.
func TestIdentityRelayOff(t *testing.T) {
	ledger := &fakeIdentityLedger{results: []ledgerResult{signedReply()}}
	h := newIdentityHandler(t, ledger)
	h.SetIdentityRelay(false)
	sender := &fakeSender{}
	h.OnIdentityRequest("cell", testCellNamespace, 1, identityMessage(1, "payments/deploy"), sender.send)
	if sender.count() != 1 || sender.first().GetIdentityReply().Reason != identity.ReasonUnavailable {
		t.Fatal("the mite got no IdentityUnavailable at once")
	}
	if len(ledger.sent()) != 0 {
		t.Fatal("the gateway sent an identity request with the feature off")
	}
}

// TestSlowIdentityKeepsStream holds an identity request in the recorder and
// sends a heartbeat on the same stream. The gateway handles the heartbeat while
// the request waits.
func TestSlowIdentityKeepsStream(t *testing.T) {
	natsSrv := startNATS(t)
	ledger := &fakeIdentityLedger{
		results: []ledgerResult{signedReply()},
		hold:    make(chan struct{}),
		entered: make(chan struct{}, 1),
	}
	busConn, lis, certAuth := startGatewayWithCA(t, natsSrv.ClientURL(), func(h *BusHandler) {
		h.ledger = ledger
		h.identityWait = time.Minute
		h.SetCellTenantResolver(stubJobTenantResolver{byJobPath: map[string]stubTenantEntry{"payments/deploy": {tenant: "payments"}}})
		h.SetIdentityRelay(true)
	})
	heartbeats := make(chan struct{}, 8)
	sub, err := busConn.SubscribeData(bus.MiteInSubject(bus.DefaultCluster, "ns", "cell"), func(data []byte) {
		var m mitev1.MiteMessage
		if json.Unmarshal(data, &m) == nil && m.GetHeartbeat() != nil {
			heartbeats <- struct{}{}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Unsubscribe() }()

	stream := openTestStream(t, dialWithMiteCertCellInstance(t, lis.Addr().String(), certAuth, "cell", "ns", "pod-1"), "cell", "ns")
	if err := stream.Send(&mitev1.MiteMessage{Message: &mitev1.MiteMessage_IdentityRequest{
		IdentityRequest: identityMessage(3, "payments/deploy")}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ledger.entered:
	case <-time.After(identityWaitBound):
		t.Fatal("the recorder got no request")
	}
	if err := stream.Send(&mitev1.MiteMessage{Message: &mitev1.MiteMessage_Heartbeat{Heartbeat: &mitev1.Heartbeat{}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-heartbeats:
	case <-time.After(identityWaitBound):
		t.Fatal("the heartbeat waited for the identity")
	}
	close(ledger.hold)
	if r := recvOperator(t, stream).GetIdentityReply(); r == nil || r.Token == "" || *r.RequestId != 3 {
		t.Fatal("the mite got no identity after the recorder answered")
	}
	if got := ledger.sent()[0].CellInstance; got != "pod-1" {
		t.Fatalf("cell instance = %q, want the one of the certificate", got)
	}
}

// TestIdentityRetriesNoResponder proves the one repeat of a request that no
// recorder received, and that a timeout gets none.
func TestIdentityRetriesNoResponder(t *testing.T) {
	for _, tc := range []struct {
		name     string
		results  []ledgerResult
		requests int
		signed   bool
	}{
		{"a recorder comes back", []ledgerResult{{err: nats.ErrNoResponders}, signedReply()}, 2, true},
		{"no recorder", []ledgerResult{{err: nats.ErrNoResponders}}, 2, false},
		{"a timeout", []ledgerResult{{err: nats.ErrTimeout}}, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := &fakeIdentityLedger{results: tc.results}
			h := newIdentityHandler(t, ledger)
			h.identityWait = time.Minute
			sender := &fakeSender{}
			h.OnStreamIdentityRequest("cell", testCellNamespace, "pod", 1, identityMessage(1, "payments/deploy"), sender.send)
			r := firstIdentityReply(t, sender)
			if signed := r.Token != ""; signed != tc.signed || (!signed && r.Reason != identity.ReasonUnavailable) {
				t.Errorf("signed = %v with the reason %q, want %v", signed, r.Reason, tc.signed)
			}
			if got := len(ledger.sent()); got != tc.requests {
				t.Errorf("requests = %d, want %d", got, tc.requests)
			}
		})
	}
}

// TestIdentityInFlightLimit fills the 16 slots of one mite. The seventeenth
// request gets IdentityUnavailable at once, another mite is free, and the end of
// the stream releases each request that waits.
func TestIdentityInFlightLimit(t *testing.T) {
	ledger := &fakeIdentityLedger{
		results: []ledgerResult{signedReply()},
		hold:    make(chan struct{}),
		entered: make(chan struct{}, identityMaxInFlight+1),
	}
	h := newIdentityHandler(t, ledger)
	h.identityWait = time.Hour
	log := &lockedBuffer{}
	h.Logger = slog.New(slog.NewTextHandler(log, nil))
	now := time.Unix(1700000000, 0)
	h.identityNow = func() time.Time { return now }

	waiting := &fakeSender{}
	for i := range identityMaxInFlight {
		h.OnStreamIdentityRequest("cell", testCellNamespace, "pod", 1, identityMessage(uint64(i), "payments/deploy"), waiting.send)
	}
	for range identityMaxInFlight {
		select {
		case <-ledger.entered:
		case <-time.After(identityWaitBound):
			t.Fatal("a request inside the limit did not reach the recorder")
		}
	}
	full := &fakeSender{}
	for i := range 3 {
		h.OnStreamIdentityRequest("cell", testCellNamespace, "pod", 1, identityMessage(uint64(100+i), "payments/deploy"), full.send)
	}
	// The handler answers before it returns, so no wait is necessary.
	if full.count() != 3 || full.first().GetIdentityReply().Reason != identity.ReasonUnavailable {
		t.Fatal("the seventeenth request got no IdentityUnavailable at once")
	}
	if got := strings.Count(log.String(), "no free slot"); got != 1 {
		t.Fatalf("log lines = %d in one minute, want 1", got)
	}
	now = now.Add(identityLogEvery)
	h.OnStreamIdentityRequest("cell", testCellNamespace, "pod", 1, identityMessage(103, "payments/deploy"), full.send)
	if !strings.Contains(log.String(), "count=3") {
		t.Fatalf("the second line does not hold the count: %s", log.String())
	}
	// A new stream of the same cell has its own slots.
	if _, ok := h.tryReserveIdentitySlot(testCellNamespace, "cell", 2); !ok {
		t.Fatal("a new stream found no slot")
	}

	h.clearIdentitySlots(testCellNamespace, "cell", 1)
	h.releaseIdentitySlot(testCellNamespace, "cell", 1)
	if _, ok := h.tryReserveIdentitySlot(testCellNamespace, "cell", 1); !ok {
		t.Fatal("the end of the stream did not drop its counter")
	}
	if waiting.count() != 0 {
		t.Fatal("a request answered after the end of its stream")
	}
}

// TestIdentityTimeout proves the answer after the time limit.
func TestIdentityTimeout(t *testing.T) {
	ledger := &fakeIdentityLedger{results: []ledgerResult{signedReply()}, hold: make(chan struct{})}
	h := newIdentityHandler(t, ledger)
	h.identityWait = time.Millisecond
	sender := &fakeSender{}
	h.OnStreamIdentityRequest("cell", testCellNamespace, "pod", 1, identityMessage(1, "payments/deploy"), sender.send)
	if r := firstIdentityReply(t, sender); r.Reason != identity.ReasonUnavailable {
		t.Fatalf("reason = %q, want %s", r.Reason, identity.ReasonUnavailable)
	}
}

// TestIdentityReplyIsNotLogged captures the whole log of the gateway at the
// level debug, with a send that works and one that fails, and searches it for
// the token.
func TestIdentityReplyIsNotLogged(t *testing.T) {
	const token = "header.claims.signature"
	log := &lockedBuffer{}
	logger := slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))

	natsSrv := startNATS(t)
	_, lis, certAuth := startGatewayWithCA(t, natsSrv.ClientURL(), func(h *BusHandler) {
		h.ledger = &fakeIdentityLedger{results: []ledgerResult{signedReply()}}
		h.SetCellTenantResolver(stubJobTenantResolver{byJobPath: map[string]stubTenantEntry{"payments/deploy": {tenant: "payments"}}})
		h.SetIdentityRelay(true)
		h.Logger = logger
	})
	stream := openTestStream(t, dialWithMiteCertCellInstance(t, lis.Addr().String(), certAuth, "cell", "ns", "pod"), "cell", "ns")
	if err := stream.Send(&mitev1.MiteMessage{Message: &mitev1.MiteMessage_IdentityRequest{
		IdentityRequest: identityMessage(1, "payments/deploy")}}); err != nil {
		t.Fatal(err)
	}
	if r := recvOperator(t, stream).GetIdentityReply(); r == nil || r.Token != token {
		t.Fatal("the mite got no token")
	}

	h := newIdentityHandler(t, &fakeIdentityLedger{results: []ledgerResult{signedReply()}})
	h.Logger = logger
	h.OnStreamIdentityRequest("cell", testCellNamespace, "pod", 1, identityMessage(1, "payments/deploy"),
		func(*mitev1.OperatorMessage) error { return errors.New("the stream ended") })
	waitFor(t, func() bool { return strings.Contains(log.String(), "send identity reply failed") },
		identityWaitBound, "the failed send wrote no line")
	if !strings.Contains(log.String(), "mite connected") && !strings.Contains(log.String(), "mite stream connected") {
		t.Fatal("the test did not capture the log of the gateway")
	}
	for _, part := range []string{token, "claims.signature", "header."} {
		if strings.Contains(log.String(), part) {
			t.Fatal("the log of the gateway holds the identity")
		}
	}
}

// TestIdentityNeedsInstanceOfStream sends a request on a stream whose certificate has
// no instance. The instance of another pod is in the cache, and no request has it.
func TestIdentityNeedsInstanceOfStream(t *testing.T) {
	ledger := &fakeIdentityLedger{results: []ledgerResult{signedReply()}}
	h := newIdentityHandler(t, ledger)
	h.RecordCellInstance("cell", testCellNamespace, "another-pod")
	sender := &fakeSender{}
	h.OnStreamIdentityRequest("cell", testCellNamespace, "", 1, identityMessage(1, "payments/deploy/main"), sender.send)
	if reply := firstIdentityReply(t, sender); reply.Reason != identity.ReasonRefused || reply.Token != "" {
		t.Errorf("reason %q, want IdentityRefused", reply.Reason)
	}
	if n := len(ledger.sent()); n != 0 {
		t.Errorf("%d requests to the recorder, want none", n)
	}
}
