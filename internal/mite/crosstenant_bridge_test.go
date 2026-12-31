package mite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// fakeCrossTenantLedger implements ledgerRequester for the cross-tenant
// bridge. Every call is recorded so a test can assert the forwarded
// body's fields; replyRaw, when set, is returned verbatim so a test can
// assert the gateway copies a reply through without reparsing it.
type fakeCrossTenantLedger struct {
	replyRaw []byte
	err      error
	requests []map[string]any
}

func (f *fakeCrossTenantLedger) RequestWithContext(_ context.Context, _ string, data []byte, _ time.Duration) (*nats.Msg, error) {
	var req map[string]any
	_ = json.Unmarshal(data, &req)
	f.requests = append(f.requests, req)
	if f.err != nil {
		return nil, f.err
	}
	return &nats.Msg{Data: f.replyRaw}, nil
}

func (f *fakeCrossTenantLedger) lastRequest() map[string]any {
	return f.requests[len(f.requests)-1]
}

func crossTenantRequestID(v uint64) *uint64 {
	return &v
}

// --- 5.1: the gateway overwrites the identity block ---

func TestOnCrossTenantRequest_OverwritesIdentityFields(t *testing.T) {
	ledger := &fakeCrossTenantLedger{replyRaw: []byte(`{"kind":"build","run_id":"run-1","state":"pending"}`)}
	h := newClaimTestHandler(ledger)
	h.tenantResolver = stubJobTenantResolver{byJobPath: map[string]stubTenantEntry{
		"team-a/build": {tenant: "team-a", generation: 7},
	}}
	sender := &fakeSender{}

	payload, _ := json.Marshal(map[string]any{
		"caller_job_path": "team-a/build",
		// A cell may claim to be any of these; the gateway must
		// overwrite every one from the stream identity and the
		// resolver, never trust the payload.
		"cluster":              "attacker-cluster",
		"namespace":            "attacker-ns",
		"cell":                 "attacker-cell",
		"caller_tenant":        "attacker-tenant",
		"placement_generation": 999,
		"target_tenant":        "team-b",
		"job_path":             "team-b/deploy",
		// The gateway must overwrite this too, so a caller cannot
		// backdate or forge its own request time.
		"requested_at": "2020-01-01T00:00:00Z",
	})
	req := &mitev1.CrossTenantRequest{
		RequestId:   crossTenantRequestID(1),
		Kind:        "build",
		PayloadJson: string(payload),
	}
	h.OnCrossTenantRequest("ci", "team-a", 1, req, sender.send)

	waitFor(t, func() bool { return sender.count() == 1 }, time.Second, "no cross-tenant response sent")

	sent := ledger.lastRequest()
	if sent["cluster"] != "cluster1" || sent["namespace"] != "team-a" || sent["cell"] != "ci" {
		t.Fatalf("forwarded identity = %+v, want the stream identity, not the payload", sent)
	}
	if sent["caller_tenant"] != "team-a" {
		t.Fatalf("forwarded caller_tenant = %v, want the resolved tenant team-a", sent["caller_tenant"])
	}
	if gen, ok := sent["placement_generation"].(float64); !ok || gen != 7 {
		t.Fatalf("forwarded placement_generation = %v, want the resolved generation 7", sent["placement_generation"])
	}
	// A field the gateway does not overwrite passes through unchanged.
	if sent["target_tenant"] != "team-b" || sent["job_path"] != "team-b/deploy" {
		t.Fatalf("forwarded request fields = %+v, want the caller's own build fields preserved", sent)
	}
	requestedAt, ok := sent["requested_at"].(string)
	if !ok || requestedAt == "2020-01-01T00:00:00Z" {
		t.Fatalf("forwarded requested_at = %v, want the gateway's own clock, not the caller's value", sent["requested_at"])
	}
	parsed, err := time.Parse(time.RFC3339Nano, requestedAt)
	if err != nil {
		t.Fatalf("forwarded requested_at = %q is not RFC 3339: %v", requestedAt, err)
	}
	if since := time.Since(parsed); since < 0 || since > time.Minute {
		t.Fatalf("forwarded requested_at = %q is not close to now", requestedAt)
	}

	resp := sender.first().GetCrossTenantResponse()
	if resp == nil {
		t.Fatal("sent message is not a CrossTenantResponse")
	}
	if resp.RequestId == nil || *resp.RequestId != 1 {
		t.Fatalf("request_id = %v, want echoed 1", resp.RequestId)
	}
	if resp.PayloadJson != string(ledger.replyRaw) {
		t.Fatalf("payload_json = %q, want the reply copied through verbatim", resp.PayloadJson)
	}
}

