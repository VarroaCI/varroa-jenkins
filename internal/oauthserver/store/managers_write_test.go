package store

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/luikyv/go-oidc/pkg/goidc"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// callbackTx returns the transaction of the callback for the user pat, whose
// owner is user:pat and whose UID is p1. It holds the snapshot of the test
// client.
func callbackTx() *Tx {
	return &Tx{
		Route: "callback",
		Decider: &Decider{Sub: "subject-p1", PreferredUsername: "pat", Email: "pat@example.com",
			Name: "Pat", Owner: "user:pat", OwnerKind: "user", UserRef: "users/p1", UserUID: "p1"},
		Snapshot: &Snapshot{ID: "client-a", Name: "Client A", Kind: "dynamic", IDHost: "example.com",
			RedirectURI: testRedirect, GrantTypes: []string{"authorization_code", "refresh_token"}},
	}
}

// storedValues returns each value of the four buckets with its bucket name
// and key. A failed scan fails the test.
func storedValues(t *testing.T, s *Store) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for _, b := range []*bucket{s.flows, s.grants, s.clients, s.pending} {
		entries, err := b.kv.EntriesMatching(context.Background(), ">")
		if err != nil {
			t.Fatalf("scan %s: %v", b.name, err)
		}
		for _, e := range entries {
			out[b.name+" "+e.Key] = e.Value
		}
	}
	return out
}

