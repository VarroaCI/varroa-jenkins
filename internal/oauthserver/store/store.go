package store

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// The admission counts of D12: floor(0.9 × MaxBytes / (MaxValueSize + 256)).
// A bucket that holds this many records refuses each new record, so a
// commit, a touch, and a revocation always find room.
const (
	flowsAdmission   = 14518
	grantsAdmission  = 46603
	clientsAdmission = 9729
	pendingAdmission = 2432
)

// ownerGrantLimit is the most live grants of one owner.
const ownerGrantLimit = 50

// writeHeaderMax is the largest NATS header block of a store write: the
// expected-sequence header with 20 digits. The server compares the value
// and the header block with the value limit of the bucket.
const writeHeaderMax = len("NATS/1.0\r\n") + len(nats.ExpectedLastSubjSeqHdr) + len(": ") + 20 + len("\r\n") + len("\r\n")

// Counts holds the admission count of each bucket. A zero field takes the
// count of D12. Only tests set lower counts.
type Counts struct {
	Flows, Grants, Clients, Pending uint64
}

// Config configures the store. A zero RefreshIdleTTL is 720 hours, the TTL
// of the grants bucket. A zero MaxPending is 500 live pending clients. A nil
// Logger is slog.Default().
type Config struct {
	RefreshIdleTTL time.Duration
	MaxPending     int
	Counts         Counts
	Logger         *slog.Logger
}

// bucket is one OAuth bucket. mu is its admission mutex on this replica.
type bucket struct {
	name     string
	kv       *bus.KV
	maxValue int
	count    uint64
	mu       sync.Mutex
}

// Store keeps the OAuth records. Each method takes the context of its
// caller and passes it to each bus call, so no store call carries a timeout
// of its own. Only the callback holds more than one admission mutex, in the
// order grants, clients, flows.
type Store struct {
	flows, grants, clients, pending *bucket
	maxPending                      int
	log                             *slog.Logger

	// Created and Revoked are the grant hooks. They run only for the write
	// that commits. A nil hook does nothing.
	Created func(rec *GrantRecord, actor string)
	Revoked func(rec *GrantRecord, actor string)

	// testWrite replaces the update call of the store in tests. It is nil in
	// production.
	testWrite func(ctx context.Context, kv *bus.KV, key string, value []byte, last uint64) (uint64, error)

	touchMu sync.Mutex
	touched map[string]time.Time
}