// --- 5.2: an unhosted caller job path fails closed ---

func TestOnCrossTenantRequest_UnhostedCallerAnswersUnavailableWithNoLedgerCall(t *testing.T) {
	ledger := &fakeCrossTenantLedger{}
	h := newClaimTestHandler(ledger)
	h.tenantResolver = stubJobTenantResolver{} // resolves nothing
	sender := &fakeSender{}

	payload, _ := json.Marshal(map[string]any{"caller_job_path": "unplaced/build"})
	req := &mitev1.CrossTenantRequest{RequestId: crossTenantRequestID(2), Kind: "status", PayloadJson: string(payload)}
	h.OnCrossTenantRequest("ci", "team-a", 1, req, sender.send)

	waitFor(t, func() bool { return sender.count() == 1 }, time.Second, "no cross-tenant response sent")
	if len(ledger.requests) != 0 {
		t.Fatalf("ledger requests = %d, want 0 (an unhosted caller must never reach the ledger)", len(ledger.requests))
	}

	resp := sender.first().GetCrossTenantResponse()
	var errBody crossTenantErrorPayload
	if err := json.Unmarshal([]byte(resp.PayloadJson), &errBody); err != nil {
		t.Fatalf("payload_json unparsable: %v", err)
	}
	if errBody.Code != codeUnavailable {
		t.Fatalf("code = %q, want %q", errBody.Code, codeUnavailable)
	}
}

// --- unknown kind is rejected before the ledger is ever called ---

func TestOnCrossTenantRequest_UnknownKindAnswersErrorWithNoLedgerCall(t *testing.T) {
	ledger := &fakeCrossTenantLedger{}
	h := newClaimTestHandler(ledger)
	sender := &fakeSender{}

	req := &mitev1.CrossTenantRequest{RequestId: crossTenantRequestID(3), Kind: "delete_everything", PayloadJson: "{}"}
	h.OnCrossTenantRequest("ci", "team-a", 1, req, sender.send)

	waitFor(t, func() bool { return sender.count() == 1 }, time.Second, "no cross-tenant response sent")
	if len(ledger.requests) != 0 {
		t.Fatalf("ledger requests = %d, want 0 (an unknown kind must never reach the ledger)", len(ledger.requests))
	}
	resp := sender.first().GetCrossTenantResponse()
	var errBody crossTenantErrorPayload
	if err := json.Unmarshal([]byte(resp.PayloadJson), &errBody); err != nil {
		t.Fatalf("payload_json unparsable: %v", err)
	}
	if errBody.Code != codeInternal {
		t.Fatalf("code = %q, want %q", errBody.Code, codeInternal)
	}
}

// --- transport and decode failures answer UNAVAILABLE/INTERNAL, never a panic ---

func TestOnCrossTenantRequest_TransportErrorAnswersUnavailable(t *testing.T) {
	ledger := &fakeCrossTenantLedger{err: errors.New("no responders")}
	h := newClaimTestHandler(ledger)
	sender := &fakeSender{}

	payload, _ := json.Marshal(map[string]any{"caller_job_path": "team-a/build"})
	req := &mitev1.CrossTenantRequest{RequestId: crossTenantRequestID(4), Kind: "status", PayloadJson: string(payload)}
	h.OnCrossTenantRequest("ci", "team-a", 1, req, sender.send)

	waitFor(t, func() bool { return sender.count() == 1 }, time.Second, "no cross-tenant response sent")
	resp := sender.first().GetCrossTenantResponse()
	var errBody crossTenantErrorPayload
	_ = json.Unmarshal([]byte(resp.PayloadJson), &errBody)
	if errBody.Code != codeUnavailable {
		t.Fatalf("code = %q, want %q", errBody.Code, codeUnavailable)
	}
}

