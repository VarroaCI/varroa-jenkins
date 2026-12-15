package oauthserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// tokenAnswer is the 200 answer of the token route.
type tokenAnswer struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
}

// grantOf reads the grant of a token of the store, by its prefix.
func grantOf(t *testing.T, st *store.Store, prefix, token string) (*store.GrantRecord, uint64) {
	t.Helper()
	id, ok := store.TokenGrantID(prefix, token)
	if !ok {
		t.Fatal("the token has no grant ID")
	}
	key, _ := store.GrantKey(id)
	rec, rev, err := st.ReadGrant(context.Background(), key)
	if err != nil {
		t.Fatalf("read grant: %v", err)
	}
	return rec, rev
}

// grantKeyOf gives the store key of the grant of a token.
func grantKeyOf(t *testing.T, prefix, token string) string {
	t.Helper()
	id, ok := store.TokenGrantID(prefix, token)
	if !ok {
		t.Fatal("the token has no grant ID")
	}
	key, _ := store.GrantKey(id)
	return key
}

// TestCodeCommit checks the code redemption and its commit (R28, R29, R30).
func TestCodeCommit(t *testing.T) {
	t.Run("owner deleted after the callback leaves the grant unchanged", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		code := f.codeFor(validAuthorizeQuery())
		key := soleGrantKey(t, st)
		delete(f.users.users, "alice")
		rec := f.token(codeForm(code, testVerifier))
		if rec.Code != http.StatusBadRequest || errorOf(rec) != "invalid_grant" {
			t.Fatalf("code %d, error %q; want 400 invalid_grant", rec.Code, errorOf(rec))
		}
		if strings.Contains(rec.Body.String(), "access_token") {
			t.Fatal("a token left the BFF")
		}
		g, _, err := st.ReadGrant(context.Background(), key)
		if err != nil {
			t.Fatalf("read grant: %v", err)
		}
		if g.Grant.AuthCodeConsumedAt != 0 || g.Grant.RevokedAt != 0 {
			t.Fatal("the grant changed")
		}
	})

	t.Run("a grant revoked before the redemption with the owner gone is invalid_grant", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		code := f.codeFor(validAuthorizeQuery())
		key := soleGrantKey(t, st)
		if err := st.Revoke(context.Background(), key, "client", ""); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		delete(f.users.users, "alice")
		rec := f.token(codeForm(code, testVerifier))
		if rec.Code != http.StatusBadRequest || errorOf(rec) != "invalid_grant" {
			t.Fatalf("code %d, error %q; want 400 invalid_grant", rec.Code, errorOf(rec))
		}
	})

	t.Run("a grant revoked by its user with a live owner is expired_token", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		code := f.codeFor(validAuthorizeQuery())
		key := soleGrantKey(t, st)
		if err := st.Revoke(context.Background(), key, "client", ""); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		rec := f.token(codeForm(code, testVerifier))
		if rec.Code != http.StatusBadRequest || errorOf(rec) != "expired_token" {
			t.Fatalf("code %d, error %q; want 400 expired_token", rec.Code, errorOf(rec))
		}
	})

	t.Run("the User object replaced by another UID is invalid_grant", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		code := f.codeFor(validAuthorizeQuery())
		f.users.users["alice"].UID = "uid-2"
		rec := f.token(codeForm(code, testVerifier))
		if rec.Code != http.StatusBadRequest || errorOf(rec) != "invalid_grant" {
			t.Fatalf("code %d, error %q; want 400 invalid_grant", rec.Code, errorOf(rec))
		}
	})

	t.Run("an owner read error is 503 with no token and the grant unchanged", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		code := f.codeFor(validAuthorizeQuery())
		key := soleGrantKey(t, st)
		f.users.err = errors.New("api server unavailable")
		rec := f.token(codeForm(code, testVerifier))
		if rec.Code != http.StatusServiceUnavailable || errorOf(rec) != "temporarily_unavailable" {
			t.Fatalf("code %d, error %q; want 503", rec.Code, errorOf(rec))
		}
		if strings.Contains(rec.Body.String(), "access_token") {
			t.Fatal("a token left the BFF")
		}
		g, _, err := st.ReadGrant(context.Background(), key)
		if err != nil {
			t.Fatalf("read grant: %v", err)
		}
		if g.Grant.AuthCodeConsumedAt != 0 {
			t.Fatal("the grant was consumed")
		}
	})

	t.Run("a fault and then a retry succeeds", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		code := f.codeFor(validAuthorizeQuery())
		realCommit := f.s.commit
		var calls atomic.Int32
		f.s.commit = func(ctx context.Context, key string, rev uint64, old, staged *store.GrantRecord, d time.Duration) (store.Outcome, *store.GrantRecord, error) {
			if calls.Add(1) == 1 {
				return store.NotCommitted, old, errors.New("write refused")
			}
			return realCommit(ctx, key, rev, old, staged, d)
		}
		if rec := f.token(codeForm(code, testVerifier)); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("first answer %d; want 503", rec.Code)
		}
		if rec := f.token(codeForm(code, testVerifier)); rec.Code != http.StatusOK {
			t.Fatalf("retry %d, body %s; want 200", rec.Code, rec.Body.String())
		}
	})

	t.Run("a timeout settled by the leader read as committed gives the tokens", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		code := f.codeFor(validAuthorizeQuery())
		f.s.commit = func(ctx context.Context, key string, rev uint64, old, staged *store.GrantRecord, d time.Duration) (store.Outcome, *store.GrantRecord, error) {
			return store.Committed, staged, nil
		}
		if rec := f.token(codeForm(code, testVerifier)); rec.Code != http.StatusOK {
			t.Fatalf("code %d, body %s; want 200", rec.Code, rec.Body.String())
		}
	})

	t.Run("a timeout with no settled commit is 503 and the code redeems later", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		code := f.codeFor(validAuthorizeQuery())
		realCommit := f.s.commit
		var calls atomic.Int32
		f.s.commit = func(ctx context.Context, key string, rev uint64, old, staged *store.GrantRecord, d time.Duration) (store.Outcome, *store.GrantRecord, error) {
			if calls.Add(1) == 1 {
				return store.Unknown, nil, context.DeadlineExceeded
			}
			return realCommit(ctx, key, rev, old, staged, d)
		}
		if rec := f.token(codeForm(code, testVerifier)); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("first answer %d; want 503", rec.Code)
		}
		if rec := f.token(codeForm(code, testVerifier)); rec.Code != http.StatusOK {
			t.Fatalf("retry %d, body %s; want 200", rec.Code, rec.Body.String())
		}
	})

	t.Run("a concurrent redemption revokes with code-reuse", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		var reasons []string
		st.Revoked = func(rec *store.GrantRecord, _ string) { reasons = append(reasons, rec.RevokedReason) }
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		code := f.codeFor(validAuthorizeQuery())
		gate := make(chan struct{})
		realCommit := f.s.commit
		var calls atomic.Int32
		f.s.commit = func(ctx context.Context, key string, rev uint64, old, staged *store.GrantRecord, d time.Duration) (store.Outcome, *store.GrantRecord, error) {
			if calls.Add(1) == 1 {
				<-gate
			}
			return realCommit(ctx, key, rev, old, staged, d)
		}
		done := make(chan *httptest.ResponseRecorder)
		go func() { done <- f.token(codeForm(code, testVerifier)) }()
		for calls.Load() == 0 {
			time.Sleep(time.Millisecond)
		}
		second := f.token(codeForm(code, testVerifier))
		close(gate)
		first := <-done
		ok, lost := first, second
		if second.Code == http.StatusOK {
			ok, lost = second, first
		}
		if ok.Code != http.StatusOK || lost.Code != http.StatusBadRequest || errorOf(lost) != "invalid_grant" {
			t.Fatalf("answers %d and %d; want one 200 and one 400 invalid_grant", first.Code, second.Code)
		}
		if len(reasons) != 1 || reasons[0] != "code-reuse" {
			t.Fatalf("revocations %v; want one code-reuse", reasons)
		}
	})

	t.Run("a revocation that wins the commit is invalid_grant with no token", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		code := f.codeFor(validAuthorizeQuery())
		key := soleGrantKey(t, st)
		realCommit := f.s.commit
		f.s.commit = func(ctx context.Context, k string, rev uint64, old, staged *store.GrantRecord, d time.Duration) (store.Outcome, *store.GrantRecord, error) {
			if err := st.Revoke(ctx, key, "client", ""); err != nil {
				t.Errorf("revoke: %v", err)
			}
			return realCommit(ctx, k, rev, old, staged, d)
		}
		rec := f.token(codeForm(code, testVerifier))
		if rec.Code != http.StatusBadRequest || errorOf(rec) != "invalid_grant" {
			t.Fatalf("code %d, error %q; want 400 invalid_grant", rec.Code, errorOf(rec))
		}
		if strings.Contains(rec.Body.String(), "access_token") {
			t.Fatal("a token left the BFF")
		}
	})

	t.Run("a conflict with neither a consumed code nor a revocation is 503 and the code redeems", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		code := f.codeFor(validAuthorizeQuery())
		var calls atomic.Int32
		realCommit := f.s.commit
		f.s.commit = func(ctx context.Context, key string, rev uint64, old, staged *store.GrantRecord, d time.Duration) (store.Outcome, *store.GrantRecord, error) {
			if calls.Add(1) == 1 {
				return store.Conflict, old, store.ErrConflict
			}
			return realCommit(ctx, key, rev, old, staged, d)
		}
		if rec := f.token(codeForm(code, testVerifier)); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("first answer %d; want 503", rec.Code)
		}
		if rec := f.token(codeForm(code, testVerifier)); rec.Code != http.StatusOK {
			t.Fatalf("retry %d, body %s; want 200", rec.Code, rec.Body.String())
		}
	})

	t.Run("the stored grant holds the refresh idle expiry and the canonical scope", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f := newFlowWith(t, st, auth.AuthModeLocal, flowTokens(), refreshClient)
		q := validAuthorizeQuery()
		q.Set("client_id", "refresh1")
		q.Set("scope", "mcp:write offline_access")
		code := f.codeFor(q)
		form := codeForm(code, testVerifier)
		form.Set("client_id", "refresh1")
		rec := f.token(form)
		if rec.Code != http.StatusOK {
			t.Fatalf("code %d, body %s; want 200", rec.Code, rec.Body.String())
		}
		var body tokenAnswer
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode answer: %v", err)
		}
		g, _ := grantOf(t, st, "vmr_", body.RefreshToken)
		if g.Grant.RefreshTokenExpiresAt == 0 {
			t.Fatal("the grant holds no refresh idle expiry")
		}
		if n := len(g.AccessTokens); n == 0 || !g.AccessTokens[n-1].Canonical || g.AccessTokens[n-1].Scope != "mcp:write offline_access" {
			t.Fatalf("the access entry is not the canonical scope: %+v", g.AccessTokens)
		}
	})

	t.Run("a dynamic client is touched after the commit", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		activeDCR(t, st, "dcr_touch")
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		q := validAuthorizeQuery()
		q.Set("client_id", "dcr_touch")
		code := f.codeFor(q)
		now := time.Now().Add(2 * time.Hour)
		f.s.now = func() time.Time { return now }
		form := codeForm(code, testVerifier)
		form.Set("client_id", "dcr_touch")
		if rec := f.token(form); rec.Code != http.StatusOK {
			t.Fatalf("code %d, body %s; want 200", rec.Code, rec.Body.String())
		}
		rec, _, err := st.Client(context.Background(), "dcr_touch")
		if err != nil {
			t.Fatalf("read client: %v", err)
		}
		if rec.LastUsedAt.IsZero() {
			t.Fatal("the dynamic client was not touched after the commit")
		}
	})
}

