package identity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/bus/bustest"
)

// relayFixture answers each request on the operator subject of member-b.
func relayFixture(t *testing.T, answer func(Request) []byte) Relay {
	t.Helper()
	conn, err := bus.Connect(bustest.StartDenyServer(t).URL(), bus.Config{Username: bustest.ClientUser, Password: bustest.ClientPassword, InboxPrefix: "_INBOX_operator"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	if answer != nil {
		r, err := conn.ServeSubjectRequests(bus.LedgerIdentitySubject("*", bus.IdentityKindOperator), "recorder", 1,
			func(subject string, data []byte, _ time.Time) []byte {
				var req Request
				if err := json.Unmarshal(data, &req); err != nil || subject != "varroa.ledger.identity.member-b.operator" {
					t.Errorf("request on %s: %v", subject, err)
				}
				return answer(req)
			})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.Unsubscribe() })
	}
	return Relay{Conn: conn, Cluster: "member-b", Kind: bus.IdentityKindOperator, Timeout: 10 * time.Second}
}

func encoded(t *testing.T, r Reply) []byte {
	t.Helper()
	data, err := EncodeReply(r)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestRelayToken(t *testing.T) {
	want := Subject{Purpose: PurposeForge, Tenant: "payments"}
	exp := time.Unix(1893456300, 0)
	relay := relayFixture(t, func(req Request) []byte {
		switch {
		case req.Subject == want:
			return encoded(t, Reply{Token: NewToken("signed-text", exp)})
		case req.Subject.Tenant == "refused":
			return encoded(t, Reply{Reason: ReasonRefused})
		case req.Subject.Tenant == "no key":
			return encoded(t, Reply{Reason: ReasonUnavailable})
		case req.Subject.Tenant == "empty":
			return encoded(t, Reply{})
		default:
			return []byte("not JSON")
		}
	})
	token, err := relay.Token(t.Context(), want, "main")
	if err != nil || token.Raw() != "signed-text" || !token.Expires().Equal(exp) {
		t.Fatalf("token until %v, %v", token.Expires(), err)
	}
	for tenant, target := range map[string]error{"refused": ErrRefused, "no key": ErrUnavailable, "empty": ErrUnavailable, "bad": ErrUnavailable} {
		if _, err := relay.Token(t.Context(), Subject{Tenant: tenant}, "main"); !errors.Is(err, target) || errors.Is(err, ErrNoAnswer) {
			t.Errorf("%s: %v, want %v", tenant, err, target)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := relay.Token(ctx, want, "main"); !errors.Is(err, context.Canceled) {
		t.Errorf("a context that ended: %v", err)
	}
}

func TestRelayWithNoRecorder(t *testing.T) {
	_, err := relayFixture(t, nil).Token(t.Context(), Subject{Purpose: PurposeForge, Tenant: "payments"}, "main")
	if !errors.Is(err, ErrNoAnswer) || !errors.Is(err, ErrUnavailable) {
		t.Errorf("error %v, want one that permits a new try", err)
	}
}

func TestRelayPublicKeys(t *testing.T) {
	keys := []PublicKey{{KID: "k1", State: StateCurrent, PEM: "public", Since: time.Unix(1893456000, 0).UTC()}}
	full := Reply{Issuer: "https://varroa.example.test/api/v1/identity", Audience: "varroa", Keys: keys}
	reply := full
	relay := relayFixture(t, func(req Request) []byte {
		if !req.PublicKeys || req.Subject != (Subject{}) {
			t.Errorf("request %+v", req)
		}
		return encoded(t, reply)
	})
	got, err := relay.PublicKeys(t.Context())
	if err != nil || got.Issuer != full.Issuer || got.Audience != "varroa" || len(got.Keys) != 1 || got.Keys[0] != keys[0] {
		t.Errorf("reply %+v, %v", got, err)
	}
	reply = Reply{Issuer: full.Issuer}
	if _, err := relay.PublicKeys(t.Context()); !errors.Is(err, ErrUnavailable) {
		t.Errorf("an answer with no key: %v", err)
	}
}

// TestReplyPrintsNoToken pins that only EncodeReply writes the token.
func TestReplyPrintsNoToken(t *testing.T) {
	const text = "signed-text-7d1f"
	r := Reply{Token: NewToken(text, time.Now())}
	var log bytes.Buffer
	for _, logger := range []*slog.Logger{slog.New(slog.NewTextHandler(&log, nil)), slog.New(slog.NewJSONHandler(&log, nil))} {
		logger.Info("reply", "value", r, "pointer", &r, "token", r.Token)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{fmt.Sprintf("%v %+v %#v %s", r, r, r, r), fmt.Sprintf("%v %+v", &r, &r), log.String(), string(raw)} {
		if strings.Contains(out, text) {
			t.Errorf("the output holds the token")
		}
	}
	if !bytes.Contains(encoded(t, r), []byte(text)) {
		t.Error("the message holds no token")
	}
	if _, err := DecodeReply([]byte(`{"token":"` + text + ``)); err == nil || strings.Contains(err.Error(), text) {
		t.Error("the error of a bad message is absent or holds a part of it")
	}
}
