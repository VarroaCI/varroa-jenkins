package oauthserver

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/luikyv/go-oidc/pkg/goidc"

	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

const adminTestID = "abcdefghijklmnopqrstuvwxyz"

// adminPutRequest creates the request id with the Varroa part v and the
// library status status.
func adminPutRequest(t *testing.T, st *store.Store, id string, v store.VarroaRequest, status goidc.Status) {
	t.Helper()
	as := goidc.AuthnSession{
		ID:        id,
		ExpiresAt: int(time.Now().Add(10 * time.Minute).Unix()),
		Status:    status,
		Store:     map[string]any{"varroa": v},
	}
	b, err := json.Marshal(&as)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateRequest(context.Background(), id, b); err != nil {
		t.Fatalf("create request: %v", err)
	}
}

func adminPending() store.VarroaRequest {
	return store.VarroaRequest{
		State:       "pending",
		Nonce:       "nonce-1",
		BrowserHash: store.BrowserHash("binding"),
		Ceiling:     "mcp:write",
		Scope:       "mcp:write",
		Client:      store.Snapshot{ID: "cli", Name: "Example", Kind: "static", Verified: true},
	}
}

func TestAdmin(t *testing.T) {
	t.Run("requests", adminRequests)
	t.Run("callback", adminCallback)
	t.Run("revoke", adminRevoke)
	t.Run("clients", adminClients)
}

