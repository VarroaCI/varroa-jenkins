package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"
)

// checkingKeyVerifier verifies "vk_live" as the key p1 and answers CheckKey
// from a mutable key state.
type checkingKeyVerifier struct {
	mu          sync.Mutex
	revoked     bool
	unavailable bool
	groups      []string
	checks      int
}

func (c *checkingKeyVerifier) Verify(ctx context.Context, token string) (*Claims, error) {
	if token != "vk_live" {
		return nil, errors.New("invalid")
	}
	return c.CheckKey(ctx, "p1")
}

func (c *checkingKeyVerifier) CheckKey(_ context.Context, prefix string) (*Claims, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checks++
	if c.unavailable {
		return nil, fmt.Errorf("%w: store down", ErrCheckUnavailable)
	}
	if c.revoked || prefix != "p1" {
		return nil, errors.New("key revoked")
	}
	return &Claims{Subject: "bot", APIKeyPrefix: "p1", Groups: slices.Clone(c.groups)}, nil
}

func (c *checkingKeyVerifier) set(revoked, unavailable bool, groups ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.revoked, c.unavailable, c.groups = revoked, unavailable, groups
}

func (c *checkingKeyVerifier) checkCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.checks
}

// eventStreamPaths lists one request path for each event stream route.
var eventStreamPaths = []string{
	"/api/v1/stream/brood",
	"/api/v1/activity/stream",
	"/api/v1/clusters/core/controllers/ns/ctl/events",
	"/api/v1/clusters/core/controllers/ns/ctl/logs",
	"/api/v1/clusters/core/controllers/ns/ctl/mite/stream",
	"/api/v1/brood-operations/ns/op/stream",
	"/api/v1/runs/run-1/log",
	"/api/v1/pipelines/runs/stream",
	"/api/v1/pipelines/payments/stream",
	"/api/v1/assistant/sessions/s-1/events",
}

func TestAuthMiddleware_EveryEventStreamRouteHasAScope(t *testing.T) {
	for _, path := range eventStreamPaths {
		if sseScope(path) == "" {
			t.Errorf("sseScope(%q) = \"\", want a scope: the credential watch keys on it", path)
		}
	}
}

func TestAuthMiddleware_KeyStreamClosesOnEveryRoute(t *testing.T) {
	shortRecheck(t)
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "iss", 30*time.Second)
	tv := NewTicketVerifier(signer.PublicKey(), "iss")

	for _, path := range eventStreamPaths {
		t.Run(path+" with a header", func(t *testing.T) {
			kv := &checkingKeyVerifier{}
			kv.set(false, false, "viewers")
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Authorization", "Bearer vk_live")
			ended := openStream(t, &mockProvider{}, kv, tv, req)
			waitEnded(t, ended, false)
			kv.set(true, false)
			waitEnded(t, ended, true)
		})
		t.Run(path+" with a ticket", func(t *testing.T) {
			kv := &checkingKeyVerifier{}
			kv.set(false, false, "viewers")
			ticket, _, err := iss.Mint(&Claims{Subject: "bot", APIKeyPrefix: "p1", Groups: []string{"viewers"}}, sseScope(path))
			if err != nil {
				t.Fatal(err)
			}
			ended := openStream(t, &mockProvider{}, kv, tv, httptest.NewRequest(http.MethodGet, path+"?ticket="+ticket, nil))
			waitEnded(t, ended, false)
			kv.set(true, false)
			waitEnded(t, ended, true)
		})
	}
}

func TestAuthMiddleware_KeyStreamClosesWhenOwnerGroupsChange(t *testing.T) {
	shortRecheck(t)
	signer := newTestSigner(t)
	tv := NewTicketVerifier(signer.PublicKey(), "iss")
	kv := &checkingKeyVerifier{}
	kv.set(false, false, "viewers")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/activity/stream", nil)
	req.Header.Set("Authorization", "Bearer vk_live")
	ended := openStream(t, &mockProvider{}, kv, tv, req)
	waitEnded(t, ended, false)
	kv.set(false, false, "viewers", "varroa-admins")
	waitEnded(t, ended, true)
}

