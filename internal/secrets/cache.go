package secrets

import (
	"context"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Cache is a Reader that keeps each answer of the next Reader for a short time.
// It stores no refusal.
type Cache struct {
	next Reader
	life time.Duration
	now  func() time.Time

	mu      sync.Mutex
	entries map[cacheKey]*cacheEntry
	// epoch counts the calls of Clear. A read that started before a Clear does
	// not store its answer.
	epoch uint64
}

// cacheKey holds the whole Subject, so two tenants never share an answer.
type cacheKey struct {
	by   Subject
	refs string
}

type cacheEntry struct {
	secrets []Secret
	end     time.Time
}

// NewCache keeps the answers of next for life.
func NewCache(next Reader, life time.Duration, now func() time.Time) *Cache {
	return &Cache{next: next, life: life, now: now, entries: map[cacheKey]*cacheEntry{}}
}

// Read answers from memory, or asks the next Reader.
func (c *Cache) Read(ctx context.Context, by Subject, refs []Ref) ([]Secret, error) {
	key := cacheKey{by: by, refs: refsKey(refs)}
	c.mu.Lock()
	if e := c.entries[key]; e != nil && c.now().Before(e.end) {
		out := cloneSecrets(e.secrets)
		c.mu.Unlock()
		return out, nil
	}
	epoch := c.epoch
	c.mu.Unlock()

	out, err := c.next.Read(ctx, by, refs)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epoch != epoch {
		return out, nil
	}
	e := &cacheEntry{secrets: cloneSecrets(out), end: c.now().Add(c.life)}
	c.entries[key] = e
	// The timer removes a value that nobody asks for again.
	time.AfterFunc(c.life, func() { c.drop(key, e) })
	return out, nil
}

// Clear removes each answer. A consumer calls it when the engine settings
// change.
func (c *Cache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epoch++
	clear(c.entries)
}

func (c *Cache) drop(key cacheKey, e *cacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries[key] == e {
		delete(c.entries, key)
	}
}

func refsKey(refs []Ref) string {
	var b strings.Builder
	for _, r := range refs {
		for _, s := range append([]string{r.Engine, r.Role, r.Path}, r.Fields...) {
			b.WriteString(strconv.Quote(s))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func cloneSecrets(in []Secret) []Secret {
	out := make([]Secret, len(in))
	for i, s := range in {
		out[i] = Secret{Fields: maps.Clone(s.Fields)}
	}
	return out
}
