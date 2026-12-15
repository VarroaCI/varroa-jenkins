package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// revokeRounds is the most writes of one revocation.
const revokeRounds = 5

// touchRounds is the most writes of one last-used touch.
const touchRounds = 3

// Revoke sets RevokedAt (Unix seconds) and the reason of a grant, with an
// update at the revision of each leader read, in revokeRounds rounds at most.
// A grant that is already revoked gives nil and no hook. A missing grant
// gives ErrNotFound. Each round starts with a check of ctx, so the deadline
// of the caller bounds the whole revocation. An unknown write result is
// settled by a leader read with the same ctx: the staged RevokedAt and reason
// mean that this write committed. The Revoked hook runs only for the write
// that commits. When the last round conflicts too, it gives ErrRevokeConflict
// and this revocation leaves the grant unchanged.
func (s *Store) Revoke(ctx context.Context, key, reason, actor string) error {
	for range revokeRounds {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec, rev, err := s.ReadGrant(ctx, key)
		if err != nil {
			return err
		}
		if rec.Grant.RevokedAt != 0 {
			return nil
		}
		staged := *rec
		staged.Grant.RevokedAt = int(time.Now().Unix())
		staged.RevokedReason = reason
		value, err := encodeGrant(&staged)
		if err != nil {
			return err
		}
		_, err = s.update(ctx, s.grants, key, value, rev)
		switch {
		case err == nil:
			s.revoked(&staged, actor)
			return nil
		case errors.Is(err, bus.ErrKVRevisionMismatch):
			continue
		case errors.Is(err, ErrTooLarge):
			return err
		}
		lead, _, rerr := s.grants.kv.EntryFromLeader(ctx, key)
		if rerr != nil {
			return rerr
		}
		if lead == nil {
			continue
		}
		var got GrantRecord
		if err := json.Unmarshal(lead, &got); err != nil {
			return err
		}
		if got.Grant.RevokedAt == staged.Grant.RevokedAt && got.RevokedReason == reason {
			s.revoked(&staged, actor)
			return nil
		}
	}
	return ErrRevokeConflict
}

func (s *Store) revoked(rec *GrantRecord, actor string) {
	if s.Revoked != nil {
		s.Revoked(rec, actor)
	}
}

// TouchLastUsed sets LastUsedAt of a grant to t, with an update at the
// revision of the leader read, in touchRounds rounds at most. It changes no
// other field. It skips a revoked grant, a missing grant, a read error, and a
// failed write, because a touch never blocks a token.
func (s *Store) TouchLastUsed(ctx context.Context, key string, t time.Time) {
	for range touchRounds {
		rec, rev, err := s.ReadGrant(ctx, key)
		if err != nil || rec.Grant.RevokedAt != 0 {
			return
		}
		rec.LastUsedAt = t
		value, err := encodeGrant(rec)
		if err != nil {
			return
		}
		_, err = s.update(ctx, s.grants, key, value, rev)
		if !errors.Is(err, bus.ErrKVRevisionMismatch) {
			return
		}
	}
}