// testManagersWrite checks the writes of the managers: the callback, the
// code and refresh stages, the library revocations, the token stage, and the
// refused writes. No secret of a token reaches a stored value.
func testManagersWrite(t *testing.T) {
	ctx := context.Background()

	t.Run("no clear token rests in the store", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		m := newTestManagers(s, nil)
		const code = "authorization-code-secret-value-0123456789abcdef"
		const access = "vma_0000000000000000000000000000002a_" + "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
		g := &goidc.Grant{ID: Owner16("user:pat") + "000000000000002a", ClientID: "client-a",
			Subject: "subject-p1", Scopes: "mcp:read", AuthCode: code}

		tx := callbackTx()
		release, err := s.HoldGrants(ctx, tx)
		if err != nil {
			t.Fatalf("hold grants: %v", err)
		}
		if err := m.SaveGrant(ContextWithTx(ctx, tx), g); err != nil {
			release()
			t.Fatalf("callback SaveGrant: %v", err)
		}
		release()

		ctok := &Tx{Route: "code"}
		got, err := m.GrantByAuthCode(ContextWithTx(ctx, ctok), code)
		if err != nil || got.RefreshToken == "" {
			t.Fatalf("GrantByAuthCode = %v; want a grant with a refresh token in memory", err)
		}
		if err := m.SaveGrant(ContextWithTx(ctx, ctok), got); err != nil {
			t.Fatalf("code SaveGrant: %v", err)
		}
		if err := m.SaveToken(ContextWithTx(ctx, ctok), &goidc.Token{ID: access, GrantID: g.ID, Scopes: "mcp:read",
			ExpiresAt: int(time.Now().Add(time.Hour).Unix()), Resources: []string{testResource}}); err != nil {
			t.Fatalf("SaveToken: %v", err)
		}

		for name, secret := range map[string]string{"code": code, "access token": access, "refresh token": testRefreshTok} {
			for key, value := range storedValues(t, s) {
				if bytes.Contains(value, []byte(secret)) {
					t.Fatalf("%s holds the clear %s", key, name)
				}
			}
		}
	})

	t.Run("no registration token is written", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		m := newTestManagers(s, nil)
		if err := m.SaveClient(ctx, &goidc.Client{}); err == nil {
			t.Fatal("SaveClient wrote a client")
		}
		if err := m.DeleteClient(ctx, "client-a"); err == nil {
			t.Fatal("DeleteClient removed a client")
		}
		if n := len(storedValues(t, s)); n != 0 {
			t.Fatalf("%d values stored after the client writes; want none", n)
		}
	})

	t.Run("callback stores the canonical scope", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		m := newTestManagers(s, nil)
		tx := callbackTx()
		release, err := s.HoldGrants(ctx, tx)
		if err != nil {
			t.Fatalf("hold grants: %v", err)
		}
		defer release()
		g := &goidc.Grant{ID: Owner16("user:pat") + "0000000000000003", ClientID: "client-a", Subject: "subject-p1",
			Scopes: "offline_access mcp:read mcp:read", AuthCode: "code-scope-value-0123456789abcdefghij"}
		if err := m.SaveGrant(ContextWithTx(ctx, tx), g); err != nil {
			t.Fatalf("callback SaveGrant: %v", err)
		}
		key, _ := GrantKey(g.ID)
		stored, _, err := s.ReadGrant(ctx, key)
		if err != nil || stored.Grant.Scopes != "mcp:read offline_access" || stored.Grant.AuthCode != "" {
			t.Fatalf("stored grant scopes %q, code %q, %v; want the canonical scope and no code", stored.Grant.Scopes, stored.Grant.AuthCode, err)
		}
		if tx.GrantKey != key {
			t.Fatalf("tx.GrantKey = %q; want %q", tx.GrantKey, key)
		}
	})

	t.Run("callback refusals set the refusal of the route", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		m := newTestManagers(s, nil)

		big := callbackTx()
		big.Snapshot.Name = strings.Repeat("n", 12<<10)
		release, err := s.HoldGrants(ctx, big)
		if err != nil {
			t.Fatalf("hold grants: %v", err)
		}
		err = m.SaveGrant(ContextWithTx(ctx, big), &goidc.Grant{ID: Owner16("user:pat") + "0000000000000004", ClientID: "client-a", Scopes: "mcp:read"})
		release()
		if err != ErrGrantTooLarge || big.Refusal != "server_error" || big.Fault {
			t.Fatalf("oversized grant = %v, refusal %q, fault %v; want ErrGrantTooLarge and server_error", err, big.Refusal, big.Fault)
		}

		for n := 1; n <= ownerGrantLimit; n++ {
			createTestGrant(t, s, testGrant("user:pat", "p1", n))
		}
		limit := callbackTx()
		release, err = s.HoldGrants(ctx, limit)
		if err != nil {
			t.Fatalf("hold grants: %v", err)
		}
		err = m.SaveGrant(ContextWithTx(ctx, limit), &goidc.Grant{ID: Owner16("user:pat") + "0000000000000051", ClientID: "client-a", Scopes: "mcp:read"})
		release()
		if err != ErrGrantLimit || limit.Refusal != "grant_limit" || limit.Fault {
			t.Fatalf("grant at the owner limit = %v, refusal %q, fault %v; want ErrGrantLimit and grant_limit", err, limit.Refusal, limit.Fault)
		}
	})

	t.Run("code route stages and writes nothing", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		m := newTestManagers(s, nil)
		rec := testGrant("user:quinn", "1", 1)
		createTestGrant(t, s, rec)
		key, _ := GrantKey(rec.Grant.ID)
		_, revBefore, _ := s.ReadGrant(ctx, key)
		tx := &Tx{Route: "code"}
		g := rec.Grant
		g.AuthCodeConsumedAt = 5
		g.JWKThumbprint = "jwk-thumbprint"
		g.CertThumbprint = "cert-thumbprint"
		if err := m.SaveGrant(ContextWithTx(ctx, tx), &g); err != nil {
			t.Fatalf("code SaveGrant: %v", err)
		}
		_, revAfter, _ := s.ReadGrant(ctx, key)
		if tx.Stage.ConsumedAt != 5 || tx.Stage.JWKThumbprint != "jwk-thumbprint" || tx.Stage.CertThumbprint != "cert-thumbprint" || revAfter != revBefore {
			t.Fatalf("stage %+v, revision %d to %d; want the staged fields and no write", tx.Stage, revBefore, revAfter)
		}
	})

	t.Run("refresh route stages the new refresh token", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		m := newTestManagers(s, nil)
		rec := testGrant("user:rae", "1", 1)
		createTestGrant(t, s, rec)
		key, _ := GrantKey(rec.Grant.ID)
		_, revBefore, _ := s.ReadGrant(ctx, key)
		tx := &Tx{Route: "refresh"}
		g := rec.Grant
		g.RefreshToken = testRefreshTok
		g.RefreshTokenExpiresAt = 123
		if err := m.SaveGrant(ContextWithTx(ctx, tx), &g); err != nil {
			t.Fatalf("refresh SaveGrant: %v", err)
		}
		_, revAfter, _ := s.ReadGrant(ctx, key)
		if !bytes.Equal(tx.Stage.RefreshCurrent, hash16(testRefreshTok)) || tx.Stage.RefreshExpiresAt != 123 || revAfter != revBefore {
			t.Fatalf("refresh stage %+v, revision %d to %d; want the hash of the new token and no write", tx.Stage, revBefore, revAfter)
		}
	})

	t.Run("library revocation on the code route writes at once", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		m := newTestManagers(s, nil)
		rec := testGrant("user:sam", "1", 1)
		createTestGrant(t, s, rec)
		hooks := []string{}
		s.Revoked = func(r *GrantRecord, actor string) { hooks = append(hooks, r.RevokedReason) }
		g := rec.Grant
		g.RevokedAt = int(time.Now().Unix())
		if err := m.SaveGrant(ContextWithTx(ctx, &Tx{Route: "code"}), &g); err != nil {
			t.Fatalf("code revocation: %v", err)
		}
		key, _ := GrantKey(rec.Grant.ID)
		stored, _, err := s.ReadGrant(ctx, key)
		if err != nil || stored.Grant.RevokedAt == 0 || stored.RevokedReason != "code-reuse" || len(hooks) != 1 {
			t.Fatalf("stored grant = revoked %d, reason %q, hooks %v, %v; want code-reuse once", stored.Grant.RevokedAt, stored.RevokedReason, hooks, err)
		}
	})

	t.Run("revoke route with five conflicts sets RevokeFailed", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		m := newTestManagers(s, nil)
		rec := testGrant("user:tam", "1", 1)
		createTestGrant(t, s, rec)
		s.testWrite = func(context.Context, *bus.KV, string, []byte, uint64) (uint64, error) {
			return 0, bus.ErrKVRevisionMismatch
		}
		tx := &Tx{Route: "revoke"}
		g := rec.Grant
		g.RevokedAt = int(time.Now().Unix())
		if err := m.SaveGrant(ContextWithTx(ctx, tx), &g); err == nil || !tx.RevokeFailed {
			t.Fatalf("revoke after five conflicts = %v, RevokeFailed %v; want an error and RevokeFailed", err, tx.RevokeFailed)
		}
	})

	t.Run("failed session save sets the fault", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		m := newTestManagers(s, nil)
		raw := sessionJSON(t, "dup", VarroaRequest{State: "s"}, 0)
		if err := s.CreateRequest(ctx, "dup", raw); err != nil {
			t.Fatalf("CreateRequest: %v", err)
		}
		authorize := &Tx{Route: "authorize"}
		if err := m.SaveSession(ContextWithTx(ctx, authorize), &goidc.AuthnSession{ID: "dup"}); err == nil || !authorize.Fault {
			t.Fatalf("create of an existing request = %v, fault %v; want an error and a fault", err, authorize.Fault)
		}

		unrevised := &Tx{Route: "code"}
		if err := m.SaveSession(ContextWithTx(ctx, unrevised), &goidc.AuthnSession{ID: "absent"}); err == nil || !unrevised.Fault {
			t.Fatalf("save without a revision = %v, fault %v; want an error and a fault, never a create", err, unrevised.Fault)
		}

		stale := &Tx{Route: "code", Revisions: map[string]uint64{requestKey("dup"): 999}}
		if err := m.SaveSession(ContextWithTx(ctx, stale), &goidc.AuthnSession{ID: "dup"}); err != ErrConflict || !stale.Fault {
			t.Fatalf("save at a stale revision = %v, fault %v; want ErrConflict and a fault", err, stale.Fault)
		}

		_, _, rev, err := s.ReadRequest(ctx, "dup")
		if err != nil {
			t.Fatalf("ReadRequest: %v", err)
		}
		fresh := &Tx{Route: "code", Revisions: map[string]uint64{requestKey("dup"): rev}}
		if err := m.SaveSession(ContextWithTx(ctx, fresh), &goidc.AuthnSession{ID: "dup"}); err != nil || fresh.Revisions[requestKey("dup")] <= rev {
			t.Fatalf("save at the current revision = %v, revisions %v; want the new revision kept", err, fresh.Revisions)
		}
	})

	t.Run("token stage holds the canonical scope and the resource flag", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		m := newTestManagers(s, nil)
		exp := time.Now().Add(time.Hour).Unix()
		tx := &Tx{Route: "code"}
		if err := m.SaveToken(ContextWithTx(ctx, tx), &goidc.Token{ID: "vma_x", Scopes: "offline_access mcp:read mcp:read", ExpiresAt: int(exp), Resources: []string{testResource}}); err != nil {
			t.Fatalf("SaveToken: %v", err)
		}
		if a := tx.Stage.Access; a == nil || a.Scope != "mcp:read offline_access" || !a.Canonical || a.ExpiresAt.Unix() != exp {
			t.Fatalf("access stage = %+v; want the canonical scope, the resource flag, and the expiry", a)
		}
		other := &Tx{Route: "refresh"}
		if err := m.SaveToken(ContextWithTx(ctx, other), &goidc.Token{ID: "vma_y", Scopes: "mcp:read", ExpiresAt: int(exp)}); err != nil || other.Stage.Access.Canonical {
			t.Fatalf("SaveToken without the resource = %v, canonical %v; want no canonical flag", err, other.Stage.Access != nil && other.Stage.Access.Canonical)
		}
		if err := m.SaveToken(ContextWithTx(ctx, &Tx{Route: "authorize"}), &goidc.Token{ID: "vma_z"}); err == nil {
			t.Fatal("SaveToken on the authorize route succeeded")
		}
	})
}
