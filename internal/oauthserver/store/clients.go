package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// touchInterval is the shortest time between two touches of one client on
// one replica.
const touchInterval = 24 * time.Hour

func clientKey(id string) string { return "client." + id }

// readClient reads client.<id> of one bucket from the stream leader. A
// missing key gives a nil record and no error.
func (s *Store) readClient(ctx context.Context, b *bucket, id string) (*ClientRecord, uint64, error) {
	v, rev, err := b.kv.EntryFromLeader(ctx, clientKey(id))
	if err != nil || v == nil {
		return nil, 0, err
	}
	var rec ClientRecord
	if err := json.Unmarshal(v, &rec); err != nil {
		return nil, 0, fmt.Errorf("decode client %s: %w", id, err)
	}
	return &rec, rev, nil
}

// Client is the one lookup of a dynamic client. It reads the pending record
// and then the active record, both from the stream leader, and pending is
// true when the pending bucket answered. The move creates the active key
// before it deletes the pending key, so a pending miss means that the active
// key exists or the client does not. A tombstone or no record gives
// ErrNotFound. A read error passes up unchanged.
func (s *Store) Client(ctx context.Context, id string) (rec *ClientRecord, pending bool, err error) {
	rec, _, err = s.readClient(ctx, s.pending, id)
	if err != nil {
		return nil, false, err
	}
	if rec != nil {
		return rec, true, nil
	}
	rec, _, err = s.readClient(ctx, s.clients, id)
	if err != nil {
		return nil, false, err
	}
	if rec == nil || rec.Deleted {
		return nil, false, ErrNotFound
	}
	return rec, false, nil
}

// CreatePending creates the pending record of a new dynamic client. It
// refuses with ErrFull at the admission count of the pending bucket and at
// MaxPending live pending records.
func (s *Store) CreatePending(ctx context.Context, rec *ClientRecord) error {
	value, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return s.admitCreate(ctx, s.pending, clientKey(rec.ClientID), value, func(uint64) error {
		live, err := s.pending.kv.EntriesMatching(ctx, "client.*")
		if err != nil {
			return err
		}
		if len(live) >= s.maxPending {
			return ErrFull
		}
		return nil
	})
}

// Move makes a pending client active at its first grant. The callback calls
// it while it holds the grants mutex, so the mutex order is grants, then
// clients. M1 creates the active key; a key that exists lets the move go on.
// The active record is then read from the leader: a tombstone or no record
// gives ErrNotFound, and the grant is refused. M2 deletes the pending key at
// its revision. A pending key that is gone or changed, and each M2 error,
// count as done: the active record exists, and the pending record ends at
// its TTL.
func (s *Store) Move(ctx context.Context, tx *Tx, rec *ClientRecord) error {
	if !tx.GrantsHeld {
		return errors.New("oauth store: client move without the grants mutex")
	}
	key := clientKey(rec.ClientID)
	value, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err := s.admitCreate(ctx, s.clients, key, value, nil); err != nil && !errors.Is(err, bus.ErrKVRevisionMismatch) {
		return err
	}
	active, _, err := s.readClient(ctx, s.clients, rec.ClientID)
	if err != nil {
		return err
	}
	if active == nil || active.Deleted {
		return ErrNotFound
	}
	_, rev, err := s.pending.kv.EntryFromLeader(ctx, key)
	if err != nil {
		s.log.Warn("oauth store kept a pending client after its move", "bucket", s.pending.name, "client", rec.ClientID, "error", err)
		return nil
	}
	if rev == 0 {
		return nil
	}
	if err := s.pending.kv.DeleteContext(ctx, key, rev); err != nil && !errors.Is(err, bus.ErrKVRevisionMismatch) {
		s.log.Warn("oauth store kept a pending client after its move", "bucket", s.pending.name, "client", rec.ClientID, "error", err)
	}
	return nil
}

