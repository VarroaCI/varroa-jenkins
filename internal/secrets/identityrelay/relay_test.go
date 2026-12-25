package identityrelay

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/bus/bustest"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

// relayFixture answers each request on the operator subject of member-b.
func relayFixture(t *testing.T, answer func(identity.Request) []byte) Relay {
	t.Helper()
	conn, err := bus.Connect(bustest.StartDenyServer(t).URL(), bus.Config{Username: bustest.ClientUser, Password: bustest.ClientPassword, InboxPrefix: "_INBOX_operator"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	if answer != nil {
		r, err := conn.ServeSubjectRequests(bus.LedgerIdentitySubject("*", bus.IdentityKindOperator), "recorder", 1,
			func(subject string, data []byte, _ time.Time) []byte {
				var req identity.Request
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

func encoded(t *testing.T, r identity.Reply) []byte {
	t.Helper()
	data, err := identity.EncodeReply(r)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestRelayToken(t *testing.T) {
	want := identity.Subject{Purpose: identity.PurposeForge, Tenant: "payments"}
	exp := time.Unix(1893456300, 0)
	relay := relayFixture(t, func(req identity.Request) []byte {
		switch {
		case req.Subject == want:
			return encoded(t, identity.Reply{Token: identity.NewToken("signed-text", exp)})
		case req.Subject.Tenant == "refused":
			return encoded(t, identity.Reply{Reason: identity.ReasonRefused})
		case req.Subject.Tenant == "no key":
			return encoded(t, identity.Reply{Reason: identity.ReasonUnavailable})
		case req.Subject.Tenant == "empty":
			return encoded(t, identity.Reply{})
		default:
			return []byte("not JSON")
		}
	})
	token, err := relay.Token(t.Context(), want, "main")
	if err != nil || token.Raw() != "signed-text" || !token.Expires().Equal(exp) {
		t.Fatalf("token until %v, %v", token.Expires(), err)
	}
	for tenant, target := range map[string]error{"refused": identity.ErrRefused, "no key": identity.ErrUnavailable, "empty": identity.ErrUnavailable, "bad": identity.ErrUnavailable} {
		if _, err := relay.Token(t.Context(), identity.Subject{Tenant: tenant}, "main"); !errors.Is(err, target) || errors.Is(err, identity.ErrNoAnswer) {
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
	_, err := relayFixture(t, nil).Token(t.Context(), identity.Subject{Purpose: identity.PurposeForge, Tenant: "payments"}, "main")
	if !errors.Is(err, identity.ErrNoAnswer) || !errors.Is(err, identity.ErrUnavailable) {
		t.Errorf("error %v, want one that permits a new try", err)
	}
}

func TestRelayPublicKeys(t *testing.T) {
	keys := []identity.PublicKey{{KID: "k1", State: identity.StateCurrent, PEM: "public", Since: time.Unix(1893456000, 0).UTC()}}
	full := identity.Reply{Issuer: "https://varroa.example.test/api/v1/identity", Audience: "varroa", Keys: keys}
	reply := full
	relay := relayFixture(t, func(req identity.Request) []byte {
		if !req.PublicKeys || req.Subject != (identity.Subject{}) {
			t.Errorf("request %+v", req)
		}
		return encoded(t, reply)
	})
	got, err := relay.PublicKeys(t.Context())
	if err != nil || got.Issuer != full.Issuer || got.Audience != "varroa" || len(got.Keys) != 1 || got.Keys[0] != keys[0] {
		t.Errorf("reply %+v, %v", got, err)
	}
	reply = identity.Reply{Issuer: full.Issuer}
	if _, err := relay.PublicKeys(t.Context()); !errors.Is(err, identity.ErrUnavailable) {
		t.Errorf("an answer with no key: %v", err)
	}
}