func TestOnCrossTenantRequest_MalformedPayloadAnswersInternal(t *testing.T) {
	ledger := &fakeCrossTenantLedger{}
	h := newClaimTestHandler(ledger)
	sender := &fakeSender{}

	req := &mitev1.CrossTenantRequest{RequestId: crossTenantRequestID(5), Kind: "status", PayloadJson: "not json"}
	h.OnCrossTenantRequest("ci", "team-a", 1, req, sender.send)

	waitFor(t, func() bool { return sender.count() == 1 }, time.Second, "no cross-tenant response sent")
	if len(ledger.requests) != 0 {
		t.Fatalf("ledger requests = %d, want 0 (a malformed payload must never reach the ledger)", len(ledger.requests))
	}
	resp := sender.first().GetCrossTenantResponse()
	var errBody crossTenantErrorPayload
	_ = json.Unmarshal([]byte(resp.PayloadJson), &errBody)
	if errBody.Code != codeInternal {
		t.Fatalf("code = %q, want %q", errBody.Code, codeInternal)
	}
}

// --- 5.3: the 8 in-flight cap ---

// blockingCrossTenantLedger never returns until block is closed, so a
// test can pin crossTenantMaxInFlight goroutines in flight.
type blockingCrossTenantLedger struct {
	calls chan struct{}
	block <-chan struct{}
}

func (b *blockingCrossTenantLedger) RequestWithContext(ctx context.Context, _ string, _ []byte, _ time.Duration) (*nats.Msg, error) {
	b.calls <- struct{}{}
	select {
	case <-b.block:
	case <-ctx.Done():
	}
	return nil, errors.New("unblocked")
}

func TestOnCrossTenantRequest_CapRefusesWithNoLedgerCall(t *testing.T) {
	block := make(chan struct{})
	ledger := &blockingCrossTenantLedger{calls: make(chan struct{}, crossTenantMaxInFlight), block: block}
	h := newClaimTestHandler(ledger)
	sender := &fakeSender{}

	payload, _ := json.Marshal(map[string]any{"caller_job_path": "team-a/build"})
	for i := 0; i < crossTenantMaxInFlight; i++ {
		req := &mitev1.CrossTenantRequest{RequestId: crossTenantRequestID(uint64(i)), Kind: "status", PayloadJson: string(payload)}
		h.OnCrossTenantRequest("ci", "team-a", 1, req, sender.send)
	}
	for i := 0; i < crossTenantMaxInFlight; i++ {
		select {
		case <-ledger.calls:
		case <-time.After(time.Second):
			t.Fatalf("in-flight request %d never reached the ledger", i)
		}
	}

	over := &fakeSender{}
	overReq := &mitev1.CrossTenantRequest{RequestId: crossTenantRequestID(999), Kind: "status", PayloadJson: string(payload)}
	h.OnCrossTenantRequest("ci", "team-a", 1, overReq, over.send)

	waitFor(t, func() bool { return over.count() == 1 }, time.Second, "no response for the over-cap request")
	resp := over.first().GetCrossTenantResponse()
	var errBody crossTenantErrorPayload
	_ = json.Unmarshal([]byte(resp.PayloadJson), &errBody)
	if errBody.Code != codeUnavailable {
		t.Fatalf("code = %q, want %q (the over-cap request must not call NATS)", errBody.Code, codeUnavailable)
	}

	close(block)
}

// --- 5.3: a disconnect restores the full cap for a new stream ---

func TestCrossTenantSlots_ReleaseIsPerEpoch(t *testing.T) {
	h := newClaimTestHandler(&fakeCrossTenantLedger{})

	for i := 0; i < 3; i++ {
		h.tryReserveCrossTenantSlot("ns1", "ctrl1", 1)
	}
	if got := h.crossTenantCounts[crossTenantKey("ns1", "ctrl1", 1)]; got != 3 {
		t.Fatalf("count = %d, want 3", got)
	}

	// The stream ends: OnDisconnect releases every pending cross-tenant
	// request of this epoch.
	h.clearCrossTenantSlots("ns1", "ctrl1", 1)
	if _, ok := h.crossTenantCounts[crossTenantKey("ns1", "ctrl1", 1)]; ok {
		t.Fatal("epoch 1's counter should be gone after clearCrossTenantSlots")
	}

	// A new stream (epoch 2) starts with a fresh counter and can take a
	// full crossTenantMaxInFlight.
	for i := 0; i < crossTenantMaxInFlight; i++ {
		if !h.tryReserveCrossTenantSlot("ns1", "ctrl1", 2) {
			t.Fatalf("reservation %d on the new epoch should succeed", i)
		}
	}

	// A goroutine from the old epoch finishing late must not touch the new
	// epoch's counter, and can never push it negative.
	h.releaseCrossTenantSlot("ns1", "ctrl1", 1)
	if got := h.crossTenantCounts[crossTenantKey("ns1", "ctrl1", 2)]; got != crossTenantMaxInFlight {
		t.Fatalf("epoch 2 count = %d after a stale epoch-1 release, want unchanged %d", got, crossTenantMaxInFlight)
	}
	if _, ok := h.crossTenantCounts[crossTenantKey("ns1", "ctrl1", 1)]; ok {
		t.Fatal("a release for an already-cleared epoch must not recreate its counter")
	}
}

