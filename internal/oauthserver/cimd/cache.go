package cimd

import (
	"container/list"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// The cache lives of D14.
const (
	minLife     = 5 * time.Minute
	maxLife     = 24 * time.Hour
	defaultLife = time.Hour
	failureLife = 60 * time.Second
)

// entry is one cached answer: a client, or the error of a failed fetch.
type entry struct {
	key     string
	info    *store.ClientInfo
	err     error
	expires time.Time
}

// answer gives a copy of the cached client, or the cached error.
func (e entry) answer() (*store.ClientInfo, error) {
	if e.err != nil {
		return nil, e.err
	}
	return cloneInfo(e.info), nil
}

// cache is the document cache of one replica: an LRU of max entries under
// one mutex. A failed fetch is an entry too. A refusal for load is never an
// entry, because no fetch ran.
type cache struct {
	mu    sync.Mutex
	max   int
	order *list.List
	items map[string]*list.Element
}

func newCache(maxEntries int) *cache {
	return &cache{max: maxEntries, order: list.New(), items: map[string]*list.Element{}}
}

// get gives the live entry of key and marks it as the most recently used.
// An expired entry is removed and gives no hit.
func (c *cache) get(key string, now time.Time) (entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return entry{}, false
	}
	e := el.Value.(entry)
	if !now.Before(e.expires) {
		c.order.Remove(el)
		delete(c.items, key)
		return entry{}, false
	}
	c.order.MoveToFront(el)
	return e, true
}

// put stores the answer of key until expires. At max entries it drops the
// least recently used entry first.
func (c *cache) put(key string, info *store.ClientInfo, err error, expires time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := entry{key: key, err: err, expires: expires}
	if info != nil {
		e.info = cloneInfo(info)
	}
	if el, ok := c.items[key]; ok {
		el.Value = e
		c.order.MoveToFront(el)
		return
	}
	c.items[key] = c.order.PushFront(e)
	for c.order.Len() > c.max {
		last := c.order.Back()
		c.order.Remove(last)
		delete(c.items, last.Value.(entry).key)
	}
}

// cacheLife gives the life of a document from its Cache-Control header:
// no-store or no-cache gives 5 minutes; max-age is clamped to 5 minutes
// through 24 hours, so a negative value gives 5 minutes; a header with
// neither, and no header, give 1 hour.
func cacheLife(h http.Header) time.Duration {
	maxAge, found := 0, false
	for _, v := range h.Values("Cache-Control") {
		for _, d := range strings.Split(v, ",") {
			d = strings.ToLower(strings.TrimSpace(d))
			switch {
			case d == "no-store", d == "no-cache", strings.HasPrefix(d, "no-cache="):
				return minLife
			case strings.HasPrefix(d, "max-age="):
				if n, err := strconv.Atoi(strings.Trim(strings.TrimPrefix(d, "max-age="), `"`)); err == nil {
					maxAge, found = n, true
				}
			}
		}
	}
	switch {
	case !found:
		return defaultLife
	case maxAge > int(maxLife/time.Second):
		return maxLife
	}
	return max(time.Duration(maxAge)*time.Second, minLife)
}
