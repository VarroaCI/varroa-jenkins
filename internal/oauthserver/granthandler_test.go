package oauthserver

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/luikyv/go-oidc/pkg/goidc"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// seedGrants creates n live grants of the owner with the UID uid. Each
// create holds the grants mutex, as the callback does.
func seedGrants(t *testing.T, st *store.Store, owner, uid string, n int) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	for i := range n {
		rec := &store.GrantRecord{
			Grant: goidc.Grant{
				ID:        fmt.Sprintf("%s%016x", store.Owner16(owner), i+1),
				CreatedAt: int(now.Unix()),
				Subject:   "subject-" + uid,
				ClientID:  "static1",
				Scopes:    "mcp:read",
			},
			Owner:             owner,
			OwnerKind:         "user",
			UserRef:           "users/" + uid,
			UserUID:           uid,
			Client:            store.Snapshot{ID: "static1", Kind: "static", RedirectURI: "http://127.0.0.1/cb", GrantTypes: []string{"authorization_code"}},
			CreatedAt:         now,
			AbsoluteExpiresAt: now.Add(time.Hour),
		}
		tx := &store.Tx{Route: "callback"}
		release, err := st.HoldGrants(ctx, tx)
		if err != nil {
			t.Fatalf("hold grants for seed %d: %v", i, err)
		}
		if err := st.CreateGrantHeld(ctx, tx, rec); err != nil {
			release()
			t.Fatalf("seed grant %d: %v", i, err)
		}
		release()
	}
}

// callbackTx gives the Tx of a callback for the owner alice with the UID
// uid-1, and a snapshot of the client ID.
func callbackTx(clientID string) *store.Tx {
	return &store.Tx{
		Route:    "callback",
		Snapshot: &store.Snapshot{ID: clientID, Kind: "dynamic", RedirectURI: "http://127.0.0.1:5/cb", GrantTypes: []string{"authorization_code"}},
		Decider:  &store.Decider{Sub: "alice", Owner: "alice", OwnerKind: "user", UserRef: "alice", UserUID: "uid-1"},
	}
}