// New creates or updates the four OAuth buckets with the limits of D12.
func New(conn *bus.Conn, cfg Config) (*Store, error) {
	idle := cfg.RefreshIdleTTL
	if idle == 0 {
		idle = 720 * time.Hour
	}
	s := &Store{
		maxPending: cfg.MaxPending,
		log:        cfg.Logger,
		touched:    map[string]time.Time{},
	}
	if s.maxPending == 0 {
		s.maxPending = 500
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	specs := []struct {
		dst      **bucket
		name     string
		ttl      time.Duration
		maxBytes int64
		maxValue int32
		count    uint64
		def      uint64
	}{
		{&s.flows, bus.OAuthFlowsBucket, 10 * time.Minute, 256 << 20, 16 << 10, cfg.Counts.Flows, flowsAdmission},
		{&s.grants, bus.OAuthGrantsBucket, idle, 1 << 30, 20 << 10, cfg.Counts.Grants, grantsAdmission},
		{&s.clients, bus.OAuthClientsBucket, 720 * time.Hour, 256 << 20, 24 << 10, cfg.Counts.Clients, clientsAdmission},
		{&s.pending, bus.OAuthPendingClientsBucket, 24 * time.Hour, 64 << 20, 24 << 10, cfg.Counts.Pending, pendingAdmission},
	}
	for _, sp := range specs {
		kv, err := conn.EnsureKVWithLimits(sp.name, sp.ttl, sp.maxBytes, sp.maxValue)
		if err != nil {
			return nil, err
		}
		count := sp.count
		if count == 0 {
			count = sp.def
		}
		*sp.dst = &bucket{name: sp.name, kv: kv, maxValue: int(sp.maxValue), count: count}
	}
	return s, nil
}

// checkSize refuses a value that, with the header block of its write,
// reaches the value limit of its bucket.
func (s *Store) checkSize(b *bucket, value []byte) error {
	if len(value)+writeHeaderMax >= b.maxValue {
		s.log.Error("oauth store refused an oversized value", "bucket", b.name, "size", len(value))
		return ErrTooLarge
	}
	return nil
}

// update is the only update path of the store. It measures the value, and
// it logs each refused or failed write at level Error with the bucket name.
// It refuses revision zero, because NATS reads an update at revision zero as
// a create, and that create would pass the admission count.
func (s *Store) update(ctx context.Context, b *bucket, key string, value []byte, last uint64) (uint64, error) {
	if last == 0 {
		return 0, ErrConflict
	}
	if err := s.checkSize(b, value); err != nil {
		return 0, err
	}
	write := s.testWrite
	if write == nil {
		write = func(ctx context.Context, kv *bus.KV, key string, value []byte, last uint64) (uint64, error) {
			return kv.UpdateContext(ctx, key, value, last)
		}
	}
	rev, err := write(ctx, b.kv, key, value, last)
	if err != nil && !errors.Is(err, bus.ErrKVRevisionMismatch) {
		s.log.Error("oauth store write failed", "bucket", b.name, "error", err)
	}
	return rev, err
}

// admitCreate creates a new key under the admission mutex of its bucket. It
// holds the mutex through the create, so the count and the create are one
// step on this replica. extra, when not nil, gets the count and can refuse.
// A create of a key that holds a live value gives bus.ErrKVRevisionMismatch.
func (s *Store) admitCreate(ctx context.Context, b *bucket, key string, value []byte, extra func(n uint64) error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.kv.Count(ctx)
	if err != nil {
		return err
	}
	if n >= b.count {
		return ErrFull
	}
	if extra != nil {
		if err := extra(n); err != nil {
			return err
		}
	}
	if err := s.checkSize(b, value); err != nil {
		return err
	}
	_, err = b.kv.CreateContext(ctx, key, value)
	return err
}

// HoldGrants locks the admission mutex of the grants bucket for the
// callback and checks the admission count. On an error it has released the
// mutex. The release function unlocks it and clears tx.GrantsHeld. A second
// call of the release function does nothing.
func (s *Store) HoldGrants(ctx context.Context, tx *Tx) (func(), error) {
	s.grants.mu.Lock()
	n, err := s.grants.kv.Count(ctx)
	if err != nil {
		s.grants.mu.Unlock()
		return nil, err
	}
	if n >= s.grants.count {
		s.grants.mu.Unlock()
		return nil, ErrFull
	}
	tx.GrantsHeld = true
	var once sync.Once
	return func() {
		once.Do(func() {
			tx.GrantsHeld = false
			s.grants.mu.Unlock()
		})
	}, nil
}

// StoredGrant is one grant of a scan, with its key and its revision.
type StoredGrant struct {
	Key      string
	Revision uint64
	Record   GrantRecord
}

// GrantsByOwner gives each grant under grant.<owner16>.*. A failed scan
// gives no list, so no caller counts a partial scan. A record that does not
// decode is left out and logged at level Warn.
func (s *Store) GrantsByOwner(ctx context.Context, owner16 string) ([]StoredGrant, error) {
	entries, err := s.grants.kv.EntriesMatching(ctx, "grant."+owner16+".*")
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

// OwnerCount counts the live grants of one owner: not revoked, before
// AbsoluteExpiresAt, and with ownerKind "user" and the UID uid, or with
// ownerKind "ldap" when ownerKind is "ldap".
func (s *Store) OwnerCount(ctx context.Context, owner16, uid, ownerKind string, now time.Time) (int, error) {
	grants, err := s.GrantsByOwner(ctx, owner16)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, g := range grants {
		r := g.Record
		if r.Grant.RevokedAt != 0 || !now.Before(r.AbsoluteExpiresAt) {
			continue
		}
		switch {
		case r.OwnerKind == "user" && r.UserUID == uid:
			n++
		case r.OwnerKind == "ldap" && ownerKind == "ldap":
			n++
		}
	}
	return n, nil
}
