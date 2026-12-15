package cimd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// testClock is a clock that a test moves.
type testClock struct{ t atomic.Pointer[time.Time] }

func newTestClock() *testClock {
	c := &testClock{}
	c.set(time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC))
	return c
}

func (c *testClock) now() time.Time          { return *c.t.Load() }
func (c *testClock) set(t time.Time)         { c.t.Store(&t) }
func (c *testClock) advance(d time.Duration) { c.set(c.now().Add(d)) }

// cimdCache covers the document cache (R25).
func cimdCache(t *testing.T) {
	ctx := context.Background()

	t.Run("max-age=10 gives no fetch at 4 minutes and a fetch at 6 minutes", func(t *testing.T) {
		var hits atomic.Int32
		rt := docServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.Header().Set("Cache-Control", "max-age=10")
			jsonDoc(docBody(docURL, ""))(w, nil)
		}))
		f := New(nil, nil, nil, WithTransport(rt))
		clock := newTestClock()
		f.now = clock.now
		for _, step := range []struct {
			after time.Duration
			hits  int32
		}{{0, 1}, {4 * time.Minute, 1}, {2 * time.Minute, 2}} {
			clock.advance(step.after)
			if _, err := f.Fetch(ctx, docURL); err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			if hits.Load() != step.hits {
				t.Fatalf("after %v more: %d fetches, want %d", step.after, hits.Load(), step.hits)
			}
		}
	})

	t.Run("a failure is cached for 60 seconds", func(t *testing.T) {
		var hits atomic.Int32
		rt := docServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			http.NotFound(w, nil)
		}))
		f := New(nil, nil, nil, WithTransport(rt))
		clock := newTestClock()
		f.now = clock.now
		_, first := f.Fetch(ctx, docURL)
		if first == nil {
			t.Fatal("a 404 gave a client")
		}
		clock.advance(59 * time.Second)
		if _, err := f.Fetch(ctx, docURL); err == nil || err.Error() != first.Error() || hits.Load() != 1 {
			t.Fatalf("at 59 s: err %v, %d fetches; want the same failure and 1 fetch", err, hits.Load())
		}
		clock.advance(2 * time.Second)
		if _, err := f.Fetch(ctx, docURL); err == nil || hits.Load() != 2 {
			t.Fatalf("at 61 s: err %v, %d fetches; want a new fetch", err, hits.Load())
		}
	})

	t.Run("the LRU drops the least recently used entry at 1001", func(t *testing.T) {
		c := newCache(maxDocuments)
		now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
		info := &store.ClientInfo{ID: "x"}
		for i := range maxDocuments {
			c.put(fmt.Sprint(i), info, nil, now.Add(time.Hour))
		}
		if _, ok := c.get("0", now); !ok {
			t.Fatal("entry 0 is missing")
		}
		c.put("new", info, nil, now.Add(time.Hour))
		if _, ok := c.get("1", now); ok {
			t.Fatal("entry 1, the least recently used, is still there")
		}
		for _, k := range []string{"0", "2", "999", "new"} {
			if _, ok := c.get(k, now); !ok {
				t.Fatalf("entry %s is missing", k)
			}
		}
		if c.order.Len() != maxDocuments || len(c.items) != maxDocuments {
			t.Fatalf("%d entries, want %d", c.order.Len(), maxDocuments)
		}
	})

	t.Run("an expired entry gives no hit", func(t *testing.T) {
		c := newCache(2)
		now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
		c.put("a", &store.ClientInfo{ID: "a"}, nil, now.Add(time.Minute))
		if _, ok := c.get("a", now.Add(time.Minute)); ok {
			t.Fatal("an entry at its expiry gave a hit")
		}
		if len(c.items) != 0 {
			t.Fatal("the expired entry stayed")
		}
	})

	t.Run("a busy refusal leaves no entry", func(t *testing.T) {
		f := New(nil, nil, nil, WithTransport(docServer(t, jsonDoc(docBody(docURL, "")))))
		for range maxRunning {
			f.slots <- struct{}{}
		}
		f.waiting = maxWaiting
		if _, err := f.Fetch(ctx, docURL); !errors.Is(err, store.ErrFetchBusy) {
			t.Fatalf("Fetch: %v, want store.ErrFetchBusy", err)
		}
		if _, ok := f.cache.get(docURL, f.now()); ok {
			t.Fatal("the busy refusal left a cache entry")
		}
		f.waiting = 0
		for range maxRunning {
			<-f.slots
		}
		if _, err := f.Fetch(ctx, docURL); err != nil {
			t.Fatalf("Fetch after the load: %v", err)
		}
	})

	t.Run("a slot wait that reaches the deadline fails and leaves no entry", func(t *testing.T) {
		var hits atomic.Int32
		rt := docServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			jsonDoc(docBody(docURL, ""))(w, nil)
		}))
		f := New(nil, nil, nil, WithTransport(rt))
		f.timeout = 100 * time.Millisecond
		for range maxRunning {
			f.slots <- struct{}{}
		}
		_, err := f.Fetch(ctx, docURL)
		if err == nil || errors.Is(err, store.ErrFetchBusy) || hits.Load() != 0 {
			t.Fatalf("Fetch: %v, %d requests; want a failure with no request", err, hits.Load())
		}
		if _, ok := f.cache.get(docURL, f.now()); ok {
			t.Fatal("a slot wait with no fetch left a cache entry")
		}
		for range maxRunning {
			<-f.slots
		}
	})

	t.Run("each answer is a new copy", func(t *testing.T) {
		f := New(nil, nil, nil, WithTransport(docServer(t, jsonDoc(docBody(docURL, "")))))
		a, err := f.Fetch(ctx, docURL)
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		a.RedirectURIs[0] = "https://evil.example/cb"
		a.GrantTypes[0] = "refresh_token"
		b, err := f.Fetch(ctx, docURL)
		if err != nil || b.RedirectURIs[0] != "http://127.0.0.1/cb" || b.GrantTypes[0] != "authorization_code" {
			t.Fatalf("the cached client changed: %+v, %v", b, err)
		}
	})

	t.Run("the cache life of each header", func(t *testing.T) {
		for header, want := range map[string]time.Duration{
			"":                        time.Hour,
			"public":                  time.Hour,
			"max-age=10":              5 * time.Minute,
			"max-age=600":             10 * time.Minute,
			"public, max-age=3600":    time.Hour,
			`max-age="900"`:           15 * time.Minute,
			"max-age=999999":          24 * time.Hour,
			"max-age=-1":              5 * time.Minute,
			"max-age=x":               time.Hour,
			"no-store":                5 * time.Minute,
			"no-cache":                5 * time.Minute,
			`no-cache="set-cookie"`:   5 * time.Minute,
			"max-age=86400, no-store": 5 * time.Minute,
			"MAX-AGE=7200":            2 * time.Hour,
		} {
			h := http.Header{}
			if header != "" {
				h.Set("Cache-Control", header)
			}
			if got := cacheLife(h); got != want {
				t.Errorf("%q: life %v, want %v", header, got, want)
			}
		}
	})
}
