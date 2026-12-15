package oauthserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// refreshFlow builds a flow whose clients include refresh1, which declares
// refresh_token. Its clock is clk, which the test moves.
func refreshFlow(t *testing.T, st *store.Store) (*flow, *fakeClock) {
	t.Helper()
	f := newFlowWith(t, st, auth.AuthModeLocal, flowTokens(), refreshClient)
	clk := &fakeClock{t: testClock()}
	f.s.now = clk.now
	return f, clk
}

// refreshForm is the refresh form of the client refresh1, with no scope and
// no resource.
func refreshForm(rt string) url.Values {
	return url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {"refresh1"}}
}

// issueAnswer redeems a code of refresh1 and gives the answer.
func issueAnswer(t *testing.T, f *flow) *httptest.ResponseRecorder {
	t.Helper()
	q := validAuthorizeQuery()
	q.Set("client_id", "refresh1")
	q.Set("scope", "mcp:write offline_access")
	form := codeForm(f.codeFor(q), testVerifier)
	form.Set("client_id", "refresh1")
	return f.token(form)
}

// issueTokens redeems a code of refresh1 and gives the 200 answer.
func issueTokens(t *testing.T, f *flow) tokenAnswer {
	t.Helper()
	rec := issueAnswer(t, f)
	if rec.Code != http.StatusOK {
		t.Fatalf("code redemption %d, body %s; want 200", rec.Code, rec.Body.String())
	}
	return decodeAnswer(t, rec)
}

// decodeAnswer decodes a 200 token answer.
func decodeAnswer(t *testing.T, rec *httptest.ResponseRecorder) tokenAnswer {
	t.Helper()
	var a tokenAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
		t.Fatalf("decode token answer: %v", err)
	}
	return a
}

// tokenBodyOf gives the refresh token of a 200 answer.
func tokenBodyOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	return decodeAnswer(t, rec).RefreshToken
}

// revokedWith reports whether the grant of key holds the reason.
func revokedWith(t *testing.T, st *store.Store, key, reason string) bool {
	t.Helper()
	g, _, err := st.ReadGrant(context.Background(), key)
	if err != nil {
		t.Fatalf("read grant: %v", err)
	}
	return g.Grant.RevokedAt != 0 && g.RevokedReason == reason
}

// TestRefreshGate runs the four groups of the refresh gate tests (R31,
// R32, R33, R34, R35).
func TestRefreshGate(t *testing.T) {
	t.Run("replay", refreshReplay)
	t.Run("checks", refreshChecks)
	t.Run("window", refreshWindow)
	t.Run("faults", refreshFaults)
}

