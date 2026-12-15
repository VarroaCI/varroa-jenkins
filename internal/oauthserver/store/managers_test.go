package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/luikyv/go-oidc/pkg/goidc"
)

const (
	testResource   = "https://issuer.example.com/api/v1/mcp"
	testRedirect   = "https://app.example.com/cb"
	testRefreshTok = "refresh-token-for-the-test-grant-value-0001"
)

// newTestManagers returns managers over s. The lookup serves one client,
// client-a, with the grant types of the test client. The owner check answers
// nil unless a test replaces it.
func newTestManagers(s *Store, lookups *int) *Managers {
	info := &ClientInfo{ID: "client-a", Name: "Client A", Kind: "dynamic", IDHost: "example.com",
		RedirectURIs: []string{testRedirect}, GrantTypes: []string{"authorization_code", "refresh_token"}}
	return &Managers{
		S:         s,
		Canonical: testResource,
		Lookup: func(_ context.Context, id string) (*ClientInfo, error) {
			if lookups != nil {
				*lookups++
			}
			if id != "client-a" {
				return nil, goidc.ErrNotFound
			}
			return info, nil
		},
		Owner:           func(context.Context, *GrantRecord) error { return nil },
		NewRefreshToken: func(context.Context, string) string { return testRefreshTok },
		MaxLifetime:     time.Hour,
		IdleLifetime:    10 * time.Minute,
	}
}

