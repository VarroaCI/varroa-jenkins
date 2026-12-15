package oauthserver

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// putPending creates the pending record of the dynamic client id.
func putPending(t *testing.T, st *store.Store, id string) {
	t.Helper()
	rec := &store.ClientRecord{
		ClientID: id, ClientName: "Client " + id, RedirectURIs: []string{"http://127.0.0.1/cb"},
		GrantTypes: []string{"authorization_code"}, CreatedAt: time.Now().UTC().Truncate(time.Second),
	}
	if err := st.CreatePending(context.Background(), rec); err != nil {
		t.Fatalf("create pending %s: %v", id, err)
	}
}

// putActive makes the dynamic client id active, as its first grant does: a
// pending record, then the move under the grants mutex.
func putActive(t *testing.T, st *store.Store, id string) {
	t.Helper()
	putPending(t, st, id)
	if err := moveClient(st, id); err != nil {
		t.Fatalf("move %s: %v", id, err)
	}
}

// moveClient runs the client move of a first grant of the dynamic client id
// from its pending record.
func moveClient(st *store.Store, id string) error {
	ctx := context.Background()
	rec, _, err := st.Client(ctx, id)
	if err != nil {
		return err
	}
	tx := &store.Tx{Route: "callback"}
	release, err := st.HoldGrants(ctx, tx)
	if err != nil {
		return err
	}
	defer release()
	return st.Move(ctx, tx, rec)
}

// dynamicGrant is a live grant of alice of the dynamic client id.
func dynamicGrant(id string) grantSpec {
	return grantSpec{owner: "alice", uid: "uid-1", clientID: id, clientName: "Client " + id, clientKind: "dynamic"}
}