// grantHandlerServer builds a Server over st with the static clients of
// the test.
func grantHandlerServer(t *testing.T, st *store.Store) *Server {
	t.Helper()
	s, err := NewServer(testConfig(), "https://app.example.com", st, newFakeUsers(), "ns", auth.AuthModeLocal, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return s
}

func TestGrantHandler(t *testing.T) {
	ctx := context.Background()

	t.Run("grants bucket at its admission count refuses", func(t *testing.T) {
		st := newTestStore(t, store.Config{Counts: store.Counts{Grants: 1}})
		seedGrants(t, st, "bob", "uid-bob", 1)
		s := grantHandlerServer(t, st)
		tx := callbackTx("static1")
		err := s.handleGrant(store.ContextWithTx(ctx, tx), goidc.GrantAuthorizationCode, nil)
		if !errors.Is(err, store.ErrFull) || tx.Refusal != "temporarily_unavailable" {
			t.Fatalf("err %v, refusal %q; want ErrFull and temporarily_unavailable", err, tx.Refusal)
		}
		if tx.Release != nil || tx.GrantsHeld {
			t.Fatal("a refused hold left a lock")
		}
	})

	t.Run("owner at 50 live grants refuses", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		seedGrants(t, st, "alice", "uid-1", 50)
		s := grantHandlerServer(t, st)
		tx := callbackTx("static1")
		err := s.handleGrant(store.ContextWithTx(ctx, tx), goidc.GrantAuthorizationCode, nil)
		if !errors.Is(err, store.ErrGrantLimit) || tx.Refusal != "grant_limit" {
			t.Fatalf("err %v, refusal %q; want ErrGrantLimit and grant_limit", err, tx.Refusal)
		}
		if tx.Release == nil {
			t.Fatal("the grants mutex is not held for the wrapper to release")
		}
		tx.Release()
		if tx.GrantsHeld {
			t.Fatal("release did not clear the hold")
		}
	})

	t.Run("a tombstone at the move refuses with invalid_client", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		rec := &store.ClientRecord{ClientID: "dcr_dead", RedirectURIs: []string{"http://127.0.0.1/cb"}, GrantTypes: []string{"authorization_code"}, CreatedAt: time.Now()}
		if err := st.CreatePending(ctx, rec); err != nil {
			t.Fatalf("create pending: %v", err)
		}
		if err := st.WriteTombstone(ctx, "dcr_dead"); err != nil {
			t.Fatalf("tombstone: %v", err)
		}
		s := grantHandlerServer(t, st)
		tx := callbackTx("dcr_dead")
		err := s.handleGrant(store.ContextWithTx(ctx, tx), goidc.GrantAuthorizationCode, nil)
		if !errors.Is(err, store.ErrNotFound) || tx.Refusal != "invalid_client" {
			t.Fatalf("err %v, refusal %q; want ErrNotFound and invalid_client", err, tx.Refusal)
		}
		tx.Release()
	})

	t.Run("a live pending client moves at the grant", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		rec := &store.ClientRecord{ClientID: "dcr_live", RedirectURIs: []string{"http://127.0.0.1/cb"}, GrantTypes: []string{"authorization_code"}, CreatedAt: time.Now()}
		if err := st.CreatePending(ctx, rec); err != nil {
			t.Fatalf("create pending: %v", err)
		}
		s := grantHandlerServer(t, st)
		tx := callbackTx("dcr_live")
		if err := s.handleGrant(store.ContextWithTx(ctx, tx), goidc.GrantAuthorizationCode, nil); err != nil {
			t.Fatalf("handleGrant: %v", err)
		}
		tx.Release()
		if tx.Refusal != "" {
			t.Fatalf("refusal %q, want none", tx.Refusal)
		}
		_, pending, err := st.Client(ctx, "dcr_live")
		if err != nil || pending {
			t.Fatalf("client after the grant: pending %v, err %v; want active", pending, err)
		}
	})

	t.Run("a full clients bucket at the move refuses", func(t *testing.T) {
		st := newTestStore(t, store.Config{Counts: store.Counts{Clients: 1}})
		activeDCR(t, st, "dcr_first")
		rec := &store.ClientRecord{ClientID: "dcr_second", RedirectURIs: []string{"http://127.0.0.1/cb"}, GrantTypes: []string{"authorization_code"}, CreatedAt: time.Now()}
		if err := st.CreatePending(ctx, rec); err != nil {
			t.Fatalf("create pending: %v", err)
		}
		s := grantHandlerServer(t, st)
		tx := callbackTx("dcr_second")
		err := s.handleGrant(store.ContextWithTx(ctx, tx), goidc.GrantAuthorizationCode, nil)
		if err == nil || tx.Refusal != "temporarily_unavailable" {
			t.Fatalf("err %v, refusal %q; want an error and temporarily_unavailable", err, tx.Refusal)
		}
		tx.Release()
	})

	t.Run("a failed bucket count runs no owner count and no move", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		rec := &store.ClientRecord{ClientID: "dcr_held", RedirectURIs: []string{"http://127.0.0.1/cb"}, GrantTypes: []string{"authorization_code"}, CreatedAt: time.Now()}
		if err := st.CreatePending(ctx, rec); err != nil {
			t.Fatalf("create pending: %v", err)
		}
		s := grantHandlerServer(t, st)
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		tx := callbackTx("dcr_held")
		err := s.handleGrant(store.ContextWithTx(canceled, tx), goidc.GrantAuthorizationCode, nil)
		if err == nil || tx.Refusal != "temporarily_unavailable" {
			t.Fatalf("err %v, refusal %q; want an error and temporarily_unavailable", err, tx.Refusal)
		}
		if tx.Release != nil {
			t.Fatal("a failed count set a release")
		}
		_, pending, err := st.Client(ctx, "dcr_held")
		if err != nil || !pending {
			t.Fatalf("pending client after the failed count: pending %v, err %v; want still pending", pending, err)
		}
	})

	t.Run("the refresh route does nothing", func(t *testing.T) {
		st := newTestStore(t, store.Config{Counts: store.Counts{Grants: 1}})
		seedGrants(t, st, "bob", "uid-bob", 1)
		s := grantHandlerServer(t, st)
		tx := &store.Tx{Route: "refresh"}
		if err := s.handleGrant(store.ContextWithTx(ctx, tx), goidc.GrantRefreshToken, nil); err != nil {
			t.Fatalf("handleGrant on refresh: %v", err)
		}
		if tx.Refusal != "" || tx.Release != nil {
			t.Fatalf("refusal %q, release set %v; want none", tx.Refusal, tx.Release != nil)
		}
	})
}
