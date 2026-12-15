package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// commitFixture creates one grant and returns the store, its key, its
// revision, and its stored value.
func commitFixture(t *testing.T) (*Store, string, uint64, *GrantRecord) {
	t.Helper()
	s, _ := newTestStore(t, Config{})
	rec := testGrant("user:hal", "1", 1)
	createTestGrant(t, s, rec)
	key, _ := GrantKey(rec.Grant.ID)
	old, rev, err := s.ReadGrant(context.Background(), key)
	if err != nil {
		t.Fatalf("read grant: %v", err)
	}
	return s, key, rev, old
}

// stagedFrom returns a copy of old with a new last-used time.
func stagedFrom(old *GrantRecord, at time.Time) *GrantRecord {
	staged := *old
	staged.LastUsedAt = at
	return &staged
}

// testCommit checks the outcome of one grant commit in each case of the
// revision and the settle rule.
func testCommit(t *testing.T) {
	ctx := context.Background()
	at := testNow().Add(time.Minute)

	t.Run("success", func(t *testing.T) {
		s, key, rev, old := commitFixture(t)
		staged := stagedFrom(old, at)
		out, got, err := s.Commit(ctx, key, rev, old, staged, 0)
		if err != nil || out != Committed || got != staged {
			t.Fatalf("Commit = %v, %v, %v; want Committed and the staged grant", out, got, err)
		}
		stored, newRev, err := s.ReadGrant(ctx, key)
		if err != nil || newRev == rev || !stored.LastUsedAt.Equal(at) {
			t.Fatalf("stored grant = %v at %d, %v; want the new last-used time at a new revision", stored.LastUsedAt, newRev, err)
		}
	})

	t.Run("a second writer wins", func(t *testing.T) {
		s, key, rev, old := commitFixture(t)
		other := stagedFrom(old, at.Add(time.Second))
		value, err := encodeGrant(other)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if _, err := s.grants.kv.UpdateContext(ctx, key, value, rev); err != nil {
			t.Fatalf("other writer: %v", err)
		}
		out, got, err := s.Commit(ctx, key, rev, old, stagedFrom(old, at), 0)
		if err != nil || out != Conflict || got == nil || !got.LastUsedAt.Equal(other.LastUsedAt) {
			t.Fatalf("Commit after another writer = %v, %v, %v; want Conflict with the other writer's value", out, got, err)
		}
	})

	t.Run("timeout settled as committed", func(t *testing.T) {
		s, key, rev, old := commitFixture(t)
		s.testWrite = func(ctx context.Context, kv *bus.KV, key string, value []byte, last uint64) (uint64, error) {
			if _, err := kv.UpdateContext(ctx, key, value, last); err != nil {
				t.Fatalf("write under the test seam: %v", err)
			}
			return 0, context.DeadlineExceeded
		}
		staged := stagedFrom(old, at)
		out, _, err := s.Commit(ctx, key, rev, old, staged, 0)
		if err != nil || out != Committed {
			t.Fatalf("Commit with a timeout after the write = %v, %v; want Committed", out, err)
		}
	})

	t.Run("timeout settled as not committed", func(t *testing.T) {
		s, key, rev, old := commitFixture(t)
		s.testWrite = func(context.Context, *bus.KV, string, []byte, uint64) (uint64, error) {
			return 0, context.DeadlineExceeded
		}
		out, got, err := s.Commit(ctx, key, rev, old, stagedFrom(old, at), 0)
		if err != nil || out != NotCommitted || got == nil || got.Grant.ID != old.Grant.ID {
			t.Fatalf("Commit with a timeout before the write = %v, %v, %v; want NotCommitted with the old grant", out, got, err)
		}
	})

	t.Run("timeout settled as another writer", func(t *testing.T) {
		s, key, rev, old := commitFixture(t)
		other := stagedFrom(old, at.Add(time.Second))
		s.testWrite = func(ctx context.Context, kv *bus.KV, key string, _ []byte, last uint64) (uint64, error) {
			value, err := encodeGrant(other)
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			if _, err := kv.UpdateContext(ctx, key, value, last); err != nil {
				t.Fatalf("other writer under the test seam: %v", err)
			}
			return 0, context.DeadlineExceeded
		}
		out, got, err := s.Commit(ctx, key, rev, old, stagedFrom(old, at), 0)
		if err != nil || out != Conflict || got == nil || !got.LastUsedAt.Equal(other.LastUsedAt) {
			t.Fatalf("Commit with a timeout and another writer = %v, %v, %v; want Conflict with the other value", out, got, err)
		}
	})

	t.Run("deadline ends before the stream answers", func(t *testing.T) {
		s, key, rev, old := commitFixture(t)
		s.testWrite = func(ctx context.Context, _ *bus.KV, _ string, _ []byte, _ uint64) (uint64, error) {
			<-ctx.Done()
			return 0, ctx.Err()
		}
		start := time.Now()
		out, got, err := s.Commit(ctx, key, rev, old, stagedFrom(old, at), 100*time.Millisecond)
		if err != nil || out != NotCommitted || got == nil {
			t.Fatalf("Commit at the deadline = %v, %v, %v; want NotCommitted from the leader read", out, got, err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("Commit took %v after a 100 ms deadline", elapsed)
		}
	})

	t.Run("failed leader read gives unknown", func(t *testing.T) {
		s, key, rev, old := commitFixture(t)
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		s.testWrite = func(context.Context, *bus.KV, string, []byte, uint64) (uint64, error) {
			cancel()
			return 0, errors.New("publish failed")
		}
		out, got, err := s.Commit(cctx, key, rev, old, stagedFrom(old, at), 0)
		if err == nil || out != Unknown || got != nil {
			t.Fatalf("Commit with a failed leader read = %v, %v, %v; want Unknown and an error", out, got, err)
		}
	})

	t.Run("too large is refused without a read", func(t *testing.T) {
		s, key, rev, old := commitFixture(t)
		staged := stagedFrom(old, at)
		staged.Identity.Extra = map[string]string{"big": strings.Repeat("x", 20<<10)}
		out, got, err := s.Commit(ctx, key, rev, old, staged, 0)
		if err != ErrTooLarge || out != NotCommitted || got != old {
			t.Fatalf("Commit of an oversized grant = %v, %v, %v; want NotCommitted, the old grant, and ErrTooLarge", out, got, err)
		}
		stored, _, err := s.ReadGrant(ctx, key)
		if err != nil || stored.Grant.ID != old.Grant.ID {
			t.Fatalf("stored grant changed after a refused commit: %v", err)
		}
	})
}
