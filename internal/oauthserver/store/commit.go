package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// Outcome is the result of a grant commit.
type Outcome int

// The outcomes of Commit. NotCommitted means that the leader still holds the
// old value. Conflict means that another writer won; the leader value, nil
// when the key is gone, comes with it. Unknown means that the leader read
// failed, and the caller answers 503.
const (
	Committed Outcome = iota
	NotCommitted
	Conflict
	Unknown
)

// Commit writes staged at oldRev, one update at the revision of the leader
// read. A deadline above zero bounds the publish only and starts immediately
// before it; zero keeps the context of the caller. A failed publish other
// than a revision conflict has an unknown result, so Commit reads the leader
// with ctx, not with the ended publish context: the bytes that it sent mean
// committed, the revision oldRev means not committed, and each other value
// means that another writer won.
func (s *Store) Commit(ctx context.Context, key string, oldRev uint64, old, staged *GrantRecord, deadline time.Duration) (Outcome, *GrantRecord, error) {
	value, err := encodeGrant(staged)
	if err != nil {
		return Unknown, nil, err
	}
	cctx := ctx
	if deadline > 0 {
		var cancel context.CancelFunc
		cctx, cancel = context.WithTimeout(ctx, deadline)
		defer cancel()
	}
	_, err = s.update(cctx, s.grants, key, value, oldRev)
	if err == nil {
		return Committed, staged, nil
	}
	if errors.Is(err, ErrTooLarge) {
		return NotCommitted, old, err
	}
	lead, rev, rerr := s.grants.kv.EntryFromLeader(ctx, key)
	if rerr != nil {
		return Unknown, nil, rerr
	}
	if lead == nil {
		return Conflict, nil, nil
	}
	if !errors.Is(err, bus.ErrKVRevisionMismatch) {
		if bytes.Equal(lead, value) {
			return Committed, staged, nil
		}
		if rev == oldRev {
			return NotCommitted, old, nil
		}
	}
	var rec GrantRecord
	if err := json.Unmarshal(lead, &rec); err != nil {
		return Unknown, nil, fmt.Errorf("decode grant %s: %w", key, err)
	}
	return Conflict, &rec, nil
}
