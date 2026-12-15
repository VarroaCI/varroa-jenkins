package oauthserver

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// parallelRegistrations sends n valid registrations at the same moment, one
// to each handler in turn, and counts the answers by status.
func parallelRegistrations(hs []http.Handler, n int) map[int]int {
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		got = map[int]int{}
	)
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func(h http.Handler) {
			defer wg.Done()
			<-start
			rec := postRegistration(h, validRegistration, nil)
			mu.Lock()
			got[rec.Code]++
			mu.Unlock()
		}(hs[i%len(hs)])
	}
	close(start)
	wg.Wait()
	return got
}

// dcrApprovedCode runs a sign-in of the client id through the flow f: the
// authorize route, an approval by alice, and the callback. It checks that
// the request snapshot names an unverified dynamic client, and gives the
// code of the redirect.
func dcrApprovedCode(t *testing.T, f *flow, st *store.Store, id string) string {
	t.Helper()
	q := validAuthorizeQuery()
	q.Set("client_id", id)
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/oauth/authorize?"+q.Encode(), nil))
	reqID := requestIDOf(t, rec)
	if v := requestView(t, st, reqID); v.Client.Kind != "dynamic" || v.Client.Verified {
		t.Fatalf("snapshot kind %q, verified %v; want an unverified dynamic client", v.Client.Kind, v.Client.Verified)
	}
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == bindingCookiePrefix+reqID {
			cookie = c
		}
	}
	f.decide(reqID, "approved", "approved", aliceDecider())
	answer := f.callback(reqID, cookie, "alice-token")
	loc, err := url.Parse(answer.Header().Get("Location"))
	if answer.Code != http.StatusSeeOther || err != nil || loc.Query().Get("code") == "" {
		t.Fatalf("callback: code %d, Location %q; want 303 with a code", answer.Code, answer.Header().Get("Location"))
	}
	return loc.Query().Get("code")
}