// refreshReplay covers the replay record and the parameter hash.
func refreshReplay(t *testing.T) {
	t.Run("seal and open round trip", func(t *testing.T) {
		body := []byte(`{"access_token":"x"}`)
		salt, nonce, ct, err := seal("token-one", body)
		if err != nil {
			t.Fatalf("seal: %v", err)
		}
		got, err := open("token-one", store.Replay{Salt: salt, Nonce: nonce, Ciphertext: ct})
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if !bytes.Equal(got, body) {
			t.Fatal("the opened body differs from the sealed body")
		}
	})

	t.Run("open with another token fails", func(t *testing.T) {
		salt, nonce, ct, err := seal("token-one", []byte("body"))
		if err != nil {
			t.Fatalf("seal: %v", err)
		}
		if _, err := open("token-two", store.Replay{Salt: salt, Nonce: nonce, Ciphertext: ct}); err == nil {
			t.Fatal("open with another token succeeded")
		}
	})

	t.Run("each seal uses a new nonce", func(t *testing.T) {
		_, n1, _, err := seal("token-one", []byte("body"))
		if err != nil {
			t.Fatalf("seal: %v", err)
		}
		_, n2, _, err := seal("token-one", []byte("body"))
		if err != nil {
			t.Fatalf("seal: %v", err)
		}
		if bytes.Equal(n1, n2) {
			t.Fatal("two seals share a nonce")
		}
	})

	t.Run("the chain selects current for the newest entry and the next newer for an older one", func(t *testing.T) {
		f, _ := refreshFlow(t, newTestStore(t, store.Config{}))
		t0 := issueTokens(t, f).RefreshToken
		a1 := f.token(refreshForm(t0))
		if a1.Code != http.StatusOK {
			t.Fatalf("first rotation %d; want 200", a1.Code)
		}
		t1 := tokenBodyOf(t, a1)
		a2 := f.token(refreshForm(t1))
		if a2.Code != http.StatusOK {
			t.Fatalf("second rotation %d; want 200", a2.Code)
		}
		t2 := tokenBodyOf(t, a2)
		newest := f.token(refreshForm(t1))
		if newest.Code != http.StatusOK || tokenBodyOf(t, newest) != t2 {
			t.Fatalf("replay of the newest previous token %d does not give the second answer", newest.Code)
		}
		older := f.token(refreshForm(t0))
		if older.Code != http.StatusOK || tokenBodyOf(t, older) != t1 {
			t.Fatalf("replay of the older previous token %d does not give the first answer", older.Code)
		}
	})

	t.Run("a changed scope, an unknown scope word, and another resource give invalid_request with no revocation", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		var rv revocations
		st.Revoked = rv.hook
		f, _ := refreshFlow(t, st)
		t0 := issueTokens(t, f).RefreshToken
		if rec := f.token(refreshForm(t0)); rec.Code != http.StatusOK {
			t.Fatalf("rotation %d; want 200", rec.Code)
		}
		key := soleGrantKey(t, st)
		for name, mod := range map[string]func(url.Values){
			"changed scope":      func(v url.Values) { v.Set("scope", "mcp:read") },
			"unknown scope word": func(v url.Values) { v.Set("scope", "mcp:write zzz") },
			"another resource":   func(v url.Values) { v.Set("resource", "https://other.example/api/v1/mcp") },
		} {
			form := refreshForm(t0)
			mod(form)
			rec := f.token(form)
			if rec.Code != http.StatusBadRequest || errorOf(rec) != "invalid_request" {
				t.Fatalf("%s: code %d, error %q; want 400 invalid_request", name, rec.Code, errorOf(rec))
			}
		}
		if len(rv.reasons) != 0 {
			t.Fatalf("revocations %v; a changed parameter must revoke nothing", rv.reasons)
		}
		if revokedWith(t, st, key, "reuse") {
			t.Fatal("the grant was revoked")
		}
	})

	t.Run("the scope words in another order and the canonical resource with an upper-case host give the same hash", func(t *testing.T) {
		f, _ := refreshFlow(t, newTestStore(t, store.Config{}))
		a := f.s.paramsHash("refresh1", "mcp:write offline_access", []string{"https://APP.example.com/api/v1/mcp/"})
		b := f.s.paramsHash("refresh1", "offline_access mcp:write", []string{"https://app.example.com/api/v1/mcp"})
		if a != b {
			t.Fatal("the same parameters give two hashes")
		}
		if c := f.s.paramsHash("refresh1", "mcp:write", nil); c == a {
			t.Fatal("a changed scope gives the same hash")
		}
	})

	t.Run("an entry that turns old before the write gives invalid_grant", func(t *testing.T) {
		f, clk := refreshFlow(t, newTestStore(t, store.Config{}))
		t0 := issueTokens(t, f).RefreshToken
		if rec := f.token(refreshForm(t0)); rec.Code != http.StatusOK {
			t.Fatalf("rotation %d; want 200", rec.Code)
		}
		// The clock reads the base time for the first three reads of the
		// replay path (the grant check, the classification, and the replay's
		// own grant check), and a time past the replay window for the read
		// immediately before the write.
		base := clk.now()
		calls := 0
		f.s.now = func() time.Time {
			calls++
			if calls < 4 {
				return base
			}
			return base.Add(store.ReplayWindow + time.Second)
		}
		rec := f.token(refreshForm(t0))
		if rec.Code != http.StatusBadRequest || errorOf(rec) != "invalid_grant" {
			t.Fatalf("code %d, body %s; want 400 invalid_grant", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "refresh_token") {
			t.Fatal("a token left the BFF")
		}
	})
}
