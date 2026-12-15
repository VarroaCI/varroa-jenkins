package oauthserver

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// verifierRevokedMsg is the payload of bus.OAuthRevokedSubject for grantID.
func verifierRevokedMsg(grantID string) []byte {
	return []byte(`{"grantId":"` + grantID + `"}`)
}

// cacheLen answers the number of cache entries and of index keys of grantID.
func (v *Verifier) cacheLen(grantID string) (entries, indexed int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.cache), len(v.index[grantID])
}

func verifierCache(t *testing.T) {
	ctx := context.Background()

	t.Run("limits", func(t *testing.T) {
		if verifyCacheMax != 10000 || verifyCacheLife != 60*time.Second || denyLife != 2*time.Minute || touchEvery != time.Minute {
			t.Fatalf("limits %d %v %v %v, want 10000 60s 2m 1m", verifyCacheMax, verifyCacheLife, denyLife, touchEvery)
		}
	})

	t.Run("a hit makes no read", func(t *testing.T) {
		h := newVerifierHarness(t)
		token := h.grantWithToken(t, h.userGrant(), nil)
		if _, _, err := h.v.Verify(ctx, token); err != nil {
			t.Fatalf("Verify: %v", err)
		}
		// With the connection closed, a read fails. The hit answers.
		h.conn.Close()
		h.clock.add(59 * time.Second)
		claims, cred, err := h.v.Verify(ctx, token)
		if err != nil || claims.Subject != "oidc-sub-alice" || cred.Kind != auth.CredentialOAuth {
			t.Fatalf("Verify = %+v, %+v, %v", claims, cred, err)
		}
		if n := h.users.reads(); n != 1 {
			t.Fatalf("user reads %d, want 1", n)
		}
	})

	t.Run("a hit answers a copy", func(t *testing.T) {
		h := newVerifierHarness(t)
		token := h.grantWithToken(t, h.userGrant(), nil)
		claims, cred, err := h.v.Verify(ctx, token)
		if err != nil {
			t.Fatalf("Verify: %v", err)
		}
		claims.Groups[0] = "changed"
		claims.Extra["department"] = "changed"
		cred.Scopes[0] = "changed"
		claims, cred, err = h.v.Verify(ctx, token)
		if err != nil || claims.Groups[0] != "idp-admins" || claims.Extra["department"] != "ops" || cred.Scopes[0] != "mcp:read" {
			t.Fatalf("second answer %+v, %+v, %v", claims, cred, err)
		}
	})

	t.Run("entry life counted from the leader read", func(t *testing.T) {
		h := newVerifierHarness(t)
		token := h.grantWithToken(t, h.userGrant(), nil)
		// The owner read comes after the leader read. The clock moves 10 s
		// there, so a life counted from the insert would end 10 s later.
		h.users.set(func(f *verifierUsers) { f.onGet = func() { h.clock.add(10 * time.Second) } })
		if _, _, err := h.v.Verify(ctx, token); err != nil {
			t.Fatalf("Verify: %v", err)
		}
		h.users.set(func(f *verifierUsers) { f.onGet = nil })
		h.clock.add(50*time.Second - time.Nanosecond)
		if _, _, err := h.v.Verify(ctx, token); err != nil || h.users.reads() != 1 {
			t.Fatalf("Verify at L+60s-1ns: %v, reads %d; want a hit", err, h.users.reads())
		}
		h.clock.add(time.Nanosecond)
		if _, _, err := h.v.Verify(ctx, token); err != nil || h.users.reads() != 2 {
			t.Fatalf("Verify at L+60s: %v, reads %d; want a new fill", err, h.users.reads())
		}
	})

	t.Run("a cached token ends at its expiry", func(t *testing.T) {
		h := newVerifierHarness(t)
		token := h.grantWithToken(t, h.userGrant(), func(e *store.AccessEntry) {
			e.ExpiresAt = h.clock.now().Add(20 * time.Second)
		})
		if _, _, err := h.v.Verify(ctx, token); err != nil {
			t.Fatalf("Verify: %v", err)
		}
		h.clock.add(25 * time.Second)
		if _, _, err := h.v.Verify(ctx, token); !errors.Is(err, errInvalid) {
			t.Fatalf("Verify 25 s later: %v, want errInvalid", err)
		}
	})

	t.Run("a cached token ends at the absolute expiry", func(t *testing.T) {
		h := newVerifierHarness(t)
		rec := h.userGrant()
		rec.AbsoluteExpiresAt = h.clock.now().Add(30 * time.Second)
		token := h.grantWithToken(t, rec, nil)
		if _, _, err := h.v.Verify(ctx, token); err != nil {
			t.Fatalf("Verify: %v", err)
		}
		h.clock.add(30 * time.Second)
		if _, _, err := h.v.Verify(ctx, token); !errors.Is(err, errInvalid) {
			t.Fatalf("Verify at the absolute expiry: %v, want errInvalid", err)
		}
	})

	t.Run("a missed broadcast ends the token 60 s after the leader read", func(t *testing.T) {
		h := newVerifierHarness(t)
		rec := h.userGrant()
		token := h.grantWithToken(t, rec, nil)
		if _, _, err := h.v.Verify(ctx, token); err != nil {
			t.Fatalf("Verify: %v", err)
		}
		// The store revokes the grant, and no message reaches this replica.
		key, _ := store.GrantKey(rec.Grant.ID)
		if err := h.st.Revoke(ctx, key, "user", "alice"); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		h.clock.add(60*time.Second - time.Nanosecond)
		if _, _, err := h.v.Verify(ctx, token); err != nil {
			t.Fatalf("Verify before the bound: %v; the cache answers until L+60s", err)
		}
		h.clock.add(time.Nanosecond)
		if _, _, err := h.v.Verify(ctx, token); !errors.Is(err, errInvalid) {
			t.Fatalf("Verify at L+60s: %v, want errInvalid", err)
		}
	})

	t.Run("a broadcast during a fill refuses the insert", func(t *testing.T) {
		h := newVerifierHarness(t)
		rec := h.userGrant()
		token := h.grantWithToken(t, rec, nil)
		// The message arrives 1 ms after the fill start and 1 ms before its
		// insert: the owner read of the fill runs it.
		h.users.set(func(f *verifierUsers) {
			f.onGet = func() {
				h.clock.add(time.Millisecond)
				h.v.revoked(verifierRevokedMsg(rec.Grant.ID))
				h.clock.add(time.Millisecond)
			}
		})
		if _, _, err := h.v.Verify(ctx, token); !errors.Is(err, errInvalid) {
			t.Fatalf("Verify: %v, want errInvalid", err)
		}
		if n, idx := h.v.cacheLen(rec.Grant.ID); n != 0 || idx != 0 {
			t.Fatalf("cache %d entries, %d index keys; want 0 and 0", n, idx)
		}
	})

	t.Run("a fill that starts at the time of the message stores nothing", func(t *testing.T) {
		h := newVerifierHarness(t)
		rec := h.userGrant()
		token := h.grantWithToken(t, rec, nil)
		h.v.revoked(verifierRevokedMsg(rec.Grant.ID))
		if _, _, err := h.v.Verify(ctx, token); !errors.Is(err, errInvalid) {
			t.Fatalf("Verify: %v, want errInvalid", err)
		}
		if n, _ := h.v.cacheLen(rec.Grant.ID); n != 0 {
			t.Fatalf("cache %d entries, want 0", n)
		}
		// A fill that starts after the message reads the grant again. The
		// store did not revoke this grant, so that fill stores its entry.
		h.clock.add(time.Nanosecond)
		if _, _, err := h.v.Verify(ctx, token); err != nil {
			t.Fatalf("Verify after the message: %v", err)
		}
	})

	t.Run("a fill over the budget answers ErrUnavailable", func(t *testing.T) {
		h := newVerifierHarness(t)
		rec := h.userGrant()
		token := h.grantWithToken(t, rec, nil)
		h.users.set(func(f *verifierUsers) {
			f.onGet = func() { h.clock.add(verifyFillBudget + time.Second) }
		})
		if _, _, err := h.v.Verify(ctx, token); !errors.Is(err, auth.ErrUnavailable) {
			t.Fatalf("Verify: %v, want auth.ErrUnavailable", err)
		}
		if n, _ := h.v.cacheLen(rec.Grant.ID); n != 0 {
			t.Fatalf("cache %d entries, want 0", n)
		}
		// The first fill stored no entry, so the next call reads again.
		h.users.set(func(f *verifierUsers) { f.onGet = nil })
		reads := h.users.reads()
		if _, _, err := h.v.Verify(ctx, token); err != nil || h.users.reads() != reads+1 {
			t.Fatalf("second Verify: %v, reads %d; want an answer from a new fill", err, h.users.reads()-reads)
		}
	})

	t.Run("a token that expires during its fill is refused", func(t *testing.T) {
		h := newVerifierHarness(t)
		token := h.grantWithToken(t, h.userGrant(), func(e *store.AccessEntry) {
			e.ExpiresAt = h.clock.now().Add(5 * time.Second)
		})
		h.users.set(func(f *verifierUsers) {
			f.onGet = func() { h.clock.add(10 * time.Second) }
		})
		_, _, err := h.v.Verify(ctx, token)
		if !errors.Is(err, errInvalid) || errors.Is(err, auth.ErrUnavailable) {
			t.Fatalf("Verify: %v, want errInvalid", err)
		}
	})

	t.Run("a fill at the budget answers", func(t *testing.T) {
		h := newVerifierHarness(t)
		token := h.grantWithToken(t, h.userGrant(), nil)
		h.users.set(func(f *verifierUsers) {
			f.onGet = func() { h.clock.add(verifyFillBudget) }
		})
		if _, _, err := h.v.Verify(ctx, token); err != nil {
			t.Fatalf("Verify: %v, want an answer", err)
		}
	})

	t.Run("a deny time ends after 2 minutes", func(t *testing.T) {
		h := newVerifierHarness(t)
		rec := h.userGrant()
		other := h.userGrant()
		h.grantWithToken(t, other, nil)
		token := h.grantWithToken(t, rec, nil)
		// The message comes at the fill start. The fill ends 2 minutes
		// later, past its budget, so it answers ErrUnavailable and stores
		// nothing.
		h.users.set(func(f *verifierUsers) {
			f.onGet = func() {
				h.v.revoked(verifierRevokedMsg(rec.Grant.ID))
				h.clock.add(denyLife)
			}
		})
		if _, _, err := h.v.Verify(ctx, token); !errors.Is(err, auth.ErrUnavailable) {
			t.Fatalf("Verify: %v, want auth.ErrUnavailable", err)
		}
		if n, _ := h.v.cacheLen(rec.Grant.ID); n != 0 {
			t.Fatalf("cache %d entries, want 0", n)
		}
		// The next message drops each deny time of 2 minutes or more.
		h.users.set(func(f *verifierUsers) { f.onGet = nil })
		h.v.revoked(verifierRevokedMsg(other.Grant.ID))
		h.v.mu.Lock()
		_, kept := h.v.deny[rec.Grant.ID]
		h.v.mu.Unlock()
		if kept {
			t.Fatal("the deny time of 2 minutes stays after the next message")
		}
	})

	t.Run("a broadcast drops each entry of the grant", func(t *testing.T) {
		h := newVerifierHarness(t)
		vctx, cancel := context.WithCancel(ctx)
		defer cancel()
		if err := h.v.Start(vctx, h.conn); err != nil {
			t.Fatalf("Start: %v", err)
		}
		rec := h.userGrant()
		first := h.grantWithToken(t, rec, nil)
		second, entry := h.newToken(rec)
		verifierAddEntry(t, h, rec, entry)
		other := h.userGrant()
		third := h.grantWithToken(t, other, nil)
		for _, tok := range []string{first, second, third} {
			if _, _, err := h.v.Verify(ctx, tok); err != nil {
				t.Fatalf("Verify: %v", err)
			}
		}
		if n, idx := h.v.cacheLen(rec.Grant.ID); n != 3 || idx != 2 {
			t.Fatalf("cache %d entries, %d index keys; want 3 and 2", n, idx)
		}
		if err := h.conn.Publish(bus.OAuthRevokedSubject, verifierRevokedMsg(rec.Grant.ID)); err != nil {
			t.Fatalf("publish: %v", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			n, idx := h.v.cacheLen(rec.Grant.ID)
			if n == 1 && idx == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("cache %d entries, %d index keys after the message; want 1 and 0", n, idx)
			}
			time.Sleep(10 * time.Millisecond)
		}
		for _, tok := range []string{first, second} {
			if _, _, err := h.v.Verify(ctx, tok); !errors.Is(err, errInvalid) {
				t.Fatalf("Verify after the message: %v, want errInvalid", err)
			}
		}
		if _, _, err := h.v.Verify(ctx, third); err != nil {
			t.Fatalf("Verify of another grant: %v", err)
		}
	})

	t.Run("a bad message changes nothing", func(t *testing.T) {
		h := newVerifierHarness(t)
		rec := h.userGrant()
		token := h.grantWithToken(t, rec, nil)
		if _, _, err := h.v.Verify(ctx, token); err != nil {
			t.Fatalf("Verify: %v", err)
		}
		for _, msg := range []string{`{`, `{"grantId":"x"}`, `{"grantId":"` + rec.Grant.ID + `0"}`, `{}`} {
			h.v.revoked([]byte(msg))
		}
		if n, _ := h.v.cacheLen(rec.Grant.ID); n != 1 || len(h.v.deny) != 0 {
			t.Fatalf("cache %d entries, %d deny times; want 1 and 0", n, len(h.v.deny))
		}
	})

	t.Run("at 10000 live entries a fill stores nothing", func(t *testing.T) {
		h := newVerifierHarness(t)
		rec := h.userGrant()
		token := h.grantWithToken(t, rec, nil)
		verifierFillCache(h, verifyCacheMax, 0)
		if _, cred, err := h.v.Verify(ctx, token); err != nil || cred.GrantID != rec.Grant.ID {
			t.Fatalf("Verify = %+v, %v; want the fill answer", cred, err)
		}
		if n, idx := h.v.cacheLen(rec.Grant.ID); n != verifyCacheMax || idx != 0 {
			t.Fatalf("cache %d entries, %d index keys; want %d and 0", n, idx, verifyCacheMax)
		}
		if _, ok := h.v.index[rec.Grant.ID]; ok {
			t.Fatal("the full cache added an index key")
		}
	})

	t.Run("at 10000 entries a fill drops the expired ones", func(t *testing.T) {
		h := newVerifierHarness(t)
		rec := h.userGrant()
		token := h.grantWithToken(t, rec, nil)
		verifierFillCache(h, verifyCacheMax, 3)
		if _, _, err := h.v.Verify(ctx, token); err != nil {
			t.Fatalf("Verify: %v", err)
		}
		if n, idx := h.v.cacheLen(rec.Grant.ID); n != verifyCacheMax-3+1 || idx != 1 {
			t.Fatalf("cache %d entries, %d index keys; want %d and 1", n, idx, verifyCacheMax-2)
		}
		for i := range 3 {
			if _, ok := h.v.index[fmt.Sprintf("expired-%d", i)]; ok {
				t.Fatalf("the index keeps the key of expired entry %d", i)
			}
		}
	})

	t.Run("lastUsedAt flushes once a minute", func(t *testing.T) {
		h := newVerifierHarness(t)
		rec := h.userGrant()
		token := h.grantWithToken(t, rec, nil)
		key, _ := store.GrantKey(rec.Grant.ID)
		if _, _, err := h.v.Verify(ctx, token); err != nil {
			t.Fatalf("Verify: %v", err)
		}
		h.clock.add(5 * time.Second)
		if _, _, err := h.v.Verify(ctx, token); err != nil {
			t.Fatalf("Verify: %v", err)
		}
		used := h.clock.now()

		tick := make(chan time.Time)
		vctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			h.v.run(vctx, tick)
			close(done)
		}()
		// The second send waits until the loop is back at its select, so
		// the flush of the first tick has ended.
		tick <- time.Now()
		tick <- time.Now()
		got, _, err := h.st.ReadGrant(ctx, key)
		if err != nil {
			t.Fatalf("read grant: %v", err)
		}
		if !got.LastUsedAt.Equal(used) {
			t.Fatalf("lastUsedAt %v, want %v", got.LastUsedAt, used)
		}
		_, rev1, _ := h.st.ReadGrant(ctx, key)
		tick <- time.Now()
		tick <- time.Now()
		_, rev2, _ := h.st.ReadGrant(ctx, key)
		if rev2 != rev1 {
			t.Fatalf("a tick with no answer wrote the grant: revision %d, want %d", rev2, rev1)
		}
		cancel()
		<-done
	})
}

