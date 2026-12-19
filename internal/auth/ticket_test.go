package auth

import (
	"context"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/signing"
)

func newTestSigner(t *testing.T) *signing.Signer {
	t.Helper()
	s, err := signing.New()
	if err != nil {
		t.Fatalf("signing.New: %v", err)
	}
	return s
}

func TestTicket_MintVerifyRoundTrip(t *testing.T) {
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "https://bff.example", 30*time.Second)
	ver := NewTicketVerifier(signer.PublicKey(), "https://bff.example")

	pwdAt := time.Unix(1_765_000_000, 0)
	caller := &Claims{Subject: "alice", Email: "a@x", Name: "Alice", PreferredUsername: "alice", Groups: []string{"devs"}, UserUID: "uid-alice", PasswordAt: pwdAt}
	ticket, ttl, err := iss.Mint(caller, "controller:ns/ctl")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if ttl != 30 {
		t.Errorf("ttl = %d, want 30", ttl)
	}

	got, err := ver.Verify(context.Background(), ticket, "controller:ns/ctl")
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if got.Subject != "alice" || got.Name != "Alice" || len(got.Groups) != 1 {
		t.Errorf("claims not carried through: %+v", got)
	}
	if got.PreferredUsername != "alice" {
		t.Errorf("PreferredUsername = %q, want %q (ticket must carry it for kind:User bindings)", got.PreferredUsername, "alice")
	}
	if got.UserUID != "uid-alice" {
		t.Errorf("UserUID = %q, want uid-alice (the middleware checks the account of a local session ticket)", got.UserUID)
	}
	if !got.PasswordAt.Equal(pwdAt) {
		t.Errorf("PasswordAt = %v, want %v (the session check compares it with the account)", got.PasswordAt, pwdAt)
	}
}

// TestTicket_NoPasswordTimeStaysZero pins that a ticket of a caller without a
// password time carries none.
func TestTicket_NoPasswordTimeStaysZero(t *testing.T) {
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "iss", 30*time.Second)
	ver := NewTicketVerifier(signer.PublicKey(), "iss")
	ticket, _, err := iss.Mint(&Claims{Subject: "a"}, "brood")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	got, err := ver.Verify(context.Background(), ticket, "brood")
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !got.PasswordAt.IsZero() {
		t.Errorf("PasswordAt = %v, want zero", got.PasswordAt)
	}
}

// TestTicket_CarriesSessionExpiry pins that a ticket carries the expiry of
// the session that minted it, in whole seconds, so the stream it opens closes
// at that time.
func TestTicket_CarriesSessionExpiry(t *testing.T) {
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "iss", 30*time.Second)
	ver := NewTicketVerifier(signer.PublicKey(), "iss")

	exp := time.Unix(time.Now().Unix()+3600, 0)
	ticket, _, err := iss.Mint(&Claims{Subject: "idp-user", ExpiresAt: exp}, "brood")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	got, err := ver.Verify(context.Background(), ticket, "brood")
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !got.ExpiresAt.Equal(exp) {
		t.Errorf("ExpiresAt = %v, want the session expiry %v", got.ExpiresAt, exp)
	}

	ticket, _, err = iss.Mint(&Claims{Subject: "bot", APIKeyPrefix: "p1"}, "brood")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	got, err = ver.Verify(context.Background(), ticket, "brood")
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !got.ExpiresAt.IsZero() {
		t.Errorf("ExpiresAt = %v, want zero for a credential without a session expiry", got.ExpiresAt)
	}
}

// TestTicket_SessionExpiredRejected pins that a ticket minted shortly before
// the session expiry opens no stream after that expiry, while the ticket
// itself is still valid.
func TestTicket_SessionExpiredRejected(t *testing.T) {
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "iss", 30*time.Second)
	ver := NewTicketVerifier(signer.PublicKey(), "iss")

	ticket, _, err := iss.Mint(&Claims{Subject: "idp-user", ExpiresAt: time.Now().Add(-2 * time.Second)}, "brood")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if _, err := ver.Verify(context.Background(), ticket, "brood"); err == nil {
		t.Error("Verify accepted a ticket of an expired session")
	}
}

func TestTicket_ScopeMismatchRejected(t *testing.T) {
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "iss", 30*time.Second)
	ver := NewTicketVerifier(signer.PublicKey(), "iss")

	ticket, _, _ := iss.Mint(&Claims{Subject: "a"}, "controller:ns/a")
	if _, err := ver.Verify(context.Background(), ticket, "controller:ns/b"); err == nil {
		t.Error("expected scope-mismatch rejection")
	}
	if _, err := ver.Verify(context.Background(), ticket, "brood"); err == nil {
		t.Error("ticket for a controller must not open the brood stream")
	}
}

func TestTicket_ReplayRejected(t *testing.T) {
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "iss", 30*time.Second)
	ver := NewTicketVerifier(signer.PublicKey(), "iss")

	ticket, _, _ := iss.Mint(&Claims{Subject: "a"}, "brood")
	if _, err := ver.Verify(context.Background(), ticket, "brood"); err != nil {
		t.Fatalf("first Verify: %v", err)
	}
	if _, err := ver.Verify(context.Background(), ticket, "brood"); err == nil {
		t.Error("replayed ticket must be rejected (single use)")
	}
}