// --- 5.4: the gateway's own budget (VARROA_CROSSTENANT_GATEWAY_TIMEOUT_MS) ---

func TestCrossTenantTimeoutFromEnv_DefaultWhenAbsent(t *testing.T) {
	t.Setenv(crossTenantGatewayTimeoutEnv, "")
	got := CrossTenantTimeoutFromEnv(crossTenantGatewayTimeoutEnv, defaultCrossTenantGatewayTimeout)
	if got != defaultCrossTenantGatewayTimeout {
		t.Fatalf("timeout = %v, want the default %v", got, defaultCrossTenantGatewayTimeout)
	}
}

func TestCrossTenantTimeoutFromEnv_OverrideChangesBudget(t *testing.T) {
	t.Setenv(crossTenantGatewayTimeoutEnv, "5000")
	got := CrossTenantTimeoutFromEnv(crossTenantGatewayTimeoutEnv, defaultCrossTenantGatewayTimeout)
	if got != 5*time.Second {
		t.Fatalf("timeout = %v, want 5s", got)
	}
}

func TestCrossTenantTimeoutFromEnv_NonWholeNumberKeepsDefault(t *testing.T) {
	for _, v := range []string{"9000.5", "abc", "-1", "0"} {
		t.Setenv(crossTenantGatewayTimeoutEnv, v)
		got := CrossTenantTimeoutFromEnv(crossTenantGatewayTimeoutEnv, defaultCrossTenantGatewayTimeout)
		if got != defaultCrossTenantGatewayTimeout {
			t.Fatalf("value %q: timeout = %v, want the default %v", v, got, defaultCrossTenantGatewayTimeout)
		}
	}
}

func TestCrossTenantGatewayTimeout_WarnsWhenAtLeastMiteHopDefault(t *testing.T) {
	t.Setenv(crossTenantGatewayTimeoutEnv, "9000")
	var buf bytes.Buffer
	h := newClaimTestHandler(&fakeCrossTenantLedger{})
	h.Logger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	got := h.crossTenantGatewayTimeout()
	if got != 9000*time.Millisecond {
		t.Fatalf("timeout = %v, want 9000ms", got)
	}
	out := buf.String()
	if !strings.Contains(out, "level=WARN") {
		t.Fatalf("log output = %q, want a WARNING", out)
	}
	if !strings.Contains(out, "VARROA_CROSSTENANT_GATEWAY_TIMEOUT_MS") {
		t.Fatalf("log output = %q, want it to name the misconfigured variable", out)
	}
}

func TestCrossTenantGatewayTimeout_NoWarningWhenShorterThanMiteHop(t *testing.T) {
	t.Setenv(crossTenantGatewayTimeoutEnv, "8500")
	var buf bytes.Buffer
	h := newClaimTestHandler(&fakeCrossTenantLedger{})
	h.Logger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	h.crossTenantGatewayTimeout()
	if out := buf.String(); strings.Contains(out, "level=WARN") {
		t.Fatalf("log output = %q, want no WARNING for a budget shorter than the mite hop", out)
	}
}

// --- the instance of the stream and the agent task kinds ---

