package oauthserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// revokeForm is the form of a revocation of token by client.
func revokeForm(token, client string) url.Values {
	return url.Values{"token": {token}, "client_id": {client}}
}

// postRevoke sends a form to the revoke route through the flow handler.
func postRevoke(f *flow, form url.Values) *httptest.ResponseRecorder {
	return f.post("/api/v1/oauth/revoke", form)
}

// TestRevokeRoute checks the revoke route (R36, R38): a known token of the
// same client revokes its grant, another client gets 403, and an unknown
// token gets 200 and changes nothing.
func TestRevokeRoute(t *testing.T) {
	t.Run("the current refresh token revokes the grant", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f, _ := refreshFlow(t, st)
		rt := issueTokens(t, f).RefreshToken
		key := grantKeyOf(t, "vmr_", rt)
		rec := postRevoke(f, revokeForm(rt, "refresh1"))
		if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
			t.Fatalf("code %d, body %q; want 200 with an empty body", rec.Code, rec.Body.String())
		}
		if !revokedWith(t, st, key, "client") {
			t.Fatal("the grant is not revoked with reason client")
		}
	})

	t.Run("a previous refresh token revokes the grant without a rotation", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f, _ := refreshFlow(t, st)
		t0 := issueTokens(t, f).RefreshToken
		if rec := f.token(refreshForm(t0)); rec.Code != http.StatusOK {
			t.Fatalf("rotation %d; want 200", rec.Code)
		}
		key := grantKeyOf(t, "vmr_", t0)
		before, _, err := st.ReadGrant(context.Background(), key)
		if err != nil {
			t.Fatalf("read grant: %v", err)
		}
		rec := postRevoke(f, revokeForm(t0, "refresh1"))
		if rec.Code != http.StatusOK {
			t.Fatalf("code %d; want 200", rec.Code)
		}
		if !revokedWith(t, st, key, "client") {
			t.Fatal("the grant is not revoked with reason client")
		}
		after, _, err := st.ReadGrant(context.Background(), key)
		if err != nil {
			t.Fatalf("read grant: %v", err)
		}
		if string(after.Refresh.Current) != string(before.Refresh.Current) || after.Refresh.Previous != before.Refresh.Previous {
			t.Fatal("the revocation rotated the refresh tokens")
		}
	})

	t.Run("an access token revokes the grant", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f, _ := refreshFlow(t, st)
		access := decodeAnswer(t, issueAnswer(t, f)).AccessToken
		key := grantKeyOf(t, "vma_", access)
		if rec := postRevoke(f, revokeForm(access, "refresh1")); rec.Code != http.StatusOK {
			t.Fatalf("code %d; want 200", rec.Code)
		}
		if !revokedWith(t, st, key, "client") {
			t.Fatal("the grant is not revoked with reason client")
		}
	})

	t.Run("a token of another client gets 403 and the grant stays live", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f, _ := refreshFlow(t, st)
		rt := issueTokens(t, f).RefreshToken
		key := grantKeyOf(t, "vmr_", rt)
		rec := postRevoke(f, revokeForm(rt, "static1"))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("code %d, body %s; want 403", rec.Code, rec.Body.String())
		}
		g, _, err := st.ReadGrant(context.Background(), key)
		if err != nil {
			t.Fatalf("read grant: %v", err)
		}
		if g.Grant.RevokedAt != 0 {
			t.Fatal("another client revoked the grant")
		}
	})

	t.Run("an unknown token gets 200 and changes nothing", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f, _ := refreshFlow(t, st)
		rt := issueTokens(t, f).RefreshToken
		key := grantKeyOf(t, "vmr_", rt)
		_, before, err := st.ReadGrant(context.Background(), key)
		if err != nil {
			t.Fatalf("read grant: %v", err)
		}
		rec := postRevoke(f, revokeForm("vmr_00000000000000000000000000000000_"+randomToken(), "refresh1"))
		if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
			t.Fatalf("code %d, body %q; want 200 with an empty body", rec.Code, rec.Body.String())
		}
		_, after, err := st.ReadGrant(context.Background(), key)
		if err != nil {
			t.Fatalf("read grant: %v", err)
		}
		if after != before {
			t.Fatal("an unknown token changed a grant")
		}
	})

	t.Run("a revocation that cannot write answers 503 and leaves the grant unchanged", func(t *testing.T) {
		st, conn := newTestStoreConn(t, store.Config{})
		f, _ := refreshFlow(t, st)
		rt := issueTokens(t, f).RefreshToken
		key := grantKeyOf(t, "vmr_", rt)
		conn.Close()
		rec := postRevoke(f, revokeForm(rt, "refresh1"))
		if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != `{"error":"temporarily_unavailable"}` {
			t.Fatalf("code %d, body %q; want 503 with the OAuth error", rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("headers %v; want Content-Type application/json and Cache-Control no-store", rec.Header())
		}
		if strings.Contains(rec.Body.String(), "error_description") {
			t.Fatal("the 503 carries an error_description")
		}
		g, _, err := st.ReadGrant(context.Background(), key)
		if err == nil && g.Grant.RevokedAt != 0 {
			t.Fatal("the grant changed")
		}
	})
}
