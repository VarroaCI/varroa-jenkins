package oauthserver

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/luikyv/go-oidc/pkg/goidc"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// grantSpec describes one grant that putGrant creates. An empty field takes
// the default of putGrant.
type grantSpec struct {
	owner, ownerKind, uid            string
	clientID, clientName, clientKind string
	scopes                           string
	expiresAt                        time.Time
}

// putGrant creates one grant under the grants mutex, as the callback does,
// and gives its key. The defaults are a live user grant of the static client
// static1 with the scope mcp:read.
func putGrant(t *testing.T, st *store.Store, g grantSpec) string {
	t.Helper()
	ctx := context.Background()
	if g.ownerKind == "" {
		g.ownerKind = "user"
	}
	if g.clientID == "" {
		g.clientID, g.clientName, g.clientKind = "static1", "Static", "static"
	}
	if g.scopes == "" {
		g.scopes = "mcp:read"
	}
	now := time.Now().UTC().Truncate(time.Second)
	if g.expiresAt.IsZero() {
		g.expiresAt = now.Add(time.Hour)
	}
	rec := &store.GrantRecord{
		Grant: goidc.Grant{
			ID: store.Owner16(g.owner) + random16Hex(), CreatedAt: int(now.Unix()),
			Subject: g.owner, Username: g.owner, ClientID: g.clientID, Scopes: g.scopes,
		},
		Owner:             g.owner,
		OwnerKind:         g.ownerKind,
		UserUID:           g.uid,
		Client:            store.Snapshot{ID: g.clientID, Name: g.clientName, Kind: g.clientKind, RedirectURI: "http://127.0.0.1/cb"},
		Identity:          store.Identity{Sub: g.owner, PreferredUsername: g.owner},
		CreatedAt:         now,
		AbsoluteExpiresAt: g.expiresAt,
	}
	if g.ownerKind == "user" {
		rec.UserRef = g.owner
	}
	tx := &store.Tx{Route: "callback"}
	release, err := st.HoldGrants(ctx, tx)
	if err != nil {
		t.Fatalf("hold grants: %v", err)
	}
	defer release()
	if err := st.CreateGrantHeld(ctx, tx, rec); err != nil {
		t.Fatalf("create grant of %s: %v", g.owner, err)
	}
	return tx.GrantKey
}

// grantByKey reads the grant with the key key.
func grantByKey(t *testing.T, st *store.Store, key string) *store.GrantRecord {
	t.Helper()
	rec, _, err := st.ReadGrant(context.Background(), key)
	if err != nil {
		t.Fatalf("read grant: %v", err)
	}
	return rec
}

// hookCalls records the store hooks: the grant ID and the actor of each call.
type hookCalls struct{ ids, actors []string }

func (h *hookCalls) record(rec *store.GrantRecord, actor string) {
	h.ids = append(h.ids, rec.Grant.ID)
	h.actors = append(h.actors, actor)
}

// deletedAlice is the User object alice with the UID uid-1, a local account,
// an OIDC subject, an OIDC preferred username, and one former identifier.
func deletedAlice() *v1alpha1.User {
	return &v1alpha1.User{ObjectMeta: metav1.ObjectMeta{
		Name:   "alice",
		UID:    types.UID("uid-1"),
		Labels: map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByLocal},
		Annotations: map[string]string{
			v1alpha1.AnnotationOIDCSubject:           "sub-a",
			v1alpha1.AnnotationOIDCPreferredUsername: "alice@corp",
			v1alpha1.AnnotationOIDCFormerIdentifiers: `["old-alice"]`,
		},
	}}
}

