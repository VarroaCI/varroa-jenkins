package apikey

import (
	"sync"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// TestCacheConcurrentExpiry exercises concurrent get/set on expiring entries.
// Run with -race: a mutation under the read lock (e.g. delete on expiry) is a
// concurrent map write and fails here.
func TestCacheConcurrentExpiry(t *testing.T) {
	c := newVerifiedCache(time.Millisecond)
	claims := &auth.Claims{Subject: "u"}
	hash := Hash("s3cret")

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				c.set("p", hash, claims, "uid-u", 0, time.Time{})
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = c.get("p", "s3cret")
			}
		}()
	}
	wg.Wait()
}

func TestCacheExpiredReturnsNil(t *testing.T) {
	c := newVerifiedCache(time.Millisecond)
	c.set("p", Hash("s3cret"), &auth.Claims{Subject: "u"}, "uid-u", 0, time.Time{})
	time.Sleep(5 * time.Millisecond)
	if got := c.get("p", "s3cret"); got != nil {
		t.Errorf("expected nil for expired entry, got %v", got)
	}
}

func TestCacheWrongSecretReturnsNil(t *testing.T) {
	c := newVerifiedCache(time.Minute)
	c.set("p", Hash("s3cret"), &auth.Claims{Subject: "u"}, "uid-u", 0, time.Time{})
	if got := c.get("p", "wrong"); got != nil {
		t.Errorf("expected nil for wrong secret, got %v", got)
	}
	if got := c.get("p", "s3cret"); got == nil {
		t.Error("expected hit for correct secret")
	}
}

func TestCacheEvictOwner(t *testing.T) {
	c := newVerifiedCache(time.Minute)
	c.set("a", Hash("s1"), &auth.Claims{Subject: "u"}, "uid-u", 0, time.Time{})
	c.set("b", Hash("s2"), &auth.Claims{Subject: "u"}, "uid-u", 0, time.Time{})
	c.set("c", Hash("s3"), &auth.Claims{Subject: "v"}, "uid-v", 0, time.Time{})
	c.evictOwner("")
	c.evictOwner("uid-u")
	if c.get("a", "s1") != nil || c.get("b", "s2") != nil {
		t.Error("an entry of the evicted owner survived")
	}
	if c.get("c", "s3") == nil {
		t.Error("the entry of another owner was evicted")
	}
}

// TestCacheSetDropsEntryAfterOwnerEviction covers a verify that reads the
// owner before a User delete and stores its entry after the eviction.
func TestCacheSetDropsEntryAfterOwnerEviction(t *testing.T) {
	c := newVerifiedCache(time.Minute)
	gen := c.generation()
	c.evictOwner("uid-u")
	c.set("p", Hash("s3cret"), &auth.Claims{Subject: "u"}, "uid-u", gen, time.Time{})
	if got := c.get("p", "s3cret"); got != nil {
		t.Fatalf("entry stored after owner eviction: %+v", got)
	}
}

// TestCacheEntryEndsAtKeyExpiry proves an entry ends at the key expiry when
// that time is earlier than the cache life.
func TestCacheEntryEndsAtKeyExpiry(t *testing.T) {
	c := newVerifiedCache(time.Minute)
	claims := &auth.Claims{Subject: "u"}

	c.set("past", Hash("s1"), claims, "uid-u", c.generation(), time.Now().Add(-time.Second))
	if got := c.get("past", "s1"); got != nil {
		t.Errorf("get after the key expiry = %v, want nil", got)
	}
	if got := c.peek("past"); got != nil {
		t.Errorf("peek after the key expiry = %v, want nil", got)
	}

	c.set("ahead", Hash("s2"), claims, "uid-u", c.generation(), time.Now().Add(time.Hour))
	if got := c.get("ahead", "s2"); got == nil {
		t.Error("get before the key expiry missed, want a hit")
	}
}

// TestCacheSetDropsEntryAfterPrefixEviction covers a verify that reads the key
// before its revoke and stores its entry after the eviction.
func TestCacheSetDropsEntryAfterPrefixEviction(t *testing.T) {
	c := newVerifiedCache(time.Minute)
	gen := c.generation()
	c.evict("p")
	c.set("p", Hash("s3cret"), &auth.Claims{Subject: "u"}, "uid-u", gen, time.Time{})
	if got := c.peek("p"); got != nil {
		t.Fatalf("entry stored after prefix eviction: %+v", got)
	}
}

// TestCachePeekSkipsSecret proves peek answers the claims of a set prefix and
// nothing for another prefix.
func TestCachePeekSkipsSecret(t *testing.T) {
	c := newVerifiedCache(time.Minute)
	want := &auth.Claims{Subject: "u"}
	c.set("p", Hash("s3cret"), want, "uid-u", c.generation(), time.Time{})
	if got := c.peek("p"); got != want {
		t.Errorf("peek(p) = %v, want the stored claims", got)
	}
	if got := c.peek("other"); got != nil {
		t.Errorf("peek(other) = %v, want nil", got)
	}
}