func TestAuthMiddleware_KeyStreamStaysOpenWhileCheckUnavailable(t *testing.T) {
	shortRecheck(t)
	signer := newTestSigner(t)
	tv := NewTicketVerifier(signer.PublicKey(), "iss")
	kv := &checkingKeyVerifier{}
	kv.set(false, false, "viewers")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/activity/stream", nil)
	req.Header.Set("Authorization", "Bearer vk_live")
	ended := openStream(t, &mockProvider{}, kv, tv, req)
	waitEnded(t, ended, false)

	kv.set(false, true, "viewers")
	before := kv.checkCount()
	waitEnded(t, ended, false)
	if kv.checkCount() <= before {
		t.Errorf("key checks = %d, want more than %d: the stream must check again", kv.checkCount(), before)
	}

	kv.set(true, false)
	waitEnded(t, ended, true)
}

func TestAuthMiddleware_TicketOfAPIKeyChecksKey(t *testing.T) {
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "iss", 30*time.Second)
	tv := NewTicketVerifier(signer.PublicKey(), "iss")
	kv := &checkingKeyVerifier{}

	serve := func() (*httptest.ResponseRecorder, *Claims) {
		ticket, _, err := iss.Mint(&Claims{Subject: "bot", APIKeyPrefix: "p1", Groups: []string{"stale"}}, "activity")
		if err != nil {
			t.Fatal(err)
		}
		var got *Claims
		next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = ClaimsFromContext(r.Context()) })
		rec := httptest.NewRecorder()
		AuthMiddleware(&mockProvider{}, kv, tv, nil, nil, next, slog.Default()).
			ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/activity/stream?ticket="+ticket, nil))
		return rec, got
	}

	kv.set(false, false, "viewers")
	rec, got := serve()
	if rec.Code != http.StatusOK || got == nil {
		t.Fatalf("live key: status %d, claims %v; want 200", rec.Code, got)
	}
	if !slices.Equal(got.Groups, []string{"viewers"}) || got.APIKeyPrefix != "p1" {
		t.Errorf("claims = groups %v prefix %q, want the present groups [viewers] and prefix p1", got.Groups, got.APIKeyPrefix)
	}

	kv.set(true, false)
	if rec, got := serve(); rec.Code != http.StatusUnauthorized || got != nil {
		t.Fatalf("revoked key: status %d, claims %v; want 401 and no claims", rec.Code, got)
	}
}

func TestStreamCheck_KeyWithoutVerifierRefused(t *testing.T) {
	check := streamCheck(&mockProvider{}, nil, &Claims{APIKeyPrefix: "p1"})
	if check == nil {
		t.Fatal("streamCheck of an API key answered no check")
	}
	if _, err := check(context.Background()); !errors.Is(err, ErrNoKeyChecker) {
		t.Errorf("err = %v, want ErrNoKeyChecker", err)
	}

	if check := streamCheck(&mockProvider{}, nil, &Claims{Subject: "idp"}); check != nil {
		t.Error("streamCheck of an IdP session answered a check, want nil")
	}
}

// expiringProvider verifies "idp-jwt" as an IdP session that expires at exp.
type expiringProvider struct{ exp time.Time }

func (e *expiringProvider) Mode() AuthMode { return AuthModeOIDC }
func (e *expiringProvider) Verify(_ context.Context, token string) (*Claims, error) {
	if token != "idp-jwt" {
		return nil, errors.New("invalid")
	}
	return &Claims{Subject: "idp-user", Groups: []string{"viewers"}, ExpiresAt: e.exp}, nil
}
func (e *expiringProvider) CookieDomain() string              { return "" }
func (e *expiringProvider) Discovery() ([]byte, []byte, bool) { return nil, nil, false }

