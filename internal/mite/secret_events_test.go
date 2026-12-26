package mite

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// newSecretEventHandler returns a handler for a cell that hosts the tenant
// payments, and a function that reads the next published event. The function
// answers nil when it finds the end mark that it publishes itself.
func newSecretEventHandler(t *testing.T) (*BusHandler, func() *activity.Event) {
	t.Helper()
	conn, err := bus.Connect(startNATS(t).ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	h := newIdentityHandler(t, &fakeIdentityLedger{results: []ledgerResult{signedReply()}})
	h.conn = conn
	h.activityPub = activity.NewPublisher(testCellCluster, conn)

	sub, err := conn.NATSConn().SubscribeSync("activity.>")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	const endMark = "test.end"
	return h, func() *activity.Event {
		t.Helper()
		h.activityPub.Publish(activity.Event{Type: endMark, Namespace: testCellNamespace, Controller: "cell"})
		msg, err := sub.NextMsg(identityWaitBound)
		if err != nil {
			t.Fatalf("no event: %v", err)
		}
		var e activity.Event
		if err := json.Unmarshal(msg.Data, &e); err != nil {
			t.Fatalf("decode the event: %v", err)
		}
		if e.Type == endMark {
			return nil
		}
		if _, err := sub.NextMsg(identityWaitBound); err != nil {
			t.Fatalf("no end mark: %v", err)
		}
		if want := bus.ActivitySubject(testCellCluster, testCellNamespace, "cell"); msg.Subject != want {
			t.Fatalf("subject = %s, want %s", msg.Subject, want)
		}
		return &e
	}
}

// TestSecretRefusedEvent proves that a refusal names the tenant, the job, the build,
// the secret, the reason, and the claim, with the severity warning. A read has the
// severity info and no reason.
func TestSecretRefusedEvent(t *testing.T) {
	h, next := newSecretEventHandler(t)
	h.OnSecretEvent("cell", testCellNamespace, &mitev1.SecretEvent{
		Type: activity.SecretRefusedType, ItemPath: "payments/deploy/feature%2Fx", RunId: "run-1", BuildNumber: 12,
		SecretName: "deploy-role", Reason: "LoginRefused", Claim: "ref",
	})
	e := next()
	if e == nil {
		t.Fatal("the gateway published no event")
	}
	if e.Timestamp.IsZero() || time.Since(e.Timestamp).Abs() > time.Hour {
		t.Errorf("timestamp = %v, want the present time", e.Timestamp)
	}
	e.Timestamp = time.Time{}
	want := activity.Event{
		Type: activity.SecretRefusedType, Source: "jenkins", Controller: "cell", Namespace: testCellNamespace,
		Cluster: testCellCluster, Tenant: "payments", ItemPath: "payments/deploy/feature%2Fx", BuildNumber: 12,
		SecretName: "deploy-role", Reason: "LoginRefused", Severity: "warning",
		Message: "The read of deploy-role failed: LoginRefused (ref).",
	}
	if *e != want {
		t.Errorf("event = %+v, want %+v", *e, want)
	}

	h.OnSecretEvent("cell", testCellNamespace, &mitev1.SecretEvent{
		Type: activity.SecretReadType, ItemPath: "payments/deploy", SecretName: "deploy-role", Reason: "LoginRefused",
	})
	if e = next(); e == nil || e.Severity != "info" || e.Reason != "" || e.Message != "The secrets engine gave deploy-role." {
		t.Errorf("event = %+v, want a read with no reason", e)
	}
}

// TestSecretEventTenant proves that the tenant comes from the placement. An item of
// a tenant that the cell does not host gets no event, and so does an unknown type.
func TestSecretEventTenant(t *testing.T) {
	h, next := newSecretEventHandler(t)
	for _, tc := range []struct{ cell, itemPath, kind, name string }{
		{"cell", "billing/deploy", activity.SecretRefusedType, "role"},
		{"cell", "absent/deploy", activity.SecretRefusedType, "role"},
		{"cell", "", activity.SecretReadType, "role"},
		{"plain", "payments/deploy", activity.SecretReadType, "role"},
		{"gone", "payments/deploy", activity.SecretReadType, "role"},
		{"cell", "payments/deploy", "item.deleted", "role"},
		{"cell", "payments/deploy", activity.SecretReadType, "\n "},
	} {
		h.OnSecretEvent(tc.cell, testCellNamespace, &mitev1.SecretEvent{Type: tc.kind, ItemPath: tc.itemPath, SecretName: tc.name})
		if e := next(); e != nil {
			t.Errorf("cell %s, item %q, type %s: event = %+v, want none", tc.cell, tc.itemPath, tc.kind, e)
		}
	}
}

// TestSecretEventHoldsNoForeignText proves that the event holds no text of the mite
// outside the name, and that the name has a bound and no control character.
func TestSecretEventHoldsNoForeignText(t *testing.T) {
	h, next := newSecretEventHandler(t)
	h.OnSecretEvent("cell", testCellNamespace, &mitev1.SecretEvent{
		Type: activity.SecretRefusedType, ItemPath: "payments/deploy",
		SecretName: "ro\x00le\n" + strings.Repeat("ü", secretNameMaxBytes), Reason: "text of a caller", Claim: "text of a caller",
	})
	e := next()
	if e == nil {
		t.Fatal("the gateway published no event")
	}
	if want := "role" + strings.Repeat("ü", (secretNameMaxBytes-4)/2); e.SecretName != want {
		t.Errorf("name = %q, want %q", e.SecretName, want)
	}
	if e.Reason != secretUnknownReason || strings.Contains(e.Message, "caller") {
		t.Errorf("reason = %q, message = %q, want no text of the mite", e.Reason, e.Message)
	}
}

// TestSecretEventReachesTheHandler proves that the server passes a secret event on
// with the identity of the certificate.
func TestSecretEventReachesTheHandler(t *testing.T) {
	rec, lis, certAuth := startRecordingGateway(t)
	rec.secretEventCh = make(chan recordedSecretEvent, 1)
	stream := openTestStream(t, dialWithMiteCert(t, lis.Addr().String(), certAuth, "cell-b", "ns-b"), "cell-b", "ns-b")
	want := mitev1.SecretEvent{Type: activity.SecretReadType, ItemPath: "payments/deploy", RunId: "run-1", BuildNumber: 3, SecretName: "deploy"}
	msg := &mitev1.MiteMessage{Message: &mitev1.MiteMessage_SecretEvent{SecretEvent: &want}}
	if kind := miteMessageKind(msg); kind != "secret_event" {
		t.Errorf("kind = %q", kind)
	}
	if err := stream.Send(msg); err != nil {
		t.Fatalf("send: %v", err)
	}
	select {
	case got := <-rec.secretEventCh:
		if got.name != "cell-b" || got.ns != "ns-b" || *got.evt != want {
			t.Errorf("event = %+v of %s/%s, want %+v", got.evt, got.ns, got.name, &want)
		}
	case <-time.After(identityWaitBound):
		t.Fatal("no event at the handler")
	}
}
