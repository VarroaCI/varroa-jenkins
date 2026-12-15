package store

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// testGrants checks the grant create, the limits of a grant, the access
// entries, the scope words, the previous refresh list, and the grant keys.
func testGrants(t *testing.T) {
	ctx := context.Background()

	t.Run("create and read", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		var hooked []string
		s.Created = func(rec *GrantRecord, actor string) { hooked = append(hooked, rec.Grant.ID+"|"+actor) }
		rec := testGrant("user:alice", "1", 1)
		rec.Grant.AuthCode = "code-value-that-must-not-rest"
		rec.Grant.RefreshToken = "refresh-value-that-must-not-rest"
		tx := createTestGrant(t, s, rec)
		key, _ := GrantKey(rec.Grant.ID)
		if tx.GrantKey != key {
			t.Fatalf("tx.GrantKey = %q; want %q", tx.GrantKey, key)
		}
		if len(hooked) != 1 || hooked[0] != rec.Grant.ID+"|user:alice" {
			t.Fatalf("Created hook calls = %v; want one call for the grant", hooked)
		}
		got, rev, err := s.ReadGrant(ctx, key)
		if err != nil || rev == 0 {
			t.Fatalf("ReadGrant = %v, %d; want the grant", err, rev)
		}
		if got.Grant.AuthCode != "" || got.Grant.RefreshToken != "" || got.Grant.Store != nil {
			t.Fatalf("stored grant holds a code, a refresh token, or a request store: %+v", got.Grant)
		}
		if got.Owner != "user:alice" || got.UserUID != "1" || got.Grant.ID != rec.Grant.ID {
			t.Fatalf("stored grant = %+v; want the owner, the uid, and the ID of the create", got)
		}
	})

	t.Run("missing grant is not found", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		key, _ := GrantKey(fmt.Sprintf("%032x", 99))
		if _, _, err := s.ReadGrant(ctx, key); err != ErrNotFound {
			t.Fatalf("ReadGrant of a missing grant = %v; want ErrNotFound", err)
		}
	})

	t.Run("create needs the grants mutex and the owner hash", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		if err := s.CreateGrantHeld(ctx, &Tx{Route: "callback"}, testGrant("user:alice", "1", 1)); err == nil {
			t.Fatal("create without the grants mutex succeeded")
		}
		tx := &Tx{Route: "callback"}
		release, err := s.HoldGrants(ctx, tx)
		if err != nil {
			t.Fatalf("hold grants: %v", err)
		}
		defer release()
		rec := testGrant("user:alice", "1", 1)
		rec.Owner = "user:mallory"
		if err := s.CreateGrantHeld(ctx, tx, rec); err == nil {
			t.Fatal("create with another owner's hash succeeded")
		}
	})

	t.Run("the 51st live grant gets grant_limit", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		for n := 1; n <= ownerGrantLimit; n++ {
			createTestGrant(t, s, testGrant("user:dan", "1", n))
		}
		tx := &Tx{Route: "callback"}
		release, err := s.HoldGrants(ctx, tx)
		if err != nil {
			t.Fatalf("hold grants: %v", err)
		}
		defer release()
		if err := s.CreateGrantHeld(ctx, tx, testGrant("user:dan", "1", 51)); err != ErrGrantLimit {
			t.Fatalf("51st grant = %v; want ErrGrantLimit", err)
		}
	})

	t.Run("two goroutines stop at exactly 50", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		const attempts = 40
		results := make([][]error, 2)
		var wg sync.WaitGroup
		for g := range results {
			results[g] = make([]error, attempts)
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				for i := range attempts {
					tx := &Tx{Route: "callback"}
					release, err := s.HoldGrants(ctx, tx)
					if err != nil {
						results[g][i] = err
						continue
					}
					results[g][i] = s.CreateGrantHeld(ctx, tx, testGrant("user:erin", "1", 1000*(g+1)+i))
					release()
				}
			}(g)
		}
		wg.Wait()
		ok := 0
		for _, row := range results {
			for _, err := range row {
				switch err {
				case nil:
					ok++
				case ErrGrantLimit:
				default:
					t.Fatalf("unexpected error: %v", err)
				}
			}
		}
		if ok != ownerGrantLimit {
			t.Fatalf("grants created = %d; want %d", ok, ownerGrantLimit)
		}
	})

	t.Run("a grant above 11 KiB is refused and logged", func(t *testing.T) {
		var buf syncBuf
		s, _ := newTestStore(t, Config{Logger: newLogger(&buf)})
		rec := testGrant("user:frank", "1", 1)
		rec.Identity.Extra = map[string]string{"big": strings.Repeat("x", 12<<10)}
		tx := &Tx{Route: "callback"}
		release, err := s.HoldGrants(ctx, tx)
		if err != nil {
			t.Fatalf("hold grants: %v", err)
		}
		defer release()
		if err := s.CreateGrantHeld(ctx, tx, rec); err != ErrGrantTooLarge {
			t.Fatalf("grant above 11 KiB = %v; want ErrGrantTooLarge", err)
		}
		if !bytes.Contains([]byte(buf.String()), []byte("bucket=varroa_oauth_grants")) {
			t.Fatalf("refused grant is not logged with its bucket: %q", buf.String())
		}
	})

	t.Run("access entries keep four live entries", func(t *testing.T) {
		now := testNow()
		rec := testGrant("user:gina", "1", 1)
		rec.AccessTokens = []AccessEntry{{Hash: "expired", ExpiresAt: now.Add(-time.Second), Scope: "mcp:read"}}
		for i := 1; i <= 5; i++ {
			AddAccessEntry(rec, AccessEntry{Hash: fmt.Sprintf("h%d", i), ExpiresAt: now.Add(time.Hour), Scope: "mcp:read mcp:write"}, now)
		}
		if len(rec.AccessTokens) != accessEntryMax {
			t.Fatalf("access entries = %d; want %d", len(rec.AccessTokens), accessEntryMax)
		}
		if rec.AccessTokens[0].Hash != "h2" || rec.AccessTokens[3].Hash != "h5" {
			t.Fatalf("access entries = %v; want h2 to h5, the expired entry and h1 dropped", rec.AccessTokens)
		}
		if rec.AccessTokens[3].Scope != "mcp:read mcp:write" {
			t.Fatalf("access entry scope = %q", rec.AccessTokens[3].Scope)
		}
	})

	t.Run("scope words are canonical", func(t *testing.T) {
		got, err := canonicalScope("offline_access mcp:read mcp:read mcp:write")
		if err != nil || got != "mcp:read mcp:write offline_access" {
			t.Fatalf("canonicalScope = %q, %v; want the canonical order, each word once", got, err)
		}
		if _, err := canonicalScope("mcp:read admin"); err == nil {
			t.Fatal("canonicalScope accepted an unknown word")
		}
	})

	t.Run("previous list keeps 200 entries", func(t *testing.T) {
		now := testNow()
		list := make([]PreviousEntry, 0, previousMax)
		for i := range previousMax {
			list = append(list, PreviousEntry{Hash: bytes.Repeat([]byte{byte(i)}, 16), T: now.Add(-time.Hour)})
		}
		packed := PackPrevious(list)
		if len(packed) != 6400 {
			t.Fatalf("packed length = %d; want 6400", len(packed))
		}
		newest := PreviousEntry{Hash: bytes.Repeat([]byte{0xff}, 16), T: now}
		out, err := PushPrevious(packed, newest, now)
		if err != nil {
			t.Fatalf("push over the limit: %v", err)
		}
		got, err := UnpackPrevious(out)
		if err != nil || len(got) != previousMax {
			t.Fatalf("unpacked %d entries, %v; want %d", len(got), err, previousMax)
		}
		if !bytes.Equal(got[0].Hash, newest.Hash) || !got[0].T.Equal(now) {
			t.Fatalf("newest entry is not first: %v", got[0])
		}
	})

	t.Run("push drops no young entry", func(t *testing.T) {
		now := testNow()
		list := make([]PreviousEntry, 0, previousMax)
		for i := range previousMax {
			list = append(list, PreviousEntry{Hash: bytes.Repeat([]byte{byte(i)}, 16), T: now})
		}
		if _, err := PushPrevious(PackPrevious(list), PreviousEntry{Hash: make([]byte, 16), T: now}, now); err != ErrConflict {
			t.Fatalf("push that drops a young entry = %v; want ErrConflict", err)
		}
	})

	t.Run("previous list round trip and bad input", func(t *testing.T) {
		at := time.Unix(1_800_000_000, 5).UTC()
		list := []PreviousEntry{{Hash: bytes.Repeat([]byte{7}, 16), T: at}}
		got, err := UnpackPrevious(PackPrevious(list))
		if err != nil || len(got) != 1 || !bytes.Equal(got[0].Hash, list[0].Hash) || !got[0].T.Equal(at) {
			t.Fatalf("round trip = %v, %v; want the entry", got, err)
		}
		if _, err := UnpackPrevious("!!"); err == nil {
			t.Fatal("UnpackPrevious accepted bad base64")
		}
		if _, err := UnpackPrevious(PackPrevious(list)[:4]); err == nil {
			t.Fatal("UnpackPrevious accepted a partial entry")
		}
	})

	t.Run("grant keys and token forms", func(t *testing.T) {
		id := fmt.Sprintf("%032x", 0xabc)
		key, ok := GrantKey(id)
		if !ok || key != "grant."+id[:16]+"."+id[16:] {
			t.Fatalf("GrantKey = %q, %v", key, ok)
		}
		if _, ok := GrantKey("ABC"); ok {
			t.Fatal("GrantKey accepted a short ID")
		}
		token := "vma_" + id + "_" + strings.Repeat("A", 43)
		if got, ok := TokenGrantID("vma_", token); !ok || got != id {
			t.Fatalf("TokenGrantID = %q, %v; want the grant ID", got, ok)
		}
		if _, ok := TokenGrantID("vmr_", token); ok {
			t.Fatal("TokenGrantID accepted the wrong prefix")
		}
		if _, ok := TokenGrantID("vma_", "vma_"+id+"_short"); ok {
			t.Fatal("TokenGrantID accepted a short random part")
		}
	})
}
