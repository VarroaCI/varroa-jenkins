package oauthserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// refreshFaults covers the store faults of the refresh gate (R31, R32,
// R34). Each fault answers 503 or invalid_grant, and no token leaves the
// BFF with it.
func refreshFaults(t *testing.T) {
	t.Run("a failed replay write answers 503 and sends no token, and the same token then rotates", func(t *testing.T) {
		srv := startNATS(t)
		connA, err := bus.Connect(srv.ClientURL())
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		t.Cleanup(connA.Close)
		stA, err := store.New(connA, store.Config{})
		if err != nil {
			t.Fatalf("new store: %v", err)
		}
		fA, _ := refreshFlow(t, stA)
		t0 := issueTokens(t, fA).RefreshToken

		// The library runs, then the connection closes: the replay record
		// cannot be created.
		lib := fA.s.handler
		fA.s.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			lib.ServeHTTP(w, r)
			connA.Close()
		})
		rec := fA.token(refreshForm(t0))
		if rec.Code != http.StatusServiceUnavailable || errorOf(rec) != "temporarily_unavailable" {
			t.Fatalf("code %d, body %s; want 503", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "refresh_token") {
			t.Fatal("a token left the BFF with the failed write")
		}

		connB, err := bus.Connect(srv.ClientURL())
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		t.Cleanup(connB.Close)
		stB, err := store.New(connB, store.Config{})
		if err != nil {
			t.Fatalf("new store: %v", err)
		}
		fB, _ := refreshFlow(t, stB)
		if rec := fB.token(refreshForm(t0)); rec.Code != http.StatusOK {
			t.Fatalf("the same token after the fault: %d, body %s; want 200", rec.Code, rec.Body.String())
		}
	})

	t.Run("a commit that is not committed answers 503 and sends no token", func(t *testing.T) {
		f, _ := refreshFlow(t, newTestStore(t, store.Config{}))
		t0 := issueTokens(t, f).RefreshToken
		realCommit := f.s.commit
		var calls atomic.Int32
		f.s.commit = func(ctx context.Context, key string, rev uint64, old, staged *store.GrantRecord, d time.Duration) (store.Outcome, *store.GrantRecord, error) {
			if calls.Add(1) == 1 {
				return store.NotCommitted, old, context.DeadlineExceeded
			}
			return realCommit(ctx, key, rev, old, staged, d)
		}
		rec := f.token(refreshForm(t0))
		if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "refresh_token") {
			t.Fatalf("code %d, body %s; want 503 with no token", rec.Code, rec.Body.String())
		}
		if rec := f.token(refreshForm(t0)); rec.Code != http.StatusOK {
			t.Fatalf("retry %d; want 200", rec.Code)
		}
	})

	t.Run("a conflict that reads a revoked grant gives invalid_grant and no token", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		f, _ := refreshFlow(t, st)
		t0 := issueTokens(t, f).RefreshToken
		key := grantKeyOf(t, "vmr_", t0)
		realCommit := f.s.commit
		f.s.commit = func(ctx context.Context, k string, rev uint64, old, staged *store.GrantRecord, d time.Duration) (store.Outcome, *store.GrantRecord, error) {
			if err := st.Revoke(ctx, key, "client", ""); err != nil {
				t.Errorf("revoke: %v", err)
			}
			return realCommit(ctx, k, rev, old, staged, d)
		}
		rec := f.token(refreshForm(t0))
		if rec.Code != http.StatusBadRequest || errorOf(rec) != "invalid_grant" || strings.Contains(rec.Body.String(), "refresh_token") {
			t.Fatalf("code %d, body %s; want 400 invalid_grant with no token", rec.Code, rec.Body.String())
		}
	})

	t.Run("a push that would drop a young entry answers 503", func(t *testing.T) {
		f, _ := refreshFlow(t, newTestStore(t, store.Config{}))
		current := issueTokens(t, f).RefreshToken
		// The previous list holds 200 entries, all young at the same clock.
		for i := range 200 {
			rec := f.token(refreshForm(current))
			if rec.Code != http.StatusOK {
				t.Fatalf("rotation %d: code %d; want 200", i, rec.Code)
			}
			current = decodeAnswer(t, rec).RefreshToken
		}
		rec := f.token(refreshForm(current))
		if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "refresh_token") {
			t.Fatalf("code %d, body %s; want 503 with no token", rec.Code, rec.Body.String())
		}
	})

	t.Run("two concurrent requests both continue, and the stalled writer serves the winner's answer", func(t *testing.T) {
		f, _ := refreshFlow(t, newTestStore(t, store.Config{}))
		t0 := issueTokens(t, f).RefreshToken
		gate := make(chan struct{})
		realCommit := f.s.commit
		var calls atomic.Int32
		f.s.commit = func(ctx context.Context, key string, rev uint64, old, staged *store.GrantRecord, d time.Duration) (store.Outcome, *store.GrantRecord, error) {
			if calls.Add(1) == 1 {
				<-gate
			}
			return realCommit(ctx, key, rev, old, staged, d)
		}
		done := make(chan *httptest.ResponseRecorder)
		go func() { done <- f.token(refreshForm(t0)) }()
		for calls.Load() == 0 {
			time.Sleep(time.Millisecond)
		}
		second := f.token(refreshForm(t0))
		close(gate)
		first := <-done
		if first.Code != http.StatusOK || second.Code != http.StatusOK {
			t.Fatalf("codes %d and %d; want both 200", first.Code, second.Code)
		}
		if first.Body.String() != second.Body.String() {
			t.Fatal("the stalled writer did not serve the winner's answer")
		}
	})
}