// dcrLimits covers the rate limit, the pending cap, the wiring, and the
// move at the first grant (R21, R22, R3).
func dcrLimits(t *testing.T) {
	ctx := context.Background()
	const rateBody = `{"error":"temporarily_unavailable","error_description":"registration rate limit"}`
	const capacityBody = `{"error":"temporarily_unavailable","error_description":"registration capacity reached"}`

	t.Run("the request after the burst gets 429", func(t *testing.T) {
		st, conn := newTestStoreConn(t, store.Config{})
		_, mux := dcrServer(t, dcrConfig(3), st)
		for range 3 {
			if rec := postRegistration(mux, `{}`, nil); rec.Code != http.StatusBadRequest {
				t.Fatalf("code %d, want 400: a refused body uses a token too", rec.Code)
			}
		}
		rec := postRegistration(mux, validRegistration, nil)
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "2" || rec.Body.String() != rateBody {
			t.Fatalf("code %d, Retry-After %q, body %s; want 429, 2, %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String(), rateBody)
		}
		if rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("headers %v", rec.Header())
		}
		if n := len(pendingValues(t, conn)); n != 0 {
			t.Fatalf("a limited registration stored %d records", n)
		}
	})

	t.Run("the burst holds under parallel requests", func(t *testing.T) {
		st, conn := newTestStoreConn(t, store.Config{})
		_, mux := dcrServer(t, dcrConfig(5), st)
		got := parallelRegistrations([]http.Handler{mux}, 20)
		if got[http.StatusCreated] != 5 || got[http.StatusTooManyRequests] != 15 {
			t.Fatalf("answers %v; want 5 × 201 and 15 × 429", got)
		}
		if n := len(pendingValues(t, conn)); n != 5 {
			t.Fatalf("pending records %d, want 5", n)
		}
	})

	t.Run("the bucket refills at perMinute a minute", func(t *testing.T) {
		s, mux := dcrServer(t, dcrConfig(3), newTestStore(t, store.Config{}))
		for range 3 {
			registrationAnswer(t, postRegistration(mux, validRegistration, nil))
		}
		if rec := postRegistration(mux, validRegistration, nil); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("code %d, want 429", rec.Code)
		}
		s.now = func() time.Time { return testClock().Add(20 * time.Second) }
		registrationAnswer(t, postRegistration(mux, validRegistration, nil))
		if rec := postRegistration(mux, validRegistration, nil); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("code %d after one refill, want 429", rec.Code)
		}
	})

	t.Run("maxPending answers 503", func(t *testing.T) {
		_, mux := dcrServer(t, dcrConfig(30), newTestStore(t, store.Config{MaxPending: 2}))
		for range 2 {
			registrationAnswer(t, postRegistration(mux, validRegistration, nil))
		}
		rec := postRegistration(mux, validRegistration, nil)
		if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != capacityBody {
			t.Fatalf("code %d, body %s; want 503 %s", rec.Code, rec.Body.String(), capacityBody)
		}
	})

	t.Run("maxPending holds under parallel requests on one replica", func(t *testing.T) {
		st, conn := newTestStoreConn(t, store.Config{MaxPending: 3})
		_, mux := dcrServer(t, dcrConfig(60), st)
		got := parallelRegistrations([]http.Handler{mux}, 12)
		if got[http.StatusCreated] != 3 || got[http.StatusServiceUnavailable] != 9 {
			t.Fatalf("answers %v; want 3 × 201 and 9 × 503", got)
		}
		if n := len(pendingValues(t, conn)); n != 3 {
			t.Fatalf("pending records %d, want 3", n)
		}
	})

	t.Run("maxPending passes by at most R minus 1 on two replicas", func(t *testing.T) {
		stores := newTestStores(t, store.Config{MaxPending: 3}, 2)
		_, a := dcrServer(t, dcrConfig(60), stores[0])
		_, b := dcrServer(t, dcrConfig(60), stores[1])
		got := parallelRegistrations([]http.Handler{a, b}, 12)
		if n := got[http.StatusCreated]; n < 3 || n > 4 || n+got[http.StatusServiceUnavailable] != 12 {
			t.Fatalf("answers %v; want 3 or 4 × 201 and 503 for the rest", got)
		}
	})

	t.Run("the pending admission count answers 503", func(t *testing.T) {
		_, mux := dcrServer(t, dcrConfig(30), newTestStore(t, store.Config{Counts: store.Counts{Pending: 2}}))
		for range 2 {
			registrationAnswer(t, postRegistration(mux, validRegistration, nil))
		}
		rec := postRegistration(mux, validRegistration, nil)
		if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != capacityBody {
			t.Fatalf("code %d, body %s; want 503 %s", rec.Code, rec.Body.String(), capacityBody)
		}
	})

	t.Run("a store fault answers 503 with no description", func(t *testing.T) {
		st, conn := newTestStoreConn(t, store.Config{})
		_, mux := dcrServer(t, dcrConfig(30), st)
		conn.Close()
		rec := postRegistration(mux, validRegistration, nil)
		if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != `{"error":"temporarily_unavailable"}` {
			t.Fatalf("code %d, body %s; want 503 temporarily_unavailable", rec.Code, rec.Body.String())
		}
	})

	t.Run("the first grant moves the client to the active bucket", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		_, mux := dcrServer(t, dcrConfig(30), st)
		id := registrationAnswer(t, postRegistration(mux, validRegistration, nil))["client_id"].(string)
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		if code := dcrApprovedCode(t, f, st, id); code == "" {
			t.Fatal("no code")
		}
		rec, pending, err := st.Client(ctx, id)
		if err != nil || pending || rec.ClientName != "Tool" {
			t.Fatalf("after the grant: pending %v, err %v, record %+v; want the active record", pending, err, rec)
		}
	})

	t.Run("only a client that declares refresh_token gets a refresh token", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		_, mux := dcrServer(t, dcrConfig(30), st)
		f := newFlow(t, st, auth.AuthModeLocal, flowTokens())
		for body, wantRefresh := range map[string]bool{
			validRegistration: true,
			`{"client_name":"Tool","redirect_uris":["http://127.0.0.1/cb"]}`: false,
		} {
			id := registrationAnswer(t, postRegistration(mux, body, nil))["client_id"].(string)
			code := dcrApprovedCode(t, f, st, id)
			form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {id},
				"redirect_uri": {"http://127.0.0.1:5/cb"}, "code_verifier": {"dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"}}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/token", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			f.h.ServeHTTP(rec, req)
			var got map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK || got["access_token"] == nil {
				t.Fatalf("%s: token answer %d %s", body, rec.Code, rec.Body.String())
			}
			if _, ok := got["refresh_token"]; ok != wantRefresh {
				t.Fatalf("%s: refresh token present %v, want %v", body, ok, wantRefresh)
			}
		}
	})

	t.Run("the RFC 7592 routes answer 404", func(t *testing.T) {
		_, mux := dcrServer(t, dcrConfig(30), newTestStore(t, store.Config{}))
		id := registrationAnswer(t, postRegistration(mux, validRegistration, nil))["client_id"].(string)
		for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodDelete, http.MethodPost} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(m, "/api/v1/oauth/register/"+id, strings.NewReader(validRegistration)))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("%s /register/%s: code %d, want 404", m, id, rec.Code)
			}
		}
	})

	t.Run("DCR off: the route answers 404 and the document names no route", func(t *testing.T) {
		st, conn := newTestStoreConn(t, store.Config{})
		cfg := testConfig()
		cfg.DCRRate = 30
		s, mux := dcrServer(t, cfg, st)
		if s.registrar != nil {
			t.Fatal("a registrar exists while DCR is off")
		}
		rec := postRegistration(mux, validRegistration, nil)
		if rec.Code != http.StatusNotFound || rec.Body.String() != `{"error":"not found"}` {
			t.Fatalf("code %d, body %s; want 404 not found", rec.Code, rec.Body.String())
		}
		if n := len(pendingValues(t, conn)); n != 0 {
			t.Fatalf("pending records %d, want 0", n)
		}
		doc := httptest.NewRecorder()
		mux.ServeHTTP(doc, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
		if doc.Code != http.StatusOK || strings.Contains(doc.Body.String(), "registration_endpoint") {
			t.Fatalf("document %d %s; want no registration_endpoint", doc.Code, doc.Body.String())
		}
	})

	t.Run("DCR on: the route answers 201 and the document names it", func(t *testing.T) {
		_, mux := dcrServer(t, dcrConfig(30), newTestStore(t, store.Config{}))
		registrationAnswer(t, postRegistration(mux, validRegistration, nil))
		doc := httptest.NewRecorder()
		mux.ServeHTTP(doc, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
		const want = `"token_endpoint":"https://app.example.com/api/v1/oauth/token","registration_endpoint":"https://app.example.com/api/v1/oauth/register","revocation_endpoint"`
		if doc.Code != http.StatusOK || !strings.Contains(doc.Body.String(), want) {
			t.Fatalf("document %d %s; want %s", doc.Code, doc.Body.String(), want)
		}
	})

	t.Run("a JSON registration from a listed origin after its preflight", func(t *testing.T) {
		cfg := dcrConfig(30)
		cfg.AllowedOrigins = []string{"https://tool.example"}
		_, mux := dcrServer(t, cfg, newTestStore(t, store.Config{}))
		for _, origin := range []string{"https://tool.example", "https://app.example.com"} {
			pre := httptest.NewRequest(http.MethodOptions, "/api/v1/oauth/register", nil)
			pre.Header.Set("Origin", origin)
			pre.Header.Set("Access-Control-Request-Method", http.MethodPost)
			pre.Header.Set("Access-Control-Request-Headers", "content-type")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, pre)
			if rec.Code != http.StatusNoContent || rec.Header().Get("Access-Control-Allow-Origin") != origin {
				t.Fatalf("%s preflight: code %d, headers %v; want 204 with the origin", origin, rec.Code, rec.Header())
			}
			post := postRegistration(mux, validRegistration, func(r *http.Request) { r.Header.Set("Origin", origin) })
			registrationAnswer(t, post)
			if post.Header().Get("Access-Control-Allow-Origin") != origin || post.Header().Get("Access-Control-Allow-Credentials") != "" {
				t.Fatalf("%s: CORS headers %v; want the origin and no credentials", origin, post.Header())
			}
		}
	})

	t.Run("DCR on with no rate stops the start", func(t *testing.T) {
		cfg := testConfig()
		cfg.DCREnabled = true
		if _, err := NewServer(cfg, "https://app.example.com", nil, newFakeUsers(), "ns", auth.AuthModeLocal, slog.Default()); err == nil {
			t.Fatal("NewServer accepted DCR with a rate of 0")
		}
	})
}