func TestTicket_ExpiredRejected(t *testing.T) {
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "iss", time.Millisecond) // very short TTL
	ver := NewTicketVerifier(signer.PublicKey(), "iss")

	ticket, _, _ := iss.Mint(&Claims{Subject: "a"}, "brood")
	time.Sleep(1100 * time.Millisecond) // exp is unix-second granularity
	if _, err := ver.Verify(context.Background(), ticket, "brood"); err == nil {
		t.Error("expired ticket must be rejected")
	}
}

func TestTicket_WrongIssuerRejected(t *testing.T) {
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "issuer-A", 30*time.Second)
	ver := NewTicketVerifier(signer.PublicKey(), "issuer-B")

	ticket, _, _ := iss.Mint(&Claims{Subject: "a"}, "brood")
	if _, err := ver.Verify(context.Background(), ticket, "brood"); err == nil {
		t.Error("ticket from a different issuer must be rejected")
	}
}

func TestTicket_NonTicketRejected(t *testing.T) {
	signer := newTestSigner(t)
	ver := NewTicketVerifier(signer.PublicKey(), "iss")
	// A bare JWT (no vst_ prefix) — e.g. a session token presented as a ticket.
	if _, err := ver.Verify(context.Background(), "eyJhbGc.payload.sig", "brood"); err == nil {
		t.Error("a non-ticket token must be rejected")
	}
}

func TestSSEScope(t *testing.T) {
	cases := map[string]string{
		"/api/v1/activity/stream":                              "activity",
		"/api/v1/stream/brood":                                 "brood",
		"/api/v1/controllers/ns/ctl/events":                    "",
		"/api/v1/controllers/ns/ctl/logs":                      "",
		"/api/v1/clusters/core/controllers/ns/ctl/events":      "controller:core/ns/ctl",
		"/api/v1/clusters/core/controllers/ns/ctl/logs":        "controller:core/ns/ctl",
		"/api/v1/clusters/core/controllers/ns/ctl/mite/stream": "controller:core/ns/ctl",
		"/api/v1/clusters/core/controllers/ns/ctl/mite":        "",
		"/api/v1/clusters/core/controllers/ns/ctl/plugins":     "",
		"/api/v1/clusters/core/controllers/ns/ctl/x/stream":    "",
		"/api/v1/clusters/core/controllers/ns/ctl/x/events":    "",
		"/api/v1/controllers/ns/ctl":                           "",
		"/api/v1/controllers":                                  "",
		"/api/v1/settings":                                     "",
		"/api/v1/brood-operations/a/b/stream":                  "broodop:a/b",
		"/api/v1/brood-operations/ns/name/stream":              "broodop:ns/name",
		"/api/v1/brood-operations":                             "",
		"/api/v1/brood-operations/preview":                     "",
		"/api/v1/brood-operations/ns/name":                     "",
		"/api/v1/brood-operations/ns/name/suspend":             "",
		"/api/v1/runs/run-123/log":                             "run:run-123",
		"/api/v1/runs/run-123":                                 "",
		"/api/v1/runs/run-123/artifacts":                       "",
		"/api/v1/pipelines/payments/stream":                    "pipelines:payments",
		"/api/v1/pipelines/runs/stream":                        "pipelines-runs",
		"/api/v1/pipelines//stream":                            "",
		"/api/v1/pipelines/payments/cell":                      "",
		"/api/v1/assistant/sessions/s-1/events":                "assistant:s-1",
		"/api/v1/assistant/sessions/s-1":                       "",
		"/api/v1/assistant/sessions//events":                   "",
	}
	for path, want := range cases {
		if got := sseScope(path); got != want {
			t.Errorf("sseScope(%q) = %q, want %q", path, got, want)
		}
	}
}

// TestTicket_CarriesAPIKeyPrefix proves the key prefix of a minted ticket
// survives the verify, and that a ticket without a prefix verifies with none.
func TestTicket_CarriesAPIKeyPrefix(t *testing.T) {
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "iss", time.Minute)
	ver := NewTicketVerifier(signer.PublicKey(), "iss")

	ticket, _, err := iss.Mint(&Claims{Subject: "bot", APIKeyPrefix: "p1"}, "activity")
	if err != nil {
		t.Fatal(err)
	}
	got, err := ver.Verify(context.Background(), ticket, "activity")
	if err != nil {
		t.Fatal(err)
	}
	if got.APIKeyPrefix != "p1" {
		t.Errorf("APIKeyPrefix = %q, want p1", got.APIKeyPrefix)
	}

	plain, _, err := iss.Mint(&Claims{Subject: "idp"}, "activity")
	if err != nil {
		t.Fatal(err)
	}
	got, err = ver.Verify(context.Background(), plain, "activity")
	if err != nil {
		t.Fatal(err)
	}
	if got.APIKeyPrefix != "" {
		t.Errorf("APIKeyPrefix = %q, want none", got.APIKeyPrefix)
	}
}

// TestTicket_AssistantScopeBinds proves an assistant ticket opens only the
// session it was minted for.
func TestTicket_AssistantScopeBinds(t *testing.T) {
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "iss", time.Minute)
	ver := NewTicketVerifier(signer.PublicKey(), "iss")
	ticket, _, err := iss.Mint(&Claims{Subject: "a"}, "assistant:s-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ver.Verify(context.Background(), ticket, "assistant:s-1"); err != nil {
		t.Errorf("own session: %v", err)
	}
	if _, err := ver.Verify(context.Background(), ticket, "assistant:s-2"); err == nil {
		t.Error("a ticket for session s-1 opened session s-2")
	}
}
