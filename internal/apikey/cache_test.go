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
				c.set("p", hash, claims, "uid-u", 0)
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
	c.set("p", Hash("s3cret"), &auth.Claims{Subject: "u"}, "uid-u", 0)
	time.Sleep(5 * time.Millisecond)
	if got := c.get("p", "s3cret"); got != nil {
		t.Errorf("expected nil for expired entry, got %v", got)
	}
}

func TestCacheWrongSecretReturnsNil(t *testing.T) {
	c := newVerifiedCache(time.Minute)
	c.set("p", Hash("s3cret"), &auth.Claims{Subject: "u"}, "uid-u", 0)
	if got := c.get("p", "wrong"); got != nil {
		t.Errorf("expected nil for wrong secret, got %v", got)
	}
	if got := c.get("p", "s3cret"); got == nil {
		t.Error("expected hit for correct secret")
	}
}

func TestCacheEvictOwner(t *testing.T) {
	c := newVerifiedCache(time.Minute)
	c.set("a", Hash("s1"), &auth.Claims{Subject: "u"}, "uid-u", 0)
	c.set("b", Hash("s2"), &auth.Claims{Subject: "u"}, "uid-u", 0)
	c.set("c", Hash("s3"), &auth.Claims{Subject: "v"}, "uid-v", 0)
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
	c.set("p", Hash("s3cret"), &auth.Claims{Subject: "u"}, "uid-u", gen)
	if got := c.get("p", "s3cret"); got != nil {
		t.Fatalf("entry stored after owner eviction: %+v", got)
	}
}
