package store

import (
	"context"
	"testing"
	"time"
)

// heldTx returns a Tx that holds the grants mutex, as the callback does, and
// the function that releases it.
func heldTx(t *testing.T, s *Store) (*Tx, func()) {
	t.Helper()
	tx := &Tx{Route: "callback"}
	release, err := s.HoldGrants(context.Background(), tx)
	if err != nil {
		t.Fatalf("hold grants: %v", err)
	}
	return tx, release
}

// pendingLeaderRev reads the pending record of id from the leader. It gives
// the revision, zero when the record is gone.
func pendingLeaderRev(t *testing.T, s *Store, id string) uint64 {
	t.Helper()
	v, rev, err := s.pending.kv.EntryFromLeader(context.Background(), clientKey(id))
	if err != nil {
		t.Fatalf("pending read: %v", err)
	}
	if v == nil {
		return 0
	}
	return rev
}

// testClients checks the client lookup, the pending and active moves in
// each order of D16, the pending admission, the tombstone, and the touch.
func testClients(t *testing.T) {
	ctx := context.Background()

	t.Run("lookup reads pending then active", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		if _, _, err := s.Client(ctx, "dcr_a"); err != ErrNotFound {
			t.Fatalf("Client of an unknown ID = %v; want ErrNotFound", err)
		}
		if err := s.CreatePending(ctx, &ClientRecord{ClientID: "dcr_a", ClientName: "A"}); err != nil {
			t.Fatalf("CreatePending: %v", err)
		}
		rec, pending, err := s.Client(ctx, "dcr_a")
		if err != nil || !pending || rec.ClientName != "A" {
			t.Fatalf("Client of a pending record = %v, pending %v, %v; want the pending record", rec, pending, err)
		}
		tx, release := heldTx(t, s)
		if err := s.Move(ctx, tx, &ClientRecord{ClientID: "dcr_a", ClientName: "A"}); err != nil {
			t.Fatalf("Move: %v", err)
		}
		release()
		rec, pending, err = s.Client(ctx, "dcr_a")
		if err != nil || pending || rec.ClientName != "A" {
			t.Fatalf("Client after the move = %v, pending %v, %v; want the active record", rec, pending, err)
		}
		if err := s.WriteTombstone(ctx, "dcr_a"); err != nil {
			t.Fatalf("WriteTombstone: %v", err)
		}
		if _, _, err := s.Client(ctx, "dcr_a"); err != ErrNotFound {
			t.Fatalf("Client of a tombstone = %v; want ErrNotFound", err)
		}
	})

	t.Run("move creates active and deletes pending", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		if err := s.CreatePending(ctx, &ClientRecord{ClientID: "dcr_b"}); err != nil {
			t.Fatalf("CreatePending: %v", err)
		}
		tx, release := heldTx(t, s)
		defer release()
		if err := s.Move(ctx, tx, &ClientRecord{ClientID: "dcr_b"}); err != nil {
			t.Fatalf("Move: %v", err)
		}
		if rev := pendingLeaderRev(t, s, "dcr_b"); rev != 0 {
			t.Fatalf("pending record still present at revision %d after the move", rev)
		}
	})

	t.Run("move with an active record goes on and deletes pending", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		tx, release := heldTx(t, s)
		defer release()
		if err := s.Move(ctx, tx, &ClientRecord{ClientID: "dcr_c"}); err != nil {
			t.Fatalf("first move: %v", err)
		}
		if err := s.CreatePending(ctx, &ClientRecord{ClientID: "dcr_c"}); err != nil {
			t.Fatalf("pending again: %v", err)
		}
		if err := s.Move(ctx, tx, &ClientRecord{ClientID: "dcr_c"}); err != nil {
			t.Fatalf("second move: %v", err)
		}
		if rev := pendingLeaderRev(t, s, "dcr_c"); rev != 0 {
			t.Fatalf("pending record still present after the second move")
		}
	})

	t.Run("move with a tombstone is refused", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		if err := s.CreatePending(ctx, &ClientRecord{ClientID: "dcr_d"}); err != nil {
			t.Fatalf("CreatePending: %v", err)
		}
		if err := s.WriteTombstone(ctx, "dcr_d"); err != nil {
			t.Fatalf("WriteTombstone: %v", err)
		}
		tx, release := heldTx(t, s)
		defer release()
		if err := s.Move(ctx, tx, &ClientRecord{ClientID: "dcr_d"}); err != ErrNotFound {
			t.Fatalf("Move onto a tombstone = %v; want ErrNotFound", err)
		}
	})

	t.Run("move with a pending record already gone", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		if err := s.CreatePending(ctx, &ClientRecord{ClientID: "dcr_e"}); err != nil {
			t.Fatalf("CreatePending: %v", err)
		}
		if err := s.pending.kv.DeleteContext(ctx, clientKey("dcr_e"), pendingLeaderRev(t, s, "dcr_e")); err != nil {
			t.Fatalf("delete pending: %v", err)
		}
		tx, release := heldTx(t, s)
		defer release()
		if err := s.Move(ctx, tx, &ClientRecord{ClientID: "dcr_e"}); err != nil {
			t.Fatalf("Move with pending gone: %v", err)
		}
	})

	t.Run("move needs the grants mutex", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		if err := s.Move(ctx, &Tx{Route: "callback"}, &ClientRecord{ClientID: "dcr_f"}); err == nil {
			t.Fatal("Move without the grants mutex succeeded")
		}
	})

	t.Run("pending records stop at maxPending", func(t *testing.T) {
		s, _ := newTestStore(t, Config{MaxPending: 2})
		for _, id := range []string{"dcr_g1", "dcr_g2"} {
			if err := s.CreatePending(ctx, &ClientRecord{ClientID: id}); err != nil {
				t.Fatalf("CreatePending %s: %v", id, err)
			}
		}
		if err := s.CreatePending(ctx, &ClientRecord{ClientID: "dcr_g3"}); err != ErrFull {
			t.Fatalf("CreatePending at maxPending = %v; want ErrFull", err)
		}
	})

	t.Run("tombstone create skips the admission count", func(t *testing.T) {
		s, _ := newTestStore(t, Config{Counts: Counts{Clients: 1}})
		tx, release := heldTx(t, s)
		defer release()
		if err := s.Move(ctx, tx, &ClientRecord{ClientID: "dcr_h1"}); err != nil {
			t.Fatalf("first move: %v", err)
		}
		if err := s.Move(ctx, tx, &ClientRecord{ClientID: "dcr_h2"}); err != ErrFull {
			t.Fatalf("move at the clients count = %v; want ErrFull", err)
		}
		if err := s.WriteTombstone(ctx, "dcr_h3"); err != nil {
			t.Fatalf("tombstone at the clients count: %v", err)
		}
	})

	t.Run("present tombstone stays", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		tx, release := heldTx(t, s)
		defer release()
		if err := s.Move(ctx, tx, &ClientRecord{ClientID: "dcr_i"}); err != nil {
			t.Fatalf("move: %v", err)
		}
		if err := s.WriteTombstone(ctx, "dcr_i"); err != nil {
			t.Fatalf("first tombstone: %v", err)
		}
		_, rev, err := s.readClient(ctx, s.clients, "dcr_i")
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if err := s.WriteTombstone(ctx, "dcr_i"); err != nil {
			t.Fatalf("second tombstone: %v", err)
		}
		_, revAfter, err := s.readClient(ctx, s.clients, "dcr_i")
		if err != nil || revAfter != rev {
			t.Fatalf("second tombstone wrote: revision %d to %d, %v; want no write", rev, revAfter, err)
		}
	})

	t.Run("touch at most once a day", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		tx, release := heldTx(t, s)
		defer release()
		if err := s.Move(ctx, tx, &ClientRecord{ClientID: "dcr_j"}); err != nil {
			t.Fatalf("move: %v", err)
		}
		first := testNow()
		s.Touch(ctx, "dcr_j", first)
		lastUsed := func() time.Time {
			rec, _, err := s.Client(ctx, "dcr_j")
			if err != nil {
				t.Fatalf("Client: %v", err)
			}
			return rec.LastUsedAt
		}
		if got := lastUsed(); !got.Equal(first) {
			t.Fatalf("first touch set LastUsedAt to %v; want %v", got, first)
		}
		s.Touch(ctx, "dcr_j", first.Add(time.Hour))
		if got := lastUsed(); !got.Equal(first) {
			t.Fatalf("touch within a day set LastUsedAt to %v; want no change", got)
		}
		later := first.Add(25 * time.Hour)
		s.Touch(ctx, "dcr_j", later)
		if got := lastUsed(); !got.Equal(later) {
			t.Fatalf("touch after a day set LastUsedAt to %v; want %v", got, later)
		}
	})
}
