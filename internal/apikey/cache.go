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
	// gen counts the evictions. A verify reads gen before it reads the key, and
	// set drops its entry when an eviction ran in between.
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

// peek answers the claims of a live entry for prefix. It proves no secret,
// so only a check of a key that a verify accepted calls it.
func (c *verifiedCache) peek(prefix string) *auth.Claims {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, ok := c.data[prefix]
	if !ok || time.Now().After(entry.expiresAt) {
		return nil
	}
	return entry.claims
}

// set stores a verified entry. It drops the entry when an eviction ran after
// gen was read, because the key or its owner may have changed in between. A
// non-zero keyExpires that comes before the end of the cache life ends the
// entry at that time.
func (c *verifiedCache) set(prefix, secretHash string, claims *auth.Claims, ownerUID string, gen uint64, keyExpires time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if gen != c.gen {
		return
	}
	expiresAt := time.Now().Add(c.ttl)
	if !keyExpires.IsZero() && keyExpires.Before(expiresAt) {
		expiresAt = keyExpires
	}
	c.data[prefix] = &cacheEntry{
		secretHash: secretHash,
		claims:     claims,
		ownerUID:   ownerUID,
		expiresAt:  expiresAt,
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
	c.gen++
	delete(c.data, prefix)
}