func adminRequests(t *testing.T) {
	ctx := context.Background()

	t.Run("read and bind at the read revision", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		adminPutRequest(t, st, adminTestID, adminPending(), goidc.StatusPending)
		view, rev, err := s.GetRequest(ctx, adminTestID)
		if err != nil || rev == 0 {
			t.Fatalf("GetRequest = rev %d, %v", rev, err)
		}
		if view.ID != adminTestID || view.Varroa.State != "pending" || view.Varroa.Nonce != "nonce-1" || view.ExpiresAt.IsZero() {
			t.Fatalf("view = %+v", view)
		}
		newRev, err := s.BindRequest(ctx, adminTestID, "alice", rev)
		if err != nil || newRev <= rev {
			t.Fatalf("BindRequest = %d, %v", newRev, err)
		}
		if _, err := s.BindRequest(ctx, adminTestID, "bob", rev); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("bind at an old revision = %v, want ErrConflict", err)
		}
		view, gotRev, err := s.GetRequest(ctx, adminTestID)
		if err != nil || gotRev != newRev || view.Varroa.BoundTo != "alice" {
			t.Fatalf("after bind = %+v rev %d, %v", view.Varroa, gotRev, err)
		}
		if view.Varroa.Nonce != "nonce-1" || view.Varroa.BrowserHash != store.BrowserHash("binding") {
			t.Fatalf("the bind changed another field: %+v", view.Varroa)
		}
	})

	t.Run("a bind writes only its own request", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		const otherID = "zyxwvutsrqponmlkjihgfedcba"
		adminPutRequest(t, st, adminTestID, adminPending(), goidc.StatusPending)
		adminPutRequest(t, st, otherID, adminPending(), goidc.StatusPending)
		_, rev, err := s.GetRequest(ctx, adminTestID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.BindRequest(ctx, adminTestID, "alice", rev); err != nil {
			t.Fatal(err)
		}
		other, _, err := s.GetRequest(ctx, otherID)
		if err != nil || other.ID != otherID || other.Varroa.BoundTo != "" {
			t.Fatalf("other request = %+v, %v; want unbound", other, err)
		}
	})

	t.Run("decide stores the decider for both decisions", func(t *testing.T) {
		for _, decision := range []string{"approved", "denied"} {
			st := newTestStore(t, store.Config{})
			s := authorizeServerOn(t, st)
			adminPutRequest(t, st, adminTestID, adminPending(), goidc.StatusPending)
			_, rev, err := s.GetRequest(ctx, adminTestID)
			if err != nil {
				t.Fatal(err)
			}
			at := time.Now().UTC().Truncate(time.Second)
			d := store.Decision{Decision: decision, Scope: "mcp:read", DecidedAt: at, Decider: store.Decider{
				Sub: "alice-sub", Owner: "alice", OwnerKind: "user", UserRef: "alice", UserUID: "uid-1",
			}}
			if err := s.Decide(ctx, adminTestID, d, rev); err != nil {
				t.Fatalf("Decide %s: %v", decision, err)
			}
			if err := s.Decide(ctx, adminTestID, d, rev); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("a second decision at the same revision = %v, want ErrConflict", err)
			}
			view, _, err := s.GetRequest(ctx, adminTestID)
			if err != nil {
				t.Fatal(err)
			}
			v := view.Varroa
			if v.State != decision || v.Decision != decision || v.Scope != "mcp:read" || !v.DecidedAt.Equal(at) || !reflect.DeepEqual(v.Decider, d.Decider) {
				t.Fatalf("%s stored = %+v", decision, v)
			}
		}
	})

	t.Run("another store client reads the stored owner kind", func(t *testing.T) {
		stores := newTestStores(t, store.Config{}, 2)
		st := stores[0]
		a := authorizeServerOn(t, stores[0])
		b := authorizeServerOn(t, stores[1])
		adminPutRequest(t, st, adminTestID, adminPending(), goidc.StatusPending)
		_, rev, err := a.GetRequest(ctx, adminTestID)
		if err != nil {
			t.Fatal(err)
		}
		d := store.Decision{Decision: "approved", Scope: "mcp:write", DecidedAt: time.Now(),
			Decider: store.Decider{Sub: "alex", Owner: "alex", OwnerKind: "ldap"}}
		if err := a.Decide(ctx, adminTestID, d, rev); err != nil {
			t.Fatal(err)
		}
		view, _, err := b.GetRequest(ctx, adminTestID)
		if err != nil {
			t.Fatal(err)
		}
		if got := view.Varroa.Decider; got.OwnerKind != "ldap" || got.UserUID != "" || got.UserRef != "" {
			t.Fatalf("decider on the other client = %+v", got)
		}
	})

	t.Run("a completed request reads as used", func(t *testing.T) {
		for _, status := range []goidc.Status{goidc.StatusSuccess, goidc.StatusFailure} {
			st := newTestStore(t, store.Config{})
			s := authorizeServerOn(t, st)
			v := adminPending()
			v.State = "consuming"
			v.Decision = "approved"
			adminPutRequest(t, st, adminTestID, v, status)
			view, _, err := s.GetRequest(ctx, adminTestID)
			if err != nil || view.Varroa.State != "used" || view.Varroa.Decision != "approved" {
				t.Fatalf("status %s: view = %+v, %v", status, view.Varroa, err)
			}
		}
	})

	t.Run("an unknown or malformed ID reads nothing", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		adminPutRequest(t, st, adminTestID, adminPending(), goidc.StatusPending)
		// The store holds this key, so only the ID pattern refuses it. The
		// wildcard IDs below fail at the pattern and, with the key rule of
		// internal/bus, at the store too.
		adminPutRequest(t, st, "ABCDEFGHIJKLMNOPQRSTUVWXYZ", adminPending(), goidc.StatusPending)
		for _, id := range []string{"bcdefghijklmnopqrstuvwxyza", "*", ">", "req.*", "ABCDEFGHIJKLMNOPQRSTUVWXYZ", adminTestID + "a", ""} {
			if _, _, err := s.GetRequest(ctx, id); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("GetRequest(%q) = %v, want ErrNotFound", id, err)
			}
			if _, err := s.BindRequest(ctx, id, "alice", 1); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("BindRequest(%q) = %v, want ErrNotFound", id, err)
			}
			if err := s.Decide(ctx, id, store.Decision{Decision: "denied"}, 1); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("Decide(%q) = %v, want ErrNotFound", id, err)
			}
		}
	})

	t.Run("grants of one owner", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		create := func(owner, uid string) {
			tx := &store.Tx{Route: "callback"}
			release, err := st.HoldGrants(ctx, tx)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			rec := &store.GrantRecord{
				Grant:             goidc.Grant{ID: store.Owner16(owner) + random16Hex(), ClientID: "cli"},
				Owner:             owner,
				OwnerKind:         "user",
				UserUID:           uid,
				AbsoluteExpiresAt: time.Now().Add(time.Hour),
			}
			if err := st.CreateGrantHeld(ctx, tx, rec); err != nil {
				t.Fatalf("create grant: %v", err)
			}
		}
		create("alice", "uid-1")
		create("alice", "uid-1")
		create("bob", "uid-2")
		got, err := s.ListGrantsByOwner(ctx, "alice")
		if err != nil || len(got) != 2 {
			t.Fatalf("ListGrantsByOwner(alice) = %d grants, %v; want 2", len(got), err)
		}
		for _, g := range got {
			if g.Owner != "alice" || g.Grant.ID == "" {
				t.Fatalf("grant = %+v", g)
			}
		}
		none, err := s.ListGrantsByOwner(ctx, "carol")
		if err != nil || len(none) != 0 {
			t.Fatalf("ListGrantsByOwner(carol) = %d grants, %v; want none", len(none), err)
		}
	})
}
