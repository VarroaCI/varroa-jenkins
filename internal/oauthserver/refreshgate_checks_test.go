package oauthserver

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// refreshChecks covers the checks of step 1, the classification of step 2,
// and the rotation of step 3 (R31, R32, R33).
func refreshChecks(t *testing.T) {
	t.Run("a malformed token gets invalid_grant", func(t *testing.T) {
		f, _ := refreshFlow(t, newTestStore(t, store.Config{}))
		rec := f.token(refreshForm("not-a-refresh-token"))
		if rec.Code != http.StatusBadRequest || errorOf(rec) != "invalid_grant" {
			t.Fatalf("code %d, error %q; want 400 invalid_grant", rec.Code, errorOf(rec))
		}
	})

	t.Run("a token of an unknown grant gets invalid_grant", func(t *testing.T) {
		f, _ := refreshFlow(t, newTestStore(t, store.Config{}))
		rec := f.token(refreshForm("vmr_00000000000000000000000000000000_" + randomToken()))
		if rec.Code != http.StatusBadRequest || errorOf(rec) != "invalid_grant" {
			t.Fatalf("code %d, error %q; want 400 invalid_grant", rec.Code, errorOf(rec))
		}
	})

	t.Run("a grant read error answers 503", func(t *testing.T) {
		st, conn := newTestStoreConn(t, store.Config{})
		f, _ := refreshFlow(t, st)
		rt := issueTokens(t, f).RefreshToken
		conn.Close()
		rec := f.token(refreshForm(rt))
		if rec.Code != http.StatusServiceUnavailable || errorOf(rec) != "temporarily_unavailable" {
			t.Fatalf("code %d, error %q; want 503", rec.Code, errorOf(rec))
		}
	})

	t.Run("an owner read error answers 503 before the classification", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f, _ := refreshFlow(t, st)
		t0 := issueTokens(t, f).RefreshToken
		if rec := f.token(refreshForm(t0)); rec.Code != http.StatusOK {
			t.Fatalf("rotation %d; want 200", rec.Code)
		}
		f.users.err = errors.New("api server unavailable")
		rec := f.token(refreshForm(t0))
		if rec.Code != http.StatusServiceUnavailable || errorOf(rec) != "temporarily_unavailable" {
			t.Fatalf("code %d, error %q; want 503 for the replaced token", rec.Code, errorOf(rec))
		}
		if rec.Body.Len() != len(`{"error":"temporarily_unavailable"}`) {
			t.Fatalf("the 503 carries a body beyond the error: %s", rec.Body.String())
		}
	})

	t.Run("a dynamic client that is gone gets invalid_grant", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		activeDCRRefresh(t, st, "dcr_gone")
		f, _ := refreshFlow(t, st)
		q := validAuthorizeQuery()
		q.Set("client_id", "dcr_gone")
		q.Set("scope", "mcp:write offline_access")
		form := codeForm(f.codeFor(q), testVerifier)
		form.Set("client_id", "dcr_gone")
		rec := f.token(form)
		if rec.Code != http.StatusOK {
			t.Fatalf("code redemption %d, body %s; want 200", rec.Code, rec.Body.String())
		}
		rt := decodeAnswer(t, rec).RefreshToken
		if err := st.WriteTombstone(context.Background(), "dcr_gone"); err != nil {
			t.Fatalf("tombstone: %v", err)
		}
		form = refreshForm(rt)
		form.Set("client_id", "dcr_gone")
		rec = f.token(form)
		if rec.Code != http.StatusBadRequest || errorOf(rec) != "invalid_grant" {
			t.Fatalf("code %d, error %q; want 400 invalid_grant", rec.Code, errorOf(rec))
		}
	})

	t.Run("reuse of a replaced token outside the window revokes with reuse", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		var rv revocations
		st.Revoked = rv.hook
		f, clk := refreshFlow(t, st)
		t0 := issueTokens(t, f).RefreshToken
		if rec := f.token(refreshForm(t0)); rec.Code != http.StatusOK {
			t.Fatalf("rotation %d; want 200", rec.Code)
		}
		clk.set(clk.now().Add(store.ReplayWindow + time.Second))
		rec := f.token(refreshForm(t0))
		if rec.Code != http.StatusBadRequest || errorOf(rec) != "invalid_grant" {
			t.Fatalf("code %d, error %q; want 400 invalid_grant", rec.Code, errorOf(rec))
		}
		if len(rv.reasons) != 1 || rv.reasons[0] != "reuse" {
			t.Fatalf("revocations %v; want one reuse", rv.reasons)
		}
	})

	t.Run("an unknown hash and a token older than the list revoke nothing", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		var rv revocations
		st.Revoked = rv.hook
		f, clk := refreshFlow(t, st)
		first := issueTokens(t, f).RefreshToken
		current := first
		for range 202 {
			clk.set(clk.now().Add(store.ReplayWindow + time.Second))
			rec := f.token(refreshForm(current))
			if rec.Code != http.StatusOK {
				t.Fatalf("rotation %d; want 200", rec.Code)
			}
			current = decodeAnswer(t, rec).RefreshToken
		}
		rec := f.token(refreshForm(first))
		if rec.Code != http.StatusBadRequest || errorOf(rec) != "invalid_grant" {
			t.Fatalf("old token: code %d, error %q; want 400 invalid_grant", rec.Code, errorOf(rec))
		}
		rec = f.token(refreshForm(current))
		if rec.Code != http.StatusOK {
			t.Fatalf("current token: code %d; want 200", rec.Code)
		}
		if len(rv.reasons) != 0 {
			t.Fatalf("revocations %v; an old or unknown token revokes nothing", rv.reasons)
		}
	})

	t.Run("a current token with an upper-case resource host rotates", func(t *testing.T) {
		f, _ := refreshFlow(t, newTestStore(t, store.Config{}))
		rt := issueTokens(t, f).RefreshToken
		form := refreshForm(rt)
		form.Set("resource", "https://APP.example.com/api/v1/mcp/")
		if rec := f.token(form); rec.Code != http.StatusOK {
			t.Fatalf("code %d, body %s; want 200", rec.Code, rec.Body.String())
		}
	})

	t.Run("a current token with another resource gets invalid_target and writes nothing", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f, _ := refreshFlow(t, st)
		rt := issueTokens(t, f).RefreshToken
		key := grantKeyOf(t, "vmr_", rt)
		_, before, err := st.ReadGrant(context.Background(), key)
		if err != nil {
			t.Fatalf("read grant: %v", err)
		}
		form := refreshForm(rt)
		form.Set("resource", "https://other.example/api/v1/mcp")
		rec := f.token(form)
		if rec.Code != http.StatusBadRequest || errorOf(rec) != "invalid_target" {
			t.Fatalf("code %d, error %q; want 400 invalid_target", rec.Code, errorOf(rec))
		}
		_, after, err := st.ReadGrant(context.Background(), key)
		if err != nil {
			t.Fatalf("read grant: %v", err)
		}
		if after != before {
			t.Fatal("the refused request wrote the grant")
		}
	})

	t.Run("a young replaced token with another resource gets invalid_request and no revocation", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		var rv revocations
		st.Revoked = rv.hook
		f, _ := refreshFlow(t, st)
		t0 := issueTokens(t, f).RefreshToken
		if rec := f.token(refreshForm(t0)); rec.Code != http.StatusOK {
			t.Fatalf("rotation %d; want 200", rec.Code)
		}
		form := refreshForm(t0)
		form.Set("resource", "https://other.example/api/v1/mcp")
		rec := f.token(form)
		if rec.Code != http.StatusBadRequest || errorOf(rec) != "invalid_request" {
			t.Fatalf("code %d, error %q; want 400 invalid_request", rec.Code, errorOf(rec))
		}
		if len(rv.reasons) != 0 {
			t.Fatalf("revocations %v; want none", rv.reasons)
		}
	})

	t.Run("a replay with an empty resource is not the replay of an omitted resource", func(t *testing.T) {
		f, _ := refreshFlow(t, newTestStore(t, store.Config{}))
		t0 := issueTokens(t, f).RefreshToken
		if rec := f.token(refreshForm(t0)); rec.Code != http.StatusOK {
			t.Fatalf("rotation %d; want 200", rec.Code)
		}
		form := refreshForm(t0)
		form.Set("resource", "")
		rec := f.token(form)
		if rec.Code != http.StatusBadRequest || errorOf(rec) != "invalid_request" {
			t.Fatalf("code %d, body %s; want 400 invalid_request", rec.Code, rec.Body.String())
		}
	})

	t.Run("a library error leaves the grant unchanged", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f, _ := refreshFlow(t, st)
		rt := issueTokens(t, f).RefreshToken
		key := grantKeyOf(t, "vmr_", rt)
		_, before, err := st.ReadGrant(context.Background(), key)
		if err != nil {
			t.Fatalf("read grant: %v", err)
		}
		form := refreshForm(rt)
		form.Set("scope", "mcp:read")
		rec := f.token(form)
		if rec.Code != http.StatusBadRequest || errorOf(rec) != "invalid_scope" {
			t.Fatalf("code %d, error %q; want 400 invalid_scope", rec.Code, errorOf(rec))
		}
		_, after, err := st.ReadGrant(context.Background(), key)
		if err != nil {
			t.Fatalf("read grant: %v", err)
		}
		if after != before {
			t.Fatal("the refused rotation wrote the grant")
		}
		if rec := f.token(refreshForm(rt)); rec.Code != http.StatusOK {
			t.Fatalf("the token no longer rotates: %d", rec.Code)
		}
	})

	t.Run("a refresh rotates and answers a new refresh token", func(t *testing.T) {
		f, _ := refreshFlow(t, newTestStore(t, store.Config{}))
		rt := issueTokens(t, f).RefreshToken
		rec := f.token(refreshForm(rt))
		if rec.Code != http.StatusOK {
			t.Fatalf("code %d, body %s; want 200", rec.Code, rec.Body.String())
		}
		if next := decodeAnswer(t, rec).RefreshToken; next == "" || next == rt {
			t.Fatal("the refresh did not rotate the refresh token")
		}
	})

	t.Run("a dynamic client is touched after the rotation and not after a replay", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		activeDCRRefresh(t, st, "dcr_touch")
		f, clk := refreshFlow(t, st)
		q := validAuthorizeQuery()
		q.Set("client_id", "dcr_touch")
		q.Set("scope", "mcp:write offline_access")
		form := codeForm(f.codeFor(q), testVerifier)
		form.Set("client_id", "dcr_touch")
		rt := decodeAnswer(t, f.token(form)).RefreshToken

		clk.set(clk.now().Add(25 * time.Hour))
		want := clk.now()
		rec := f.token(withClient(refreshForm(rt), "dcr_touch"))
		if rec.Code != http.StatusOK {
			t.Fatalf("rotation %d, body %s; want 200", rec.Code, rec.Body.String())
		}
		c, _, err := st.Client(context.Background(), "dcr_touch")
		if err != nil {
			t.Fatalf("read client: %v", err)
		}
		if !c.LastUsedAt.Equal(want) {
			t.Fatalf("LastUsedAt %v after the rotation, want %v", c.LastUsedAt, want)
		}

		// The replay comes one second later, inside the window of the
		// rotation, and it must not touch the client.
		clk.set(clk.now().Add(time.Second))
		replay := f.token(withClient(refreshForm(rt), "dcr_touch"))
		if replay.Code != http.StatusOK {
			t.Fatalf("replay %d; want 200", replay.Code)
		}
		c, _, err = st.Client(context.Background(), "dcr_touch")
		if err != nil {
			t.Fatalf("read client: %v", err)
		}
		if !c.LastUsedAt.Equal(want) {
			t.Fatal("a replay touched the dynamic client")
		}
	})
}

// withClient sets the client ID of a refresh form.
func withClient(form url.Values, id string) url.Values {
	form.Set("client_id", id)
	return form
}

// activeDCRRefresh creates an active dynamic client that declares both
// grant types, so its grants can refresh.
func activeDCRRefresh(t *testing.T, st *store.Store, id string) {
	t.Helper()
	ctx := context.Background()
	rec := &store.ClientRecord{ClientID: id, ClientName: "Dyn", RedirectURIs: []string{"http://127.0.0.1/cb"}, GrantTypes: []string{"authorization_code", "refresh_token"}, CreatedAt: time.Now()}
	if err := st.CreatePending(ctx, rec); err != nil {
		t.Fatalf("create pending: %v", err)
	}
	tx := &store.Tx{Route: "callback"}
	release, err := st.HoldGrants(store.ContextWithTx(ctx, tx), tx)
	if err != nil {
		t.Fatalf("hold grants: %v", err)
	}
	defer release()
	if err := st.Move(ctx, tx, rec); err != nil {
		t.Fatalf("move: %v", err)
	}
}