// adminClients covers the client part of the admin (R43, R44).
func adminClients(t *testing.T) {
	ctx := context.Background()
	const doc = "https://c.example/meta.json"

	t.Run("the list holds each kind once with its live grant count", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		putPending(t, st, "dcr_pend")
		putActive(t, st, "dcr_live")
		putActive(t, st, "dcr_both")
		putPending(t, st, "dcr_both")
		putActive(t, st, "dcr_gone")
		if err := st.WriteTombstone(ctx, "dcr_gone"); err != nil {
			t.Fatalf("tombstone: %v", err)
		}
		putGrant(t, st, dynamicGrant("dcr_live"))
		putGrant(t, st, dynamicGrant("dcr_live"))
		revoked := putGrant(t, st, dynamicGrant("dcr_live"))
		if err := st.Revoke(ctx, revoked, "user", "alice"); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		expired := dynamicGrant("dcr_live")
		expired.expiresAt = time.Now().Add(-time.Minute)
		putGrant(t, st, expired)
		putGrant(t, st, grantSpec{owner: "alice", uid: "uid-1", clientID: doc, clientName: "Doc", clientKind: "metadataDocument"})
		gone := putGrant(t, st, grantSpec{owner: "alice", uid: "uid-1", clientID: "https://gone.example/m.json", clientName: "Gone", clientKind: "metadataDocument"})
		if err := st.Revoke(ctx, gone, "user", "alice"); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		putGrant(t, st, grantSpec{owner: "bob", uid: "uid-2"})

		list, err := s.ListClients(ctx)
		if err != nil {
			t.Fatalf("ListClients: %v", err)
		}
		type row struct {
			id, kind, state string
			count           int
		}
		got := make([]row, 0, len(list))
		for _, c := range list {
			if c.Key != store.Hash32(c.ID) {
				t.Fatalf("client %s has the key %s, want the hash of its ID", c.ID, c.Key)
			}
			got = append(got, row{c.ID, c.Kind, c.State, c.GrantCount})
		}
		want := []row{
			{"dcr_pend", "dynamic", "pending", 0},
			{"dcr_both", "dynamic", "active", 0},
			{"dcr_live", "dynamic", "active", 2},
			{"mixed", "static", "static", 0},
			{"static1", "static", "static", 1},
			{doc, "metadataDocument", "active", 1},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("clients\n got %v\nwant %v", got, want)
		}
		if list[0].Name != "Client dcr_pend" || list[0].CreatedAt.IsZero() || list[5].Name != "Doc" {
			t.Fatalf("client fields %+v", list)
		}
	})

	t.Run("a dynamic delete writes the tombstone and revokes", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		var hooks hookCalls
		st.Revoked = hooks.record
		putActive(t, st, "dcr_live")
		a := putGrant(t, st, dynamicGrant("dcr_live"))
		b := putGrant(t, st, dynamicGrant("dcr_live"))
		other := putGrant(t, st, dynamicGrant("dcr_other"))
		if err := s.DeleteClient(ctx, store.Hash32("dcr_live"), "root"); err != nil {
			t.Fatalf("DeleteClient: %v", err)
		}
		if _, _, err := st.Client(ctx, "dcr_live"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("lookup after the delete = %v, want ErrNotFound", err)
		}
		if !revokedWith(t, st, a, "client-deleted") || !revokedWith(t, st, b, "client-deleted") {
			t.Fatal("a grant of the deleted client is live")
		}
		if grantByKey(t, st, other).Grant.RevokedAt != 0 {
			t.Fatal("a grant of another client was revoked")
		}
		if len(hooks.actors) != 2 || hooks.actors[0] != "root" {
			t.Fatalf("hooks %v, want two with the actor root", hooks.actors)
		}
		list, err := s.ListClients(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range list {
			if c.ID == "dcr_live" {
				t.Fatal("a tombstone is in the list")
			}
		}
	})

	t.Run("a pending delete leaves no pending record and refuses the first grant", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		putPending(t, st, "dcr_pend")
		if err := s.DeleteClient(ctx, store.Hash32("dcr_pend"), "root"); err != nil {
			t.Fatalf("DeleteClient: %v", err)
		}
		pending, err := st.ListPending(ctx)
		if err != nil || len(pending) != 0 {
			t.Fatalf("pending records after the delete: %v, %v", pending, err)
		}
		// The approval that the delete overtook moves no client.
		if err := moveClient(st, "dcr_pend"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("move after the delete = %v, want ErrNotFound", err)
		}
	})

	t.Run("a grant from a move before the tombstone stops at the tombstone", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		putPending(t, st, "dcr_race")
		late := putGrant(t, st, dynamicGrant("dcr_race"))
		if err := moveClient(st, "dcr_race"); err != nil {
			t.Fatalf("move: %v", err)
		}
		if err := s.DeleteClient(ctx, store.Hash32("dcr_race"), "root"); err != nil {
			t.Fatalf("DeleteClient: %v", err)
		}
		if !revokedWith(t, st, late, "client-deleted") {
			t.Fatal("the grant of the move is live")
		}
		if _, _, err := st.Client(ctx, "dcr_race"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("lookup = %v, want ErrNotFound", err)
		}
	})

	t.Run("a repeat finds the client by its tombstone and revokes the rest", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		putActive(t, st, "dcr_half")
		left := putGrant(t, st, dynamicGrant("dcr_half"))
		// An earlier delete wrote the tombstone and stopped before X4.
		if err := st.WriteTombstone(ctx, "dcr_half"); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteClient(ctx, store.Hash32("dcr_half"), "root"); err != nil {
			t.Fatalf("DeleteClient: %v", err)
		}
		if !revokedWith(t, st, left, "client-deleted") {
			t.Fatal("the repeat left a grant live")
		}
	})

	t.Run("a metadata document delete revokes and stores nothing", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		key := putGrant(t, st, grantSpec{owner: "alice", uid: "uid-1", clientID: doc, clientName: "Doc", clientKind: "metadataDocument"})
		if err := s.DeleteClient(ctx, store.Hash32(doc), "root"); err != nil {
			t.Fatalf("DeleteClient: %v", err)
		}
		if !revokedWith(t, st, key, "client-deleted") {
			t.Fatal("the metadata document grant is live")
		}
		active, err := st.ListActive(ctx)
		if err != nil || len(active) != 0 {
			t.Fatalf("active records after the delete: %v, %v", active, err)
		}
	})

	t.Run("a static delete gives ErrStaticClient and revokes nothing", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		key := putGrant(t, st, grantSpec{owner: "alice", uid: "uid-1"})
		if err := s.DeleteClient(ctx, store.Hash32("static1"), "root"); !errors.Is(err, store.ErrStaticClient) {
			t.Fatalf("DeleteClient of a static client = %v, want ErrStaticClient", err)
		}
		if grantByKey(t, st, key).Grant.RevokedAt != 0 {
			t.Fatal("a static client delete revoked a grant")
		}
	})

	t.Run("an unknown key gives ErrNotFound", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		if err := s.DeleteClient(ctx, store.Hash32("dcr_none"), "root"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("DeleteClient = %v, want ErrNotFound", err)
		}
	})

	t.Run("a store fault stops the list and the delete", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		s := authorizeServerOn(t, st)
		putActive(t, st, "dcr_live")
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := s.ListClients(canceled); err == nil {
			t.Fatal("ListClients with a failed scan gave no error")
		}
		if err := s.DeleteClient(canceled, store.Hash32("dcr_live"), "root"); err == nil {
			t.Fatal("DeleteClient with a failed scan gave no error")
		}
		if _, _, err := st.Client(ctx, "dcr_live"); err != nil {
			t.Fatalf("the client changed after a failed delete: %v", err)
		}
	})
}