// testManagersRead checks the read side of the managers: the transaction
// rule, the client copy, the callback snapshot, the owner answers, the
// refresh token, and the malformed token rule.
func testManagersRead(t *testing.T) {
	ctx := context.Background()

	t.Run("managers need a transaction", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		m := newTestManagers(s, nil)
		if _, err := m.Grant(ctx, "x"); err == nil {
			t.Fatal("Grant without a transaction succeeded")
		}
		if _, err := m.Client(ctx, "client-a"); err == nil {
			t.Fatal("Client without a transaction succeeded")
		}
	})

	t.Run("client copies share no slice", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		m := newTestManagers(s, nil)
		ctx := ContextWithTx(ctx, &Tx{Route: "authorize"})
		c1, err := m.Client(ctx, "client-a")
		if err != nil {
			t.Fatalf("Client: %v", err)
		}
		c1.RedirectURIs[0] = "https://evil.example.com/cb"
		c1.GrantTypes[0] = goidc.GrantClientCredentials
		c2, err := m.Client(ctx, "client-a")
		if err != nil {
			t.Fatalf("second Client: %v", err)
		}
		if c2.RedirectURIs[0] != testRedirect || c2.GrantTypes[0] != goidc.GrantAuthorizationCode {
			t.Fatalf("second copy = %v, %v; want the registered values", c2.RedirectURIs, c2.GrantTypes)
		}
		if len(c2.GrantTypes) != 2 || c2.GrantTypes[1] != goidc.GrantRefreshToken {
			t.Fatalf("declared grant types = %v; want authorization_code and refresh_token", c2.GrantTypes)
		}
		if c2.ScopeIDs != mcpScopeIDs || c2.TokenAuthnMethod != goidc.AuthnMethodNone {
			t.Fatalf("scopes %q and token method %q; want the MCP scopes and no client authentication", c2.ScopeIDs, c2.TokenAuthnMethod)
		}
	})

	t.Run("client uses the redirect URI of the transaction", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		m := newTestManagers(s, nil)
		ctx := ContextWithTx(ctx, &Tx{Route: "authorize", RedirectURI: "https://app.example.com/other"})
		c, err := m.Client(ctx, "client-a")
		if err != nil || len(c.RedirectURIs) != 1 || c.RedirectURIs[0] != "https://app.example.com/other" {
			t.Fatalf("Client redirect URIs = %v, %v; want the transaction URI", c, err)
		}
	})

	t.Run("callback copies the snapshot and makes no lookup", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		lookups := 0
		m := newTestManagers(s, &lookups)
		tx := &Tx{Route: "callback", Snapshot: &Snapshot{ID: "client-a", Name: "Client A", Kind: "dynamic",
			RedirectURI: testRedirect, GrantTypes: []string{"authorization_code"}}}
		c, err := m.Client(ContextWithTx(ctx, tx), "client-a")
		if err != nil || lookups != 0 || len(c.GrantTypes) != 1 || c.RedirectURIs[0] != testRedirect {
			t.Fatalf("callback Client = %v, lookups %d, %v; want the snapshot and no lookup", c, lookups, err)
		}
		if _, err := m.Client(ContextWithTx(ctx, tx), "other"); err != goidc.ErrNotFound {
			t.Fatalf("callback Client of another ID = %v; want goidc.ErrNotFound", err)
		}
	})

	t.Run("grant and session reads", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		rec := testGrant("user:jo", "1", 1)
		createTestGrant(t, s, rec)
		m := newTestManagers(s, nil)
		tx := &Tx{Route: "authorize"}
		g, err := m.Grant(ContextWithTx(ctx, tx), rec.Grant.ID)
		if err != nil || g.ID != rec.Grant.ID {
			t.Fatalf("Grant = %v, %v; want the grant", g, err)
		}
		if _, err := m.Grant(ContextWithTx(ctx, tx), "not-a-grant-id"); err != goidc.ErrNotFound {
			t.Fatalf("Grant of a malformed ID = %v; want goidc.ErrNotFound", err)
		}
		if _, err := m.Grant(ContextWithTx(ctx, tx), testGrant("user:jo", "1", 2).Grant.ID); err != goidc.ErrNotFound {
			t.Fatalf("Grant of a missing ID = %v; want goidc.ErrNotFound", err)
		}

		raw := sessionJSON(t, "sess", VarroaRequest{State: "s"}, 0)
		if err := s.CreateRequest(ctx, "sess", raw); err != nil {
			t.Fatalf("CreateRequest: %v", err)
		}
		_, _, rev, err := s.ReadRequest(ctx, "sess")
		if err != nil {
			t.Fatalf("ReadRequest: %v", err)
		}
		stx := &Tx{Route: "authorize"}
		as, err := m.Session(ContextWithTx(ctx, stx), "sess")
		if err != nil || as.ID != "sess" || stx.Revisions[requestKey("sess")] != rev {
			t.Fatalf("Session = %v, revisions %v, %v; want the session at revision %d", as, stx.Revisions, err, rev)
		}
		if _, err := m.Session(ContextWithTx(ctx, stx), "missing"); err != goidc.ErrNotFound {
			t.Fatalf("Session of a missing request = %v; want goidc.ErrNotFound", err)
		}
	})

	t.Run("owner answers at the code exchange", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		rec := testGrant("user:kim", "1", 1)
		createTestGrant(t, s, rec)
		if err := s.CreateCode(ctx, Hash32("code-kim"), rec.Grant.ID); err != nil {
			t.Fatalf("CreateCode: %v", err)
		}
		m := newTestManagers(s, nil)
		key, _ := GrantKey(rec.Grant.ID)

		m.Owner = func(context.Context, *GrantRecord) error { return ErrOwnerGone }
		tx := &Tx{Route: "code"}
		if _, err := m.GrantByAuthCode(ContextWithTx(ctx, tx), "code-kim"); err != goidc.ErrNotFound || tx.Fault {
			t.Fatalf("owner gone = %v, fault %v; want goidc.ErrNotFound and no fault", err, tx.Fault)
		}

		m.Owner = func(context.Context, *GrantRecord) error { return ErrOwnerRead }
		tx = &Tx{Route: "code"}
		if _, err := m.GrantByAuthCode(ContextWithTx(ctx, tx), "code-kim"); err != goidc.ErrNotFound || !tx.Fault {
			t.Fatalf("owner read failure = %v, fault %v; want goidc.ErrNotFound and a fault", err, tx.Fault)
		}

		m.Owner = func(context.Context, *GrantRecord) error { return nil }
		tx = &Tx{Route: "code"}
		g, err := m.GrantByAuthCode(ContextWithTx(ctx, tx), "code-kim")
		if err != nil || g.ID != rec.Grant.ID || tx.Grant == nil || tx.GrantKey != key || tx.Revisions[key] == 0 {
			t.Fatalf("owner ok = %v, %v; want the grant with its key and revision", g, err)
		}

		tx = &Tx{Route: "code"}
		if _, err := m.GrantByAuthCode(ContextWithTx(ctx, tx), "unknown-code"); err != goidc.ErrNotFound {
			t.Fatalf("unknown code = %v; want goidc.ErrNotFound", err)
		}
	})

	t.Run("refresh token is made in memory only", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		declared := testGrant("user:lee", "1", 1)
		createTestGrant(t, s, declared)
		plain := testGrant("user:lee", "1", 2)
		plain.Client.GrantTypes = []string{"authorization_code"}
		createTestGrant(t, s, plain)
		for code, rec := range map[string]*GrantRecord{"code-declared": declared, "code-plain": plain} {
			if err := s.CreateCode(ctx, Hash32(code), rec.Grant.ID); err != nil {
				t.Fatalf("CreateCode: %v", err)
			}
		}
		m := newTestManagers(s, nil)

		tx := &Tx{Route: "code"}
		g, err := m.GrantByAuthCode(ContextWithTx(ctx, tx), "code-plain")
		if err != nil || g.RefreshToken != "" || tx.Stage.RefreshCurrent != nil {
			t.Fatalf("client without refresh_token got %q and staged %v, %v; want none", g.RefreshToken, tx.Stage.RefreshCurrent, err)
		}

		key, _ := GrantKey(declared.Grant.ID)
		_, revBefore, _ := s.ReadGrant(ctx, key)
		tx = &Tx{Route: "code"}
		g, err = m.GrantByAuthCode(ContextWithTx(ctx, tx), "code-declared")
		if err != nil || g.RefreshToken != testRefreshTok {
			t.Fatalf("client with refresh_token got %q, %v; want the refresh token", g.RefreshToken, err)
		}
		if !bytes.Equal(tx.Stage.RefreshCurrent, hash16(testRefreshTok)) {
			t.Fatalf("staged refresh hash = %x; want the hash of the token", tx.Stage.RefreshCurrent)
		}
		exp := time.Now().Add(10 * time.Minute).Unix()
		if d := int64(g.RefreshTokenExpiresAt) - exp; d < -5 || d > 5 {
			t.Fatalf("refresh expiry %d; want about %d", g.RefreshTokenExpiresAt, exp)
		}
		stored, revAfter, err := s.ReadGrant(ctx, key)
		if err != nil || revAfter != revBefore || stored.Grant.RefreshToken != "" || stored.Refresh.Current != nil {
			t.Fatalf("stored grant after the code: revision %d to %d, token %q, %v; want no write", revBefore, revAfter, stored.Grant.RefreshToken, err)
		}
		raw, _, err := s.grants.kv.EntryFromLeader(ctx, key)
		if err != nil || bytes.Contains(raw, []byte(testRefreshTok)) {
			t.Fatalf("stored value holds the refresh token in clear text (%v)", err)
		}
	})

	t.Run("refresh and revoke routes read the grant of a token", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		rec := testGrant("user:max", "1", 1)
		current := "vmr_" + rec.Grant.ID + "_" + strings.Repeat("C", 43)
		previous := "vmr_" + rec.Grant.ID + "_" + strings.Repeat("D", 43)
		rec.Refresh.Current = hash16(current)
		rec.Refresh.Previous = PackPrevious([]PreviousEntry{{Hash: hash16(previous), T: testNow()}})
		createTestGrant(t, s, rec)
		m := newTestManagers(s, nil)

		g, err := m.GrantByRefreshToken(ContextWithTx(ctx, &Tx{Route: "revoke"}), current)
		if err != nil || g.ID != rec.Grant.ID {
			t.Fatalf("revoke route with the current token = %v, %v; want the grant", g, err)
		}
		if _, err := m.GrantByRefreshToken(ContextWithTx(ctx, &Tx{Route: "revoke"}), previous); err != nil {
			t.Fatalf("revoke route with the previous token = %v; want the grant", err)
		}
		if _, err := m.GrantByRefreshToken(ContextWithTx(ctx, &Tx{Route: "revoke"}), "vmr_"+rec.Grant.ID+"_"+strings.Repeat("Z", 43)); err != goidc.ErrNotFound {
			t.Fatalf("revoke route with an unknown token = %v; want goidc.ErrNotFound", err)
		}

		rtx := &Tx{Route: "refresh", Grant: rec}
		g, err = m.GrantByRefreshToken(ContextWithTx(ctx, rtx), "the-presented-token")
		if err != nil || g.RefreshToken != "the-presented-token" || rec.Grant.RefreshToken != "" {
			t.Fatalf("refresh route = %v, %v; want the presented token on a copy", g, err)
		}
		if _, err := m.GrantByRefreshToken(ContextWithTx(ctx, &Tx{Route: "code"}), current); err != goidc.ErrNotFound {
			t.Fatalf("other route = %v; want goidc.ErrNotFound", err)
		}
	})

	t.Run("token route answers the access entry of the revoke route", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		rec := testGrant("user:oli", "1", 1)
		token := "vma_" + rec.Grant.ID + "_" + strings.Repeat("A", 43)
		sum := sha256.Sum256([]byte(token))
		exp := testNow().Add(time.Hour)
		rec.AccessTokens = []AccessEntry{{Hash: hex.EncodeToString(sum[:]), ExpiresAt: exp, Scope: "mcp:read"}}
		createTestGrant(t, s, rec)
		m := newTestManagers(s, nil)
		got, err := m.Token(ContextWithTx(ctx, &Tx{Route: "revoke"}), token)
		if err != nil || got.GrantID != rec.Grant.ID || got.Scopes != "mcp:read" || got.ExpiresAt != int(exp.Unix()) {
			t.Fatalf("Token on the revoke route = %+v, %v; want the access entry of the grant", got, err)
		}
		if _, err := m.Token(ContextWithTx(ctx, &Tx{Route: "code"}), token); err != goidc.ErrNotFound {
			t.Fatalf("Token on the code route = %v; want goidc.ErrNotFound", err)
		}
	})

	t.Run("malformed token reads nothing", func(t *testing.T) {
		s, srv := newTestStore(t, Config{})
		rec := testGrant("user:ned", "1", 1)
		createTestGrant(t, s, rec)
		m := newTestManagers(s, nil)
		srv.Shutdown()
		cctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		revoke := ContextWithTx(cctx, &Tx{Route: "revoke"})
		if _, err := m.Token(revoke, "bogus"); err != goidc.ErrNotFound {
			t.Fatalf("Token of a malformed token = %v; want goidc.ErrNotFound with no read", err)
		}
		if _, err := m.GrantByRefreshToken(revoke, "bogus"); err != goidc.ErrNotFound {
			t.Fatalf("GrantByRefreshToken of a malformed token = %v; want goidc.ErrNotFound with no read", err)
		}
		wellFormed := "vma_" + rec.Grant.ID + "_" + strings.Repeat("A", 43)
		tx := &Tx{Route: "revoke"}
		if _, err := m.Token(ContextWithTx(cctx, tx), wellFormed); err == nil || errors.Is(err, goidc.ErrNotFound) || !tx.Fault {
			t.Fatalf("Token of a well-formed token on a stopped server = %v, fault %v; want a fault", err, tx.Fault)
		}
	})
}
