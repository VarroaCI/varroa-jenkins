package cimd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// deadlineRecorder records the deadline of each request that it sends.
type deadlineRecorder struct {
	next http.RoundTripper

	mu        sync.Mutex
	deadlines []time.Time
	sent      []time.Time
}

func (d *deadlineRecorder) RoundTrip(r *http.Request) (*http.Response, error) {
	dl, _ := r.Context().Deadline()
	d.mu.Lock()
	d.deadlines = append(d.deadlines, dl)
	d.sent = append(d.sent, time.Now())
	d.mu.Unlock()
	return d.next.RoundTrip(r)
}

// cimdFetch covers the fetch and its bounds (R25).
func cimdFetch(t *testing.T) {
	ctx := context.Background()

	t.Run("a valid document", func(t *testing.T) {
		var accept, method atomic.Value
		rt := docServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			accept.Store(r.Header.Get("Accept"))
			method.Store(r.Method)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write([]byte(docBody(docURL, "")))
		}))
		f := New(nil, nil, nil, WithTransport(rt))
		info, err := f.Fetch(ctx, docURL)
		if err != nil || info.ID != docURL || info.Kind != "metadataDocument" || !info.Verified || info.IDHost != "example.com" {
			t.Fatalf("Fetch: %+v, %v", info, err)
		}
		if accept.Load() != "application/json" || method.Load() != http.MethodGet {
			t.Fatalf("request: Accept %v, method %v; want application/json and GET", accept.Load(), method.Load())
		}
	})

	t.Run("a fetch past its deadline is not cached", func(t *testing.T) {
		rt := docServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(docBody(docURL, "")))
		}))
		f := New(nil, nil, nil, WithTransport(rt))
		f.timeout = time.Nanosecond
		if _, err := f.Fetch(ctx, docURL); err == nil {
			t.Fatal("Fetch past its deadline succeeded")
		}
		if _, ok := f.cache.get(docURL, f.now()); ok {
			t.Fatal("a fetch past its deadline left a cache entry, want none")
		}
	})

	t.Run("the production transport bounds the TLS handshake", func(t *testing.T) {
		f := New(nil, nil, nil)
		tr, ok := f.client.Transport.(*http.Transport)
		if !ok || tr.TLSHandshakeTimeout != fetchTimeout {
			t.Fatalf("TLSHandshakeTimeout %v, want %v", tr.TLSHandshakeTimeout, fetchTimeout)
		}
	})

	t.Run("a URL that fails the rules makes no request", func(t *testing.T) {
		var hits atomic.Int32
		rt := docServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
		f := New(nil, nil, nil, WithTransport(rt))
		for _, u := range []string{"http://example.com/meta.json", "https://203.0.113.5/meta.json", "https://example.com/"} {
			if _, err := f.Fetch(ctx, u); err == nil {
				t.Fatalf("%s: no error", u)
			}
		}
		if hits.Load() != 0 {
			t.Fatalf("%d requests, want none", hits.Load())
		}
	})

	t.Run("the guarded transport uses no proxy and refuses a private dial", func(t *testing.T) {
		t.Setenv("HTTPS_PROXY", "http://proxy.example:3128")
		t.Setenv("HTTP_PROXY", "http://proxy.example:3128")
		f := New(nil, nil, nil)
		tr, ok := f.client.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("transport %T, want *http.Transport", f.client.Transport)
		}
		if tr.Proxy != nil || !tr.DisableKeepAlives || tr.MaxResponseHeaderBytes != maxHeaderBytes {
			t.Fatalf("transport: proxy set %v, keep-alives off %v, header limit %d", tr.Proxy != nil, tr.DisableKeepAlives, tr.MaxResponseHeaderBytes)
		}
		for _, addr := range []string{"127.0.0.1:443", "[::1]:443", "169.254.169.254:443", "10.0.0.1:443"} {
			if _, err := tr.DialContext(ctx, "tcp", addr); !errors.Is(err, errDenied) {
				t.Fatalf("dial %s: err %v, want a refusal of the guard", addr, err)
			}
		}
		if err := f.client.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
			t.Fatalf("CheckRedirect = %v, want http.ErrUseLastResponse", err)
		}
	})

	t.Run("a redirect is not followed", func(t *testing.T) {
		var target atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("/meta.json", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/other.json", http.StatusFound)
		})
		mux.HandleFunc("/other.json", func(w http.ResponseWriter, _ *http.Request) {
			target.Add(1)
			jsonDoc(docBody(docURL, ""))(w, nil)
		})
		f := New(nil, nil, nil, WithTransport(docServer(t, mux)))
		if _, err := f.Fetch(ctx, docURL); err == nil {
			t.Fatal("a 302 gave a client")
		}
		if target.Load() != 0 {
			t.Fatal("the fetch followed the redirect")
		}
	})

	t.Run("a body of exactly 16 KiB passes and one more byte fails", func(t *testing.T) {
		pad := func(n int) string {
			body := docBody(docURL, `,"pad":"`)
			return body[:len(body)-1] + strings.Repeat("x", n-len(body)-1) + `"}`
		}
		for size, ok := range map[int]bool{maxBody: true, maxBody + 1: false} {
			body := pad(size)
			if len(body) != size {
				t.Fatalf("body of %d bytes, want %d", len(body), size)
			}
			f := New(nil, nil, nil, WithTransport(docServer(t, jsonDoc(body))))
			if _, err := f.Fetch(ctx, docURL); (err == nil) != ok {
				t.Fatalf("%d bytes: err %v, want pass %v", size, err, ok)
			}
		}
	})

	t.Run("another status or content type fails", func(t *testing.T) {
		for name, h := range map[string]http.HandlerFunc{
			"404": func(w http.ResponseWriter, _ *http.Request) { http.NotFound(w, nil) },
			"500": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(docBody(docURL, "")))
			},
			"text/plain": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				_, _ = w.Write([]byte(docBody(docURL, "")))
			},
			"application/jsonp": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/jsonp")
				_, _ = w.Write([]byte(docBody(docURL, "")))
			},
			"no content type": func(w http.ResponseWriter, _ *http.Request) {
				w.Header()["Content-Type"] = nil
				_, _ = w.Write([]byte(docBody(docURL, "")))
			},
		} {
			f := New(nil, nil, nil, WithTransport(docServer(t, h)))
			if _, err := f.Fetch(ctx, docURL); err == nil {
				t.Fatalf("%s: a client, want a failure", name)
			}
		}
	})

	t.Run("a document with another client_id fails", func(t *testing.T) {
		f := New(nil, nil, nil, WithTransport(docServer(t, jsonDoc(docBody("https://example.com/other.json", "")))))
		if _, err := f.Fetch(ctx, docURL); err == nil {
			t.Fatal("a client, want a failure")
		}
	})

	t.Run("a slow answer ends at the deadline", func(t *testing.T) {
		rt := docServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"client_id":`))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		f := New(nil, nil, nil, WithTransport(rt))
		f.timeout = 300 * time.Millisecond
		start := time.Now()
		if _, err := f.Fetch(ctx, docURL); err == nil {
			t.Fatal("a slow body gave a client")
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Fatalf("the fetch took %v, want about 300ms", d)
		}
	})

	t.Run("the slot wait and the fetch share one deadline", func(t *testing.T) {
		rec := &deadlineRecorder{next: docServer(t, jsonDoc(docBody(docURL, "")))}
		f := New(nil, nil, nil, WithTransport(rec))
		f.timeout = 2 * time.Second
		for range maxRunning {
			f.slots <- struct{}{}
		}
		start := time.Now()
		done := make(chan error, 1)
		go func() {
			_, err := f.Fetch(ctx, docURL)
			done <- err
		}()
		time.Sleep(300 * time.Millisecond)
		<-f.slots
		if err := <-done; err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		rec.mu.Lock()
		defer rec.mu.Unlock()
		if len(rec.deadlines) != 1 {
			t.Fatalf("%d requests, want 1", len(rec.deadlines))
		}
		if wait := rec.sent[0].Sub(start); wait < 250*time.Millisecond {
			t.Fatalf("the request left %v after the start, want after the slot wait", wait)
		}
		if got := rec.deadlines[0].Sub(start); got > f.timeout+100*time.Millisecond {
			t.Fatalf("the deadline is %v after the start, want at most %v: the slot wait counts", got, f.timeout)
		}
	})

	t.Run("two concurrent lookups of one URL make one fetch", func(t *testing.T) {
		var hits atomic.Int32
		gate := make(chan struct{})
		rt := docServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			<-gate
			jsonDoc(docBody(docURL, ""))(w, nil)
		}))
		f := New(nil, nil, nil, WithTransport(rt))
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := f.Fetch(ctx, docURL)
				errs <- err
			}()
		}
		for hits.Load() == 0 {
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)
		close(gate)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
		}
		if hits.Load() != 1 {
			t.Fatalf("%d fetches, want 1", hits.Load())
		}
	})

	t.Run("8 running and 32 waiting give ErrFetchBusy to the 41st lookup", func(t *testing.T) {
		var inHandler atomic.Int32
		gate := make(chan struct{})
		rt := docServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			inHandler.Add(1)
			<-gate
			jsonDoc(docBody("https://example.com"+r.URL.Path, ""))(w, nil)
		}))
		f := New(nil, nil, nil, WithTransport(rt))
		f.timeout = 30 * time.Second
		var wg sync.WaitGroup
		errs := make(chan error, maxRunning+maxWaiting)
		lookup := func(i int) {
			defer wg.Done()
			_, err := f.Fetch(ctx, fmt.Sprintf("https://example.com/c%d.json", i))
			errs <- err
		}
		for i := range maxRunning {
			wg.Add(1)
			go lookup(i)
		}
		waitFor(t, func() bool { return inHandler.Load() == maxRunning })
		for i := range maxWaiting {
			wg.Add(1)
			go lookup(maxRunning + i)
		}
		waitFor(t, func() bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.waiting == maxWaiting
		})
		start := time.Now()
		_, err := f.Fetch(ctx, "https://example.com/c40.json")
		if !errors.Is(err, store.ErrFetchBusy) {
			t.Fatalf("the 41st lookup: %v, want store.ErrFetchBusy", err)
		}
		if time.Since(start) > time.Second {
			t.Fatal("the 41st lookup waited, want an answer at once")
		}
		close(gate)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("a lookup within the limits failed: %v", err)
			}
		}
	})
}

// rateServer answers a valid document for each path and counts the
// requests. A request for /gate.json waits until gate closes.
func rateServer(t *testing.T, hits *atomic.Int32, entered chan<- struct{}, gate <-chan struct{}) http.RoundTripper {
	t.Helper()
	return docServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/gate.json" {
			entered <- struct{}{}
			<-gate
		}
		jsonDoc(docBody("https://example.com"+r.URL.Path, ""))(w, r)
	}))
}

// newURLs fetches n new URLs from start and fails the test for an error.
func newURLs(t *testing.T, f *Fetcher, start, n int) {
	t.Helper()
	for i := start; i < start+n; i++ {
		if _, err := f.Fetch(context.Background(), fmt.Sprintf("https://example.com/n%d.json", i)); err != nil {
			t.Fatalf("new URL %d: %v", i, err)
		}
	}
}

// cimdFetchRate covers the limit of 60 new fetches a minute (R25).
func cimdFetchRate(t *testing.T) {
	ctx := context.Background()

	t.Run("the 61st new URL in one minute makes no request and gives ErrFetchBusy", func(t *testing.T) {
		var hits atomic.Int32
		f := New(nil, nil, nil, WithTransport(rateServer(t, &hits, nil, nil)))
		clock := newTestClock()
		f.now = clock.now
		newURLs(t, f, 0, fetchesPerMinute)
		const next = "https://example.com/n60.json"
		if _, err := f.Fetch(ctx, next); !errors.Is(err, store.ErrFetchBusy) {
			t.Fatalf("the 61st new URL: %v, want store.ErrFetchBusy", err)
		}
		if hits.Load() != fetchesPerMinute {
			t.Fatalf("%d requests, want %d", hits.Load(), fetchesPerMinute)
		}
		if _, ok := f.cache.get(next, clock.now()); ok {
			t.Fatal("the refused lookup left a cache entry")
		}
	})

	t.Run("the fetch rate refills one token a second", func(t *testing.T) {
		var hits atomic.Int32
		f := New(nil, nil, nil, WithTransport(rateServer(t, &hits, nil, nil)))
		clock := newTestClock()
		f.now = clock.now
		newURLs(t, f, 0, fetchesPerMinute)
		clock.advance(time.Second)
		newURLs(t, f, fetchesPerMinute, 1)
		if _, err := f.Fetch(ctx, "https://example.com/next.json"); !errors.Is(err, store.ErrFetchBusy) {
			t.Fatalf("a second new URL after one second: %v, want store.ErrFetchBusy", err)
		}
		clock.advance(time.Minute)
		newURLs(t, f, 1000, fetchesPerMinute)
		if hits.Load() != 2*fetchesPerMinute+1 {
			t.Fatalf("%d requests, want %d", hits.Load(), 2*fetchesPerMinute+1)
		}
	})

	t.Run("a cache hit, a joined lookup, and a URL that fails the rules take no token", func(t *testing.T) {
		var hits atomic.Int32
		entered := make(chan struct{}, 1)
		gate := make(chan struct{})
		f := New(nil, nil, nil, WithTransport(rateServer(t, &hits, entered, gate)))
		clock := newTestClock()
		f.now = clock.now
		newURLs(t, f, 0, fetchesPerMinute-2)
		for i := range 10 {
			if _, err := f.Fetch(ctx, fmt.Sprintf("http://example.com/bad%d.json", i)); err == nil || errors.Is(err, store.ErrFetchBusy) {
				t.Fatalf("a URL that fails the rules: %v", err)
			}
		}
		for i := range 5 {
			if _, err := f.Fetch(ctx, fmt.Sprintf("https://example.com/n%d.json", i)); err != nil {
				t.Fatalf("a cache hit: %v", err)
			}
		}
		const gated = "https://example.com/gate.json"
		errs := make(chan error, 2)
		go func() {
			_, err := f.Fetch(ctx, gated)
			errs <- err
		}()
		<-entered
		go func() {
			_, err := f.Fetch(ctx, gated)
			errs <- err
		}()
		time.Sleep(50 * time.Millisecond)
		close(gate)
		for range 2 {
			if err := <-errs; err != nil {
				t.Fatalf("a lookup of the running flight: %v", err)
			}
		}
		if hits.Load() != fetchesPerMinute-1 {
			t.Fatalf("%d requests, want %d", hits.Load(), fetchesPerMinute-1)
		}
		newURLs(t, f, 100, 1)
		if _, err := f.Fetch(ctx, "https://example.com/last.json"); !errors.Is(err, store.ErrFetchBusy) {
			t.Fatalf("the 61st token: %v, want store.ErrFetchBusy", err)
		}
	})
}

// waitFor polls cond for at most 10 seconds.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatal("the condition did not hold in 10 seconds")
}