// lyingPayload names another cluster, cell, tenant, and instance in each field that
// the gateway sets.
func lyingPayload(t *testing.T, jobPath string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"cluster": "evil", "namespace": "evil", "cell": "evil", "caller_tenant": "evil", "placement_generation": 999,
		"kind": "evil", "requested_at": "2020-01-01T00:00:00Z", "caller_instance": "uid-2",
		"caller_job_path": jobPath, "tenant": "evil", "step_id": "s1",
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// taskKindNames names the kinds of the contract. The list is not from the map of the
// product, so a kind that the map loses fails a test.
func taskKindNames() []string { return []string{"task_cancel", "task_start", "task_status"} }

// allCrossTenantKinds names each kind that the gateway can forward.
func allCrossTenantKinds() []string {
	return append([]string{
		"build", "status", "last_successful", "artifact_list", "artifact_url",
		"lock_acquire", "lock_renew", "lock_release",
	}, taskKindNames()...)
}

// placedTaskHandler answers a handler with the feature on and the resolver of the
// product. Its cell "cell" hosts the tenant payments and not the tenant billing.
func placedTaskHandler(t *testing.T, ledger ledgerRequester) *BusHandler {
	t.Helper()
	h := newIdentityHandler(t, ledger)
	h.AgentTasks = true
	return h
}

// crossTenantReply waits for the reply that sender.arrived signals. The timeout is only
// a watchdog.
func crossTenantReply(t *testing.T, sender *fakeSender) string {
	t.Helper()
	select {
	case <-sender.arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("no cross-tenant response sent")
	}
	return sender.first().GetCrossTenantResponse().PayloadJson
}

// TestCrossTenantInstance sends each kind over a real stream. The entry of the
// controller names another pod during each call, so only the certificate of the stream
// can give the right value.
func TestCrossTenantInstance(t *testing.T) {
	for _, tc := range []struct{ name, certificate string }{
		{"A cell cannot name another pod", "uid-1"},
		{"A certificate with no instance gives an empty value", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := &rawCrossTenantLedger{}
			var h *BusHandler
			_, lis, certAuth := startGatewayWithCA(t, startNATS(t).ClientURL(), func(bh *BusHandler) {
				h = bh
				bh.AgentTasks = true
				bh.ledger = ledger
				bh.tenantResolver = stubJobTenantResolver{byJobPath: map[string]stubTenantEntry{"payments/deploy": {tenant: "payments", generation: 7}}}
			})
			addr := lis.Addr().String()
			own := dialWithMiteCertCellInstance(t, addr, certAuth, "ci", "cells", tc.certificate)
			other := dialWithMiteCertCellInstance(t, addr, certAuth, "ci", "cells", "uid-3")
			stream, msgs := openStreamUnderOtherEntry(t, h, own, other, "ci", "cells", "uid-3")
			for i, kind := range allCrossTenantKinds() {
				if err := stream.Send(&mitev1.MiteMessage{Message: &mitev1.MiteMessage_CrossTenantRequest{CrossTenantRequest: &mitev1.CrossTenantRequest{
					RequestId: crossTenantRequestID(uint64(i)), Kind: kind, PayloadJson: lyingPayload(t, "payments/deploy")}}}); err != nil {
					t.Fatal(err)
				}
				answer := awaitOperatorMessage(t, msgs, "the answer to "+kind, func(m *mitev1.OperatorMessage) bool {
					return m.GetCrossTenantResponse() != nil
				}).GetCrossTenantResponse()
				if answer.Kind != kind || answer.PayloadJson != "{}" {
					t.Errorf("%s: the answer is %+v, want the payload of the recorder", kind, answer)
				}
				// The answer arrives after the request, so no other goroutine writes now.
				if len(ledger.sent) != i+1 {
					t.Fatalf("%s: the gateway sent %d requests, want %d", kind, len(ledger.sent), i+1)
				}
				var sent map[string]any
				if err := json.Unmarshal(ledger.sent[i], &sent); err != nil {
					t.Fatal(err)
				}
				if got, present := sent["caller_instance"]; !present || got != tc.certificate {
					t.Errorf("%s: caller_instance = %v (present %v), want %q", kind, got, present, tc.certificate)
				}
			}
		})
	}
}