// TestNoRefreshClient checks that a client without refresh_token gets no
// refresh token, and that the absolute expiry of its grant is the expiry of
// its access token (R28).
func TestNoRefreshClient(t *testing.T) {
	st := newTestStore(t, store.Config{})
	f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
	q := validAuthorizeQuery()
	q.Set("client_id", "mixed")
	code := f.codeFor(q)
	form := codeForm(code, testVerifier)
	form.Set("client_id", "mixed")
	rec := f.token(form)
	if rec.Code != http.StatusOK {
		t.Fatalf("code %d, body %s; want 200", rec.Code, rec.Body.String())
	}
	var body tokenAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode answer: %v", err)
	}
	if body.RefreshToken != "" {
		t.Fatal("a client without refresh_token got a refresh token")
	}
	g, _ := grantOf(t, st, "vma_", body.AccessToken)
	if n := len(g.AccessTokens); n == 0 || !g.AbsoluteExpiresAt.Equal(g.AccessTokens[n-1].ExpiresAt) {
		t.Fatalf("absoluteExpiresAt %v does not equal the access token expiry", g.AbsoluteExpiresAt)
	}
}

// soleGrantKey gives the key of the one grant of alice. The callback creates
// that grant, so a test calls it after the callback.
func soleGrantKey(t *testing.T, st *store.Store) string {
	t.Helper()
	grants, err := st.GrantsByOwner(context.Background(), store.Owner16("alice"))
	if err != nil {
		t.Fatalf("list grants: %v", err)
	}
	if len(grants) != 1 {
		t.Fatalf("%d grants of alice, want 1", len(grants))
	}
	return grants[0].Key
}