// TestAuthMiddleware_SessionStreamClosesAtExpiry pins that an open stream of
// an IdP session closes at the session expiry on every route. An IdP session
// has no check, so only the expiry ends the stream. A ticket carries the
// expiry in whole seconds.
func TestAuthMiddleware_SessionStreamClosesAtExpiry(t *testing.T) {
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "iss", 30*time.Second)
	tv := NewTicketVerifier(signer.PublicKey(), "iss")

	for _, path := range eventStreamPaths {
		t.Run(path+" with a header", func(t *testing.T) {
			t.Parallel()
			p := &expiringProvider{exp: time.Now().Add(3 * time.Second)}
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Authorization", "Bearer idp-jwt")
			ended := openStream(t, p, nil, tv, req)
			waitEnded(t, ended, false)
			waitEnded(t, ended, true)
		})
		t.Run(path+" with a ticket", func(t *testing.T) {
			t.Parallel()
			exp := time.Unix(time.Now().Unix()+4, 0)
			ticket, _, err := iss.Mint(&Claims{Subject: "idp-user", Groups: []string{"viewers"}, ExpiresAt: exp}, sseScope(path))
			if err != nil {
				t.Fatal(err)
			}
			ended := openStream(t, &mockProvider{}, nil, tv, httptest.NewRequest(http.MethodGet, path+"?ticket="+ticket, nil))
			waitEnded(t, ended, false)
			waitEnded(t, ended, true)
		})
	}
}

// TestAuthMiddleware_LocalSessionStreamClosesAtExpiry pins that the account
// check keeps the session expiry, so a local session stream closes at the
// expiry before the next check.
func TestAuthMiddleware_LocalSessionStreamClosesAtExpiry(t *testing.T) {
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "iss", 30*time.Second)
	tv := NewTicketVerifier(signer.PublicKey(), "iss")
	p := &checkingProvider{}
	p.set(false, "viewers")

	exp := time.Unix(time.Now().Unix()+4, 0)
	ticket, _, err := iss.Mint(&Claims{Subject: "alice", UserUID: "uid-alice", ExpiresAt: exp}, "activity")
	if err != nil {
		t.Fatal(err)
	}
	ended := openStream(t, p, nil, tv, httptest.NewRequest(http.MethodGet, "/api/v1/activity/stream?ticket="+ticket, nil))
	waitEnded(t, ended, false)
	waitEnded(t, ended, true)
	if got := p.checkCount(); got != 1 {
		t.Errorf("account checks = %d, want 1: the expiry, not a check, closes the stream", got)
	}
}

// TestAuthMiddleware_TicketOfExpiredSessionRefused pins that a ticket minted
// before the session expiry and used after it gets 401, so the dashboard
// shows the sign-in page.
func TestAuthMiddleware_TicketOfExpiredSessionRefused(t *testing.T) {
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "iss", 30*time.Second)
	tv := NewTicketVerifier(signer.PublicKey(), "iss")

	ticket, _, err := iss.Mint(&Claims{Subject: "idp-user", ExpiresAt: time.Now().Add(-2 * time.Second)}, "activity")
	if err != nil {
		t.Fatal(err)
	}
	called := false
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true })
	rec := httptest.NewRecorder()
	AuthMiddleware(&mockProvider{}, nil, tv, nil, nil, next, slog.Default()).
		ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/activity/stream?ticket="+ticket, nil))
	if rec.Code != http.StatusUnauthorized || called {
		t.Fatalf("status %d, handler called %v; want 401 and no handler call", rec.Code, called)
	}
}

// TestWatchStream_NoCheckNoExpiryKeepsContext pins that a credential with no
// check and no session expiry gets the request context unchanged.
func TestWatchStream_NoCheckNoExpiryKeepsContext(t *testing.T) {
	ctx := context.Background()
	got, stop := watchStream(ctx, nil, &Claims{Subject: "bot"}, slog.Default())
	defer stop()
	if got != ctx {
		t.Error("watchStream wrapped the context, want it unchanged")
	}
}