// TestGatewayOverwritesIdentity sends each task kind with a false value in each
// identity field, and with a second spelling and a repeat of one.
func TestGatewayOverwritesIdentity(t *testing.T) {
	for _, kind := range taskKindNames() {
		ledger := &rawCrossTenantLedger{}
		h := placedTaskHandler(t, ledger)
		sender := &fakeSender{arrived: make(chan struct{}, 1)}
		h.OnStreamCrossTenantRequest("cell", testCellNamespace, "uid-1", 1,
			&mitev1.CrossTenantRequest{Kind: kind, PayloadJson: lyingPayload(t, "payments/deploy")}, sender.send)
		if reply := crossTenantReply(t, sender); reply != "{}" || len(ledger.sent) != 1 {
			t.Fatalf("%s: reply %s and %d requests", kind, reply, len(ledger.sent))
		}
		var got recordstore.CrossTenantRequest
		if err := json.Unmarshal(ledger.sent[0], &got); err != nil {
			t.Fatal(err)
		}
		if got.Cluster != testCellCluster || got.Namespace != testCellNamespace || got.Cell != "cell" || got.CallerTenant != "payments" ||
			got.PlacementGeneration != 1 || got.CallerInstance != "uid-1" || got.Kind != kind || time.Since(got.RequestedAt) > time.Hour {
			t.Errorf("%s: the recorder reads a value of the cell: %+v", kind, got)
		}

		for _, extra := range []string{`"Caller_Instance":"uid-2"`, `"caller_instance":"uid-1","caller_instance":"uid-2"`, `"CLUSTER":"evil"`} {
			sender := &fakeSender{arrived: make(chan struct{}, 1)}
			h.OnStreamCrossTenantRequest("cell", testCellNamespace, "uid-1", 1,
				&mitev1.CrossTenantRequest{Kind: kind, PayloadJson: `{"caller_job_path":"payments/deploy",` + extra + `}`}, sender.send)
			if reply := crossTenantReply(t, sender); !strings.Contains(reply, crossTenantKeysMessage) || len(ledger.sent) != 1 {
				t.Errorf("%s with %s: reply %s and %d requests, want a refusal", kind, extra, reply, len(ledger.sent)-1)
			}
		}
	}
}

func TestTaskKindsAtTheGateway(t *testing.T) {
	call := func(t *testing.T, h *BusHandler, kind, jobPath string) string {
		t.Helper()
		sender := &fakeSender{arrived: make(chan struct{}, 1)}
		h.OnStreamCrossTenantRequest("cell", testCellNamespace, "uid-1", 1,
			&mitev1.CrossTenantRequest{Kind: kind, PayloadJson: lyingPayload(t, jobPath)}, sender.send)
		return crossTenantReply(t, sender)
	}

	t.Run("A start carries the identity of the stream", func(t *testing.T) {
		ledger := &fakeCrossTenantLedger{replyRaw: []byte(`{"kind":"task_start","reason_code":"NOT_READY"}`)}
		if reply := call(t, placedTaskHandler(t, ledger), "task_start", "payments/deploy"); reply != string(ledger.replyRaw) {
			t.Errorf("reply = %s, want the answer of the recorder with no change", reply)
		}
		for field, want := range map[string]string{
			"cluster": testCellCluster, "cell": "cell", "namespace": testCellNamespace, "caller_tenant": "payments", "caller_instance": "uid-1",
		} {
			if got := ledger.lastRequest()[field]; got != want {
				t.Errorf("%s = %v, want %s", field, got, want)
			}
		}
	})

	t.Run("A gateway with the feature off forwards nothing", func(t *testing.T) {
		ledger := &fakeCrossTenantLedger{replyRaw: []byte(`{"kind":"build"}`)}
		h := placedTaskHandler(t, ledger)
		h.AgentTasks = false
		for _, kind := range taskKindNames() {
			var got recordstore.CrossTenantResponse
			if err := json.Unmarshal([]byte(call(t, h, kind, "payments/deploy")), &got); err != nil {
				t.Fatal(err)
			}
			// A code is a fault that a caller tries again, and this answer is permanent.
			if got.Kind != kind || got.ReasonCode != recordstore.ReasonFeatureOff || got.Code != "" || got.Error != "" || got.Message == "" {
				t.Errorf("%s: the answer is %+v, want the reason FEATURE_OFF alone", kind, got)
			}
		}
		if len(ledger.requests) != 0 {
			t.Fatalf("the gateway sent %d requests for the task kinds, want none", len(ledger.requests))
		}
		if reply := call(t, h, "build", "payments/deploy"); reply != string(ledger.replyRaw) || len(ledger.requests) != 1 {
			t.Errorf("a build gives %s and %d requests, want one", reply, len(ledger.requests))
		}
	})

	t.Run("A job path of another tenant is refused", func(t *testing.T) {
		ledger := &fakeCrossTenantLedger{}
		h := placedTaskHandler(t, ledger)
		for _, kind := range taskKindNames() {
			var got crossTenantErrorPayload
			if err := json.Unmarshal([]byte(call(t, h, kind, "billing/deploy")), &got); err != nil {
				t.Fatal(err)
			}
			if got.Code != codeUnavailable || got.Error != unhostedCrossTenantCallerMessage {
				t.Errorf("%s: the answer is %+v, want %s", kind, got, codeUnavailable)
			}
		}
		if len(ledger.requests) != 0 {
			t.Errorf("the gateway sent %d requests, want none", len(ledger.requests))
		}
	})
}
