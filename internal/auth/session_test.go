package auth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"
)

// checkingProvider verifies "local-jwt" as a local session of alice and
// answers CheckSession from a mutable account state.
type checkingProvider struct {
	mu     sync.Mutex
	gone   bool
	groups []string
	checks int
}

func (c *checkingProvider) Mode() AuthMode { return AuthModeLocal }
func (c *checkingProvider) Verify(_ context.Context, token string) (*Claims, error) {
	if token != "local-jwt" {
		return nil, errors.New("invalid")
	}
	return c.CheckSession(&Claims{Subject: "alice", UserUID: "uid-alice", Groups: []string{"stale"}})
}
func (c *checkingProvider) CookieDomain() string              { return "" }
func (c *checkingProvider) Discovery() ([]byte, []byte, bool) { return nil, nil, false }
func (c *checkingProvider) CheckSession(in *Claims) (*Claims, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checks++
	if c.gone || in.UserUID != "uid-alice" {
		return nil, errors.New("account gone")
	}
	out := *in
	out.Groups = slices.Clone(c.groups)
	return &out, nil
}

func (c *checkingProvider) set(gone bool, groups ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gone, c.groups = gone, groups
}

func (c *checkingProvider) checkCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.checks
}

// shortRecheck makes open streams check their credential every few milliseconds.
func shortRecheck(t *testing.T) {
	t.Helper()
	prev := streamRecheckInterval
	streamRecheckInterval = 5 * time.Millisecond
	t.Cleanup(func() { streamRecheckInterval = prev })
}

func TestCheckSession_ClaimsWithoutUIDPassUnchanged(t *testing.T) {
	in := &Claims{Subject: "idp-user", Groups: []string{"a"}}
	out, err := CheckSession(&mockProvider{}, in)
	if err != nil || out != in {
		t.Fatalf("CheckSession = %v, %v; want the input claims", out, err)
	}
}

func TestCheckSession_UIDWithoutCheckerRefused(t *testing.T) {
	_, err := CheckSession(&mockProvider{}, &Claims{Subject: "alice", UserUID: "uid-alice"})
	if !errors.Is(err, ErrNoSessionChecker) {
		t.Fatalf("err = %v, want ErrNoSessionChecker", err)
	}
}

func TestMultiProvider_CheckSessionDelegatesToLocal(t *testing.T) {
	loc := &checkingProvider{}
	loc.set(false, "viewers")
	m := NewMultiProvider(&fakeIssuerProvider{}, loc, "https://bff.example.com")
	out, err := CheckSession(m, &Claims{Subject: "local:alice", UserUID: "uid-alice"})
	if err != nil || !slices.Equal(out.Groups, []string{"viewers"}) {
		t.Fatalf("CheckSession = %v, %v; want groups [viewers]", out, err)
	}

	plain := NewMultiProvider(&fakeIssuerProvider{}, &fakeIssuerProvider{}, "https://bff.example.com")
	if _, err := CheckSession(plain, &Claims{UserUID: "uid-alice"}); !errors.Is(err, ErrNoSessionChecker) {
		t.Fatalf("local provider without a checker: err = %v, want ErrNoSessionChecker", err)
	}
}

func TestAuthMiddleware_TicketOfLocalSessionReadsAccount(t *testing.T) {
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "iss", 30*time.Second)
	tv := NewTicketVerifier(signer.PublicKey(), "iss")
	p := &checkingProvider{}

	serve := func() (*httptest.ResponseRecorder, *Claims) {
		ticket, _, err := iss.Mint(&Claims{Subject: "alice", UserUID: "uid-alice", Groups: []string{"varroa-admins"}}, "brood")
		if err != nil {
			t.Fatal(err)
		}
		var got *Claims
		next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = ClaimsFromContext(r.Context()) })
		rec := httptest.NewRecorder()
		AuthMiddleware(p, nil, tv, nil, nil, next, slog.Default()).
			ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/stream/brood?ticket="+ticket, nil))
		return rec, got
	}

	p.set(false, "viewers")
	rec, got := serve()
	if rec.Code != http.StatusOK || got == nil {
		t.Fatalf("live account: status %d, claims %v", rec.Code, got)
	}
	if !slices.Equal(got.Groups, []string{"viewers"}) {
		t.Errorf("groups = %v, want the present groups [viewers]", got.Groups)
	}

	p.set(true)
	if rec, got := serve(); rec.Code != http.StatusUnauthorized || got != nil {
		t.Fatalf("deleted account: status %d, claims %v; want 401", rec.Code, got)
	}
}

