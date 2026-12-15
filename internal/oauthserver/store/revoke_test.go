package store

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// testRevoke checks the revocation rounds, the settle rule, the touch, and the
// refused-write log.
func testRevoke(t *testing.T) {
	ctx := context.Background()

	t.Run("revocation commits once and calls the hook once", func(t *testing.T) {
		s, key, _, _ := commitFixture(t)
		var hooks []string
		s.Revoked = func(rec *GrantRecord, actor string) { hooks = append(hooks, rec.RevokedReason+"|"+actor) }
		if err := s.Revoke(ctx, key, "user", "hal"); err != nil {
			t.Fatalf("Revoke: %v", err)
		}
		if len(hooks) != 1 || hooks[0] != "user|hal" {
			t.Fatalf("Revoked hook calls = %v; want one call with the reason and the actor", hooks)
		}
		stored, _, err := s.ReadGrant(ctx, key)
		if err != nil || stored.Grant.RevokedAt == 0 || stored.RevokedReason != "user" {
			t.Fatalf("stored grant = revoked at %d, reason %q, %v; want the revocation", stored.Grant.RevokedAt, stored.RevokedReason, err)
		}
	})

	t.Run("a second revocation changes nothing", func(t *testing.T) {
		s, key, _, _ := commitFixture(t)
		hooks := 0
		s.Revoked = func(*GrantRecord, string) { hooks++ }
		if err := s.Revoke(ctx, key, "user", ""); err != nil {
			t.Fatalf("first Revoke: %v", err)
		}
		before, rev, _ := s.ReadGrant(ctx, key)
		if err := s.Revoke(ctx, key, "admin", ""); err != nil {
			t.Fatalf("second Revoke: %v", err)
		}
		after, revAfter, _ := s.ReadGrant(ctx, key)
		if hooks != 1 || rev != revAfter || after.RevokedReason != before.RevokedReason {
			t.Fatalf("second revocation: %d hook calls, revision %d to %d, reason %q; want no change", hooks, rev, revAfter, after.RevokedReason)
		}
	})

	t.Run("a concurrent commit repeats on the new revision", func(t *testing.T) {
		s, key, rev, old := commitFixture(t)
		at := testNow().Add(time.Minute)
		calls := 0
		s.testWrite = func(ctx context.Context, kv *bus.KV, key string, value []byte, last uint64) (uint64, error) {
			calls++
			if calls == 1 {
				// Another writer commits at the revision of the read. The
				// revocation then loses and reads the new value.
				other := stagedFrom(old, at)
				raw, err := encodeGrant(other)
				if err != nil {
					t.Fatalf("encode: %v", err)
				}
				if _, err := kv.UpdateContext(ctx, key, raw, last); err != nil {
					t.Fatalf("concurrent write: %v", err)
				}
				return 0, bus.ErrKVRevisionMismatch
			}
			return kv.UpdateContext(ctx, key, value, last)
		}
		hooks := 0
		s.Revoked = func(*GrantRecord, string) { hooks++ }
		if err := s.Revoke(ctx, key, "user", ""); err != nil {
			t.Fatalf("Revoke: %v", err)
		}
		stored, newRev, err := s.ReadGrant(ctx, key)
		if err != nil || newRev == rev || hooks != 1 || stored.Grant.RevokedAt == 0 || !stored.LastUsedAt.Equal(at) {
			t.Fatalf("after the repeat: hooks %d, calls %d, revoked %d, last used %v, %v; want one revocation that keeps the concurrent change",
				hooks, calls, stored.Grant.RevokedAt, stored.LastUsedAt, err)
		}
	})

	t.Run("five conflicts give ErrRevokeConflict", func(t *testing.T) {
		s, key, _, _ := commitFixture(t)
		calls := 0
		s.testWrite = func(context.Context, *bus.KV, string, []byte, uint64) (uint64, error) {
			calls++
			return 0, bus.ErrKVRevisionMismatch
		}
		hooks := 0
		s.Revoked = func(*GrantRecord, string) { hooks++ }
		if err := s.Revoke(ctx, key, "user", ""); err != ErrRevokeConflict {
			t.Fatalf("Revoke after five conflicts = %v; want ErrRevokeConflict", err)
		}
		s.testWrite = nil
		stored, _, err := s.ReadGrant(ctx, key)
		if calls != revokeRounds || hooks != 0 || err != nil || stored.Grant.RevokedAt != 0 {
			t.Fatalf("after five conflicts: %d writes, %d hook calls, revoked %d, %v; want %d writes, no hook, and an unchanged grant",
				calls, hooks, stored.Grant.RevokedAt, err, revokeRounds)
		}
	})

	t.Run("unknown result with the staged value calls the hook", func(t *testing.T) {
		s, key, _, _ := commitFixture(t)
		s.testWrite = func(ctx context.Context, kv *bus.KV, key string, value []byte, last uint64) (uint64, error) {
			if _, err := kv.UpdateContext(ctx, key, value, last); err != nil {
				t.Fatalf("write under the test seam: %v", err)
			}
			return 0, context.DeadlineExceeded
		}
		hooks := 0
		s.Revoked = func(*GrantRecord, string) { hooks++ }
		if err := s.Revoke(ctx, key, "client", ""); err != nil {
			t.Fatalf("Revoke with a timeout after the write: %v", err)
		}
		if hooks != 1 {
			t.Fatalf("Revoked hook calls = %d; want 1", hooks)
		}
	})

	t.Run("a commit that loses to a revocation reads the revoked grant", func(t *testing.T) {
		s, key, rev, old := commitFixture(t)
		if err := s.Revoke(ctx, key, "user", ""); err != nil {
			t.Fatalf("Revoke: %v", err)
		}
		out, got, err := s.Commit(ctx, key, rev, old, stagedFrom(old, testNow()), 0)
		if err != nil || out != Conflict || got == nil || got.Grant.RevokedAt == 0 {
			t.Fatalf("Commit after a revocation = %v, %v, %v; want Conflict with the revoked grant", out, got, err)
		}
	})

	t.Run("a revocation ends at its deadline on a stopped server", func(t *testing.T) {
		s, srv := newTestStore(t, Config{})
		rec := testGrant("user:ivy", "1", 1)
		createTestGrant(t, s, rec)
		key, _ := GrantKey(rec.Grant.ID)
		srv.Shutdown()
		cctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		start := time.Now()
		err := s.Revoke(cctx, key, "user", "")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Revoke on a stopped server = %v; want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("Revoke took %v after a 100 ms deadline", elapsed)
		}
	})

	t.Run("refused revocation write is logged at error", func(t *testing.T) {
		var buf syncBuf
		s, key, _, _ := commitFixture(t)
		s.log = newLogger(&buf)
		s.testWrite = func(context.Context, *bus.KV, string, []byte, uint64) (uint64, error) {
			return 0, &nats.APIError{Code: 500, ErrorCode: 10000, Description: "refused"}
		}
		if err := s.Revoke(ctx, key, "user", ""); err != ErrRevokeConflict {
			t.Fatalf("Revoke of a refused write = %v; want ErrRevokeConflict", err)
		}
		out := buf.String()
		if !containsAll(out, "level=ERROR", "bucket=varroa_oauth_grants") {
			t.Fatalf("refused write is not logged at Error with its bucket: %q", out)
		}
	})

	t.Run("touch changes only the last-used time", func(t *testing.T) {
		s, key, _, _ := commitFixture(t)
		before, _, err := s.ReadGrant(ctx, key)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		at := testNow().Add(time.Hour)
		s.TouchLastUsed(ctx, key, at)
		after, _, err := s.ReadGrant(ctx, key)
		if err != nil {
			t.Fatalf("read after touch: %v", err)
		}
		before.LastUsedAt = at
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("touch changed more than LastUsedAt: %+v; want %+v", after, before)
		}
	})

	t.Run("touch skips a revoked grant", func(t *testing.T) {
		s, key, _, _ := commitFixture(t)
		if err := s.Revoke(ctx, key, "user", ""); err != nil {
			t.Fatalf("Revoke: %v", err)
		}
		before, _, _ := s.ReadGrant(ctx, key)
		s.TouchLastUsed(ctx, key, testNow().Add(time.Hour))
		after, _, _ := s.ReadGrant(ctx, key)
		if !after.LastUsedAt.Equal(before.LastUsedAt) {
			t.Fatalf("touch of a revoked grant moved LastUsedAt to %v", after.LastUsedAt)
		}
	})
}

// containsAll reports whether s holds each of the parts.
func containsAll(s string, parts ...string) bool {
	for _, p := range parts {
		if !strings.Contains(s, p) {
			return false
		}
	}
	return true
}
