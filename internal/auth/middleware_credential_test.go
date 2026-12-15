package auth

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// countingSchedule matches the token "sched" and counts its calls.
type countingSchedule struct {
	calls int
}

func (c *countingSchedule) Verify(_ context.Context, token string) (*Claims, bool, error) {
	c.calls++
	if token != "sched" {
		return nil, false, nil
	}
	return &Claims{Subject: "schedule-user"}, true, nil
}

// credentialKindMiddleware checks that each branch of AuthMiddlewareWith sets
// the kind of its credential, and that a bearer header wins over a cookie.
func credentialKindMiddleware(t *testing.T) {
	logger := slog.Default()
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "iss", 30*time.Second)
	tv := NewTicketVerifier(signer.PublicKey(), "iss")
	ticket, _, err := iss.Mint(&Claims{Subject: "alice"}, "brood")
	if err != nil {
		t.Fatalf("mint ticket: %v", err)
	}

	cases := []struct {
		name   string
		path   string
		setup  func(r *http.Request)
		kind   CredentialKind
		prefix string
	}{
		{"session", "/api/v1/controllers", func(r *http.Request) { r.Header.Set("Authorization", "Bearer valid-jwt") }, "session", ""},
		{"apikey", "/api/v1/controllers", func(r *http.Request) { r.Header.Set("Authorization", "Bearer vk_prefix.secret") }, "apikey", "prefix"},
		{"schedule", "/api/v1/controllers", func(r *http.Request) { r.Header.Set("Authorization", "Bearer sched") }, "schedule", ""},
		{"tenantagent", "/api/v1/controllers", func(r *http.Request) { r.Header.Set("Authorization", "Bearer agent-token") }, "tenantagent", ""},
		{"ticket", "/api/v1/stream/brood?ticket=" + ticket, func(*http.Request) {}, "ticket", ""},
		{"bearer-beats-cookie", "/api/v1/controllers", func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer vk_prefix.secret")
			r.AddCookie(&http.Cookie{Name: "varroa_token", Value: "valid-jwt"})
		}, "apikey", "prefix"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got Credential
			var ok bool
			next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got, ok = CredentialFrom(r.Context())
			})
			cfg := MiddlewareConfig{
				Provider:            &mockProvider{},
				KeyVerifier:         &mockKeyVerifier{},
				TicketVerifier:      tv,
				ScheduleVerifier:    &countingSchedule{},
				TenantAgentVerifier: stubTenantAgent{},
			}
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			tc.setup(req)
			rec := httptest.NewRecorder()
			AuthMiddlewareWith(cfg, next, logger).ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("code %d, body %s", rec.Code, rec.Body.String())
			}
			if !ok || got.Kind != tc.kind || got.KeyPrefix != tc.prefix {
				t.Fatalf("credential %+v ok %v, want kind %s prefix %q", got, ok, tc.kind, tc.prefix)
			}
		})
	}
}