// openStream serves one request through the middleware. The handler blocks
// until its request context ends or the test ends. ended closes when the
// handler returns.
func openStream(t *testing.T, p Provider, kv APIKeyVerifier, tv *TicketVerifier, req *http.Request) (ended chan struct{}) {
	t.Helper()
	ended = make(chan struct{})
	stop := make(chan struct{})
	t.Cleanup(func() {
		close(stop)
		<-ended
	})
	next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-stop:
		}
	})
	go func() {
		defer close(ended)
		AuthMiddleware(p, kv, tv, nil, nil, next, slog.Default()).ServeHTTP(httptest.NewRecorder(), req)
	}()
	return ended
}

// waitEnded checks the stream state. An open stream is checked for 100 ms,
// about twenty account checks. A close is awaited for up to 5 seconds.
func waitEnded(t *testing.T, ended chan struct{}, want bool) {
	t.Helper()
	wait := 100 * time.Millisecond
	if want {
		wait = 5 * time.Second
	}
	select {
	case <-ended:
		if !want {
			t.Fatal("the stream ended, want it open")
		}
	case <-time.After(wait):
		if want {
			t.Fatal("the stream stayed open, want it closed")
		}
	}
}

func TestAuthMiddleware_StreamClosesWhenLocalAccountChanges(t *testing.T) {
	shortRecheck(t)
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "iss", 30*time.Second)
	tv := NewTicketVerifier(signer.PublicKey(), "iss")

	for _, tc := range []struct {
		name   string
		change func(p *checkingProvider)
	}{
		{"account deleted", func(p *checkingProvider) { p.set(true) }},
		{"group removed", func(p *checkingProvider) { p.set(false) }},
		{"group added", func(p *checkingProvider) { p.set(false, "viewers", "varroa-admins") }},
	} {
		t.Run(tc.name+" with a ticket", func(t *testing.T) {
			p := &checkingProvider{}
			p.set(false, "viewers")
			ticket, _, err := iss.Mint(&Claims{Subject: "alice", UserUID: "uid-alice"}, "activity")
			if err != nil {
				t.Fatal(err)
			}
			ended := openStream(t, p, nil, tv, httptest.NewRequest(http.MethodGet, "/api/v1/activity/stream?ticket="+ticket, nil))
			waitEnded(t, ended, false)
			tc.change(p)
			waitEnded(t, ended, true)
		})
		t.Run(tc.name+" with a session token", func(t *testing.T) {
			p := &checkingProvider{}
			p.set(false, "viewers")
			req := httptest.NewRequest(http.MethodGet, "/api/v1/activity/stream", nil)
			req.Header.Set("Authorization", "Bearer local-jwt")
			ended := openStream(t, p, nil, tv, req)
			waitEnded(t, ended, false)
			tc.change(p)
			waitEnded(t, ended, true)
		})
	}
}

func TestAuthMiddleware_NoWatchWithoutACheckedCredential(t *testing.T) {
	shortRecheck(t)
	signer := newTestSigner(t)
	iss := NewTicketIssuer(signer, "iss", 30*time.Second)
	tv := NewTicketVerifier(signer.PublicKey(), "iss")

	t.Run("a request that is not a stream", func(t *testing.T) {
		p := &checkingProvider{}
		p.set(false, "viewers")
		req := httptest.NewRequest(http.MethodGet, "/api/v1/settings", nil)
		req.Header.Set("Authorization", "Bearer local-jwt")
		ended := openStream(t, p, nil, tv, req)
		waitEnded(t, ended, false)
		before := p.checkCount()
		p.set(true)
		waitEnded(t, ended, false)
		if p.checkCount() != before {
			t.Errorf("account checks = %d, want %d: a plain request has no watch", p.checkCount(), before)
		}
	})

	t.Run("an API key on a request that is not a stream", func(t *testing.T) {
		kv := &checkingKeyVerifier{}
		kv.set(false, false, "viewers")
		req := httptest.NewRequest(http.MethodGet, "/api/v1/settings", nil)
		req.Header.Set("Authorization", "Bearer vk_live")
		ended := openStream(t, &checkingProvider{}, kv, tv, req)
		waitEnded(t, ended, false)
		before := kv.checkCount()
		kv.set(true, false)
		waitEnded(t, ended, false)
		if kv.checkCount() != before {
			t.Errorf("key checks = %d, want %d: a plain request has no watch", kv.checkCount(), before)
		}
	})

	t.Run("a stream ticket of an IdP session", func(t *testing.T) {
		p := &checkingProvider{}
		p.set(true)
		ticket, _, err := iss.Mint(&Claims{Subject: "apikey-user"}, "brood")
		if err != nil {
			t.Fatal(err)
		}
		ended := openStream(t, p, nil, tv, httptest.NewRequest(http.MethodGet, "/api/v1/stream/brood?ticket="+ticket, nil))
		waitEnded(t, ended, false)
		if p.checkCount() != 0 {
			t.Errorf("account checks = %d, want 0", p.checkCount())
		}
	})
}