// verifierAddEntry appends e to the stored grant rec with an update at the read
// revision, as a token commit does.
func verifierAddEntry(t *testing.T, h *verifierHarness, rec *store.GrantRecord, e store.AccessEntry) {
	t.Helper()
	ctx := context.Background()
	key, _ := store.GrantKey(rec.Grant.ID)
	cur, rev, err := h.st.ReadGrant(ctx, key)
	if err != nil {
		t.Fatalf("read grant: %v", err)
	}
	staged := *cur
	staged.AccessTokens = append(append([]store.AccessEntry{}, cur.AccessTokens...), e)
	if out, _, err := h.st.Commit(ctx, key, rev, cur, &staged, 2*time.Second); err != nil || out != store.Committed {
		t.Fatalf("commit: %v, %v", out, err)
	}
}

// verifierFillCache puts n synthetic entries into the cache of h. The first expired
// entries have ended; the others live for one hour.
func verifierFillCache(h *verifierHarness, n, expired int) {
	now := h.clock.now()
	h.v.mu.Lock()
	defer h.v.mu.Unlock()
	for i := range n {
		id := fmt.Sprintf("live-%d", i)
		deadline := now.Add(time.Hour)
		if i < expired {
			id = fmt.Sprintf("expired-%d", i)
			deadline = now
		}
		key := "key-" + id
		h.v.cache[key] = &verifiedEntry{grantID: id, grantKey: "grant." + id, deadline: deadline}
		h.v.index[id] = map[string]struct{}{key: {}}
	}
}