// adminRevoke covers the revoke part of the admin (R42, R43, R45, R46).
func adminRevoke(t *testing.T) {
	ctx := context.Background()

	t.Run("RevokeUser revokes each grant of the UID under each owner key", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		var hooks hookCalls
		st.Revoked = hooks.record
		revoke := make([]string, 0, 5)
		for _, owner := range []string{"alice", "local:alice", "sub-a", "alice@corp", "old-alice"} {
			revoke = append(revoke, putGrant(t, st, grantSpec{owner: owner, uid: "uid-1"}))
		}
		otherUID := putGrant(t, st, grantSpec{owner: "alice", uid: "uid-2"})
		ldapGrant := putGrant(t, st, grantSpec{owner: "alice", ownerKind: "ldap"})
		otherOwner := putGrant(t, st, grantSpec{owner: "zed", uid: "uid-1"})

		if err := s.RevokeUser(ctx, deletedAlice(), "user-deleted", "admin"); err != nil {
			t.Fatalf("RevokeUser: %v", err)
		}
		for _, key := range revoke {
			if !revokedWith(t, st, key, "user-deleted") {
				t.Fatalf("grant %s is not revoked with user-deleted", key)
			}
		}
		for name, key := range map[string]string{"another UID": otherUID, "an ldap grant": ldapGrant, "an owner key the user does not name": otherOwner} {
			if grantByKey(t, st, key).Grant.RevokedAt != 0 {
				t.Fatalf("%s was revoked", name)
			}
		}
		if len(hooks.ids) != len(revoke) || hooks.actors[0] != "admin" {
			t.Fatalf("hooks %d with actor %q, want %d with admin", len(hooks.ids), hooks.actors[0], len(revoke))
		}

		// A repeat finds each grant revoked and commits nothing.
		if err := s.RevokeUser(ctx, deletedAlice(), "user-deleted", "admin"); err != nil {
			t.Fatalf("second RevokeUser: %v", err)
		}
		if len(hooks.ids) != len(revoke) {
			t.Fatalf("hooks %d after a repeat, want %d", len(hooks.ids), len(revoke))
		}
	})

	t.Run("a failed scan stops before any revocation", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		key := putGrant(t, st, grantSpec{owner: "alice", uid: "uid-1"})
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if err := s.RevokeUser(canceled, deletedAlice(), "user-deleted", ""); err == nil {
			t.Fatal("RevokeUser with a failed scan gave no error")
		}
		if grantByKey(t, st, key).Grant.RevokedAt != 0 {
			t.Fatal("a failed scan revoked a grant")
		}
	})

	t.Run("a user with no UID revokes nothing", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		key := putGrant(t, st, grantSpec{owner: "alice", uid: ""})
		if err := s.RevokeUser(ctx, &v1alpha1.User{ObjectMeta: metav1.ObjectMeta{Name: "alice"}}, "user-deleted", ""); err != nil {
			t.Fatalf("RevokeUser: %v", err)
		}
		if grantByKey(t, st, key).Grant.RevokedAt != 0 {
			t.Fatal("a user with no UID revoked a grant with no UID")
		}
	})

	t.Run("RevokeGrant revokes one grant with its reason and actor", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		var hooks hookCalls
		st.Revoked = hooks.record
		key := putGrant(t, st, grantSpec{owner: "alice", uid: "uid-1"})
		other := putGrant(t, st, grantSpec{owner: "alice", uid: "uid-1"})
		if err := s.RevokeGrant(ctx, key, "admin", "root"); err != nil {
			t.Fatalf("RevokeGrant: %v", err)
		}
		if !revokedWith(t, st, key, "admin") || grantByKey(t, st, other).Grant.RevokedAt != 0 {
			t.Fatal("RevokeGrant revoked the wrong grants")
		}
		if len(hooks.actors) != 1 || hooks.actors[0] != "root" {
			t.Fatalf("hook actors %v, want [root]", hooks.actors)
		}
		missing, _ := store.GrantKey(store.Owner16("alice") + "0000000000000000")
		if err := s.RevokeGrant(ctx, missing, "user", "alice"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("RevokeGrant of a missing grant = %v, want ErrNotFound", err)
		}
	})
}
