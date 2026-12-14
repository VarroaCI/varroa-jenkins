package apikey

import (
	"sync"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/auth"
)

type verifiedCache struct {
	mu   sync.RWMutex
	ttl  time.Duration
	data map[string]*cacheEntry
	// gen counts the owner evictions. A verify reads gen before it reads the
	// key, and set drops its entry when an eviction ran in between.
	gen uint64
}

type cacheEntry struct {
	// secretHash is the stored Hash of the key's secret. A cache hit must
	// re-verify the presented secret against it: the cache is keyed by the
	// public prefix, so without this check any well-formed token sharing a
	// cached prefix would authenticate while the entry is live.
	secretHash string
	claims     *auth.Claims
	// ownerUID is the UID of the User object that the verify accepted. A
	// User delete evicts each entry of that UID, also when another replica
	// deleted the key Secrets first.
	ownerUID  string
	expiresAt time.Time
}

func newVerifiedCache(ttl time.Duration) *verifiedCache {
	return &verifiedCache{
		ttl:  ttl,
		data: make(map[string]*cacheEntry),
	}
}

func (c *verifiedCache) get(prefix, secret string) *auth.Claims {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, ok := c.data[prefix]
	if !ok {
		return nil
	}
	// Treat an expired entry as a miss. We must not mutate the map here:
	// delete under the read lock would be a concurrent map write. The entry
	// is reclaimed lazily by the next set() or evict() for this prefix.
	if time.Now().After(entry.expiresAt) {
		return nil
	}
	// A wrong secret is a miss, not a rejection: the caller falls through to
	// the full verify path, which fails against the stored hash.
	if !Verify(secret, entry.secretHash) {
		return nil
	}
	return entry.claims
}

// generation answers the eviction count that a verify reads before it reads
// the key.
func (c *verifiedCache) generation() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.gen
}

// set stores a verified entry. It drops the entry when an owner eviction ran
// after gen was read, because the owner may have been deleted in between.
func (c *verifiedCache) set(prefix, secretHash string, claims *auth.Claims, ownerUID string, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if gen != c.gen {
		return
	}
	c.data[prefix] = &cacheEntry{
		secretHash: secretHash,
		claims:     claims,
		ownerUID:   ownerUID,
		expiresAt:  time.Now().Add(c.ttl),
	}
}

// evictOwner deletes every entry that a verify of the owner UID stored.
func (c *verifiedCache) evictOwner(ownerUID string) {
	if ownerUID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	for prefix, entry := range c.data {
		if entry.ownerUID == ownerUID {
			delete(c.data, prefix)
		}
	}
}

func (c *verifiedCache) evict(prefix string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.data, prefix)
}