// WriteTombstone marks an active client deleted. An absent key gets a
// tombstone with no admission count, because a full bucket must not block a
// delete. A present record changes to a tombstone at its revision. A
// present tombstone stays and nothing is written. A conflict reads again and
// repeats until ctx ends.
func (s *Store) WriteTombstone(ctx context.Context, id string) error {
	key := clientKey(id)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		cur, rev, err := s.readClient(ctx, s.clients, id)
		if err != nil {
			return err
		}
		if cur != nil && cur.Deleted {
			return nil
		}
		value, err := json.Marshal(ClientRecord{ClientID: id, Deleted: true, DeletedAt: time.Now()})
		if err != nil {
			return err
		}
		if cur == nil {
			_, err = s.clients.kv.CreateContext(ctx, key, value)
		} else {
			_, err = s.update(ctx, s.clients, key, value, rev)
		}
		if err == nil {
			return nil
		}
		if !errors.Is(err, bus.ErrKVRevisionMismatch) {
			return err
		}
	}
}

// Touch sets LastUsedAt of an active client, at most once in touchInterval
// for each client on this replica. The caller calls it after a token
// commit. The time is kept before the write, so a failed touch also waits.
// A conflict, a tombstone, a missing record, and an error skip the touch.
func (s *Store) Touch(ctx context.Context, id string, now time.Time) {
	s.touchMu.Lock()
	last, seen := s.touched[id]
	if seen && now.Sub(last) < touchInterval {
		s.touchMu.Unlock()
		return
	}
	s.touched[id] = now
	s.touchMu.Unlock()

	rec, rev, err := s.readClient(ctx, s.clients, id)
	if err != nil || rec == nil || rec.Deleted {
		return
	}
	rec.LastUsedAt = now
	value, err := json.Marshal(rec)
	if err != nil {
		return
	}
	_, _ = s.update(ctx, s.clients, clientKey(id), value, rev)
}

// ErrStaticClient is the answer of a delete of a static client. A static
// client leaves only through the chart value auth.mcp.oauth.staticClients.
var ErrStaticClient = errors.New("oauth store: static client")

// pendingDeleteRounds is the most deletes of one pending record.
const pendingDeleteRounds = 3

// ListPending gives each pending client record. A failed scan gives no list.
func (s *Store) ListPending(ctx context.Context) ([]ClientRecord, error) {
	return s.listClients(ctx, s.pending)
}

// ListActive gives each active client record. A tombstone is in the list
// with Deleted true. A failed scan gives no list.
func (s *Store) ListActive(ctx context.Context) ([]ClientRecord, error) {
	return s.listClients(ctx, s.clients)
}

// listClients scans the client records of one bucket. A record that does not
// decode is left out and logged at level Warn.
func (s *Store) listClients(ctx context.Context, b *bucket) ([]ClientRecord, error) {
	entries, err := b.kv.EntriesMatching(ctx, "client.*")
	if err != nil {
		return nil, err
	}
	out := make([]ClientRecord, 0, len(entries))
	for _, e := range entries {
		var rec ClientRecord
		if err := json.Unmarshal(e.Value, &rec); err != nil {
			s.log.Warn("oauth store skipped a client that does not decode", "bucket", b.name, "key", e.Key, "error", err)
			continue
		}
		out = append(out, rec)
	}
	return out, nil
}

// ListGrants gives each grant of the grants bucket with its key and its
// revision. A failed scan gives no list, so no caller counts or revokes from
// a partial scan.
func (s *Store) ListGrants(ctx context.Context) ([]StoredGrant, error) {
	entries, err := s.grants.kv.EntriesMatching(ctx, "grant.>")
	if err != nil {
		return nil, err
	}
	out := make([]StoredGrant, 0, len(entries))
	for _, e := range entries {
		var rec GrantRecord
		if err := json.Unmarshal(e.Value, &rec); err != nil {
			s.log.Warn("oauth store skipped a grant that does not decode", "key", e.Key, "error", err)
			continue
		}
		out = append(out, StoredGrant{Key: e.Key, Revision: e.Revision, Record: rec})
	}
	return out, nil
}

// DeletePending deletes the pending record of a dynamic client at the
// revision of a leader read. A missing record gives nil. A delete that loses
// reads again, in pendingDeleteRounds rounds at most, and then gives
// ErrConflict.
func (s *Store) DeletePending(ctx context.Context, id string) error {
	key := clientKey(id)
	for range pendingDeleteRounds {
		_, rev, err := s.pending.kv.EntryFromLeader(ctx, key)
		if err != nil {
			return err
		}
		if rev == 0 {
			return nil
		}
		err = s.pending.kv.DeleteContext(ctx, key, rev)
		if err == nil {
			return nil
		}
		if !errors.Is(err, bus.ErrKVRevisionMismatch) {
			return err
		}
	}
	return ErrConflict
}
