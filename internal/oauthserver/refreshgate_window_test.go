package oauthserver

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// refreshWindow covers the replay window of 13 seconds with replicas whose
// clocks differ (R33, R34). T is the clock of the replica that rotates.
func refreshWindow(t *testing.T) {
	base := testClock()

	t.Run("a replay 12.9 s after T gets the committed answer", func(t *testing.T) {
		f, clk := refreshFlow(t, newTestStore(t, store.Config{}))
		t0 := issueTokens(t, f).RefreshToken
		first := f.token(refreshForm(t0))
		if first.Code != http.StatusOK {
			t.Fatalf("rotation %d; want 200", first.Code)
		}
		clk.set(base.Add(12900 * time.Millisecond))
		replay := f.token(refreshForm(t0))
		if replay.Code != http.StatusOK || replay.Body.String() != first.Body.String() {
			t.Fatalf("replay %d; want the committed answer", replay.Code)
		}
	})

	t.Run("reuse at 13 s revokes with reuse", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		var rv revocations
		st.Revoked = rv.hook
		f, clk := refreshFlow(t, st)
		t0 := issueTokens(t, f).RefreshToken
		if rec := f.token(refreshForm(t0)); rec.Code != http.StatusOK {
			t.Fatalf("rotation %d; want 200", rec.Code)
		}
		clk.set(base.Add(13 * time.Second))
		rec := f.token(refreshForm(t0))
		if rec.Code != http.StatusBadRequest || errorOf(rec) != "invalid_grant" {
			t.Fatalf("code %d, error %q; want 400 invalid_grant", rec.Code, errorOf(rec))
		}
		if len(rv.reasons) != 1 || rv.reasons[0] != "reuse" {
			t.Fatalf("revocations %v; want one reuse", rv.reasons)
		}
	})

	t.Run("a commit answered 1.9 s after T gives a replay until T plus 13 s", func(t *testing.T) {
		f, clk := refreshFlow(t, newTestStore(t, store.Config{}))
		t0 := issueTokens(t, f).RefreshToken
		realCommit := f.s.commit
		f.s.commit = func(ctx context.Context, key string, rev uint64, old, staged *store.GrantRecord, d time.Duration) (store.Outcome, *store.GrantRecord, error) {
			clk.set(base.Add(1900 * time.Millisecond))
			return realCommit(ctx, key, rev, old, staged, d)
		}
		first := f.token(refreshForm(t0))
		if first.Code != http.StatusOK {
			t.Fatalf("rotation %d; want 200", first.Code)
		}
		clk.set(base.Add(12900 * time.Millisecond))
		replay := f.token(refreshForm(t0))
		if replay.Code != http.StatusOK || replay.Body.String() != first.Body.String() {
			t.Fatalf("replay at 12.9 s %d; want the committed answer", replay.Code)
		}
	})

	t.Run("a retry on a replica 900 ms ahead, 9.9 s after the commit, gets the replay", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		fA, clkA := refreshFlow(t, st)
		t0 := issueTokens(t, fA).RefreshToken
		realCommit := fA.s.commit
		fA.s.commit = func(ctx context.Context, key string, rev uint64, old, staged *store.GrantRecord, d time.Duration) (store.Outcome, *store.GrantRecord, error) {
			clkA.set(base.Add(1900 * time.Millisecond))
			return realCommit(ctx, key, rev, old, staged, d)
		}
		first := fA.token(refreshForm(t0))
		if first.Code != http.StatusOK {
			t.Fatalf("rotation %d; want 200", first.Code)
		}
		// The commit ends at A-time 1.9 s. The retry comes 9.9 s later, at
		// A-time 11.8 s, which replica B reads as 12.7 s.
		fB, clkB := refreshFlow(t, st)
		clkB.set(base.Add(12700 * time.Millisecond))
		replay := fB.token(refreshForm(t0))
		if replay.Code != http.StatusOK || replay.Body.String() != first.Body.String() {
			t.Fatalf("retry on the replica %d; want the committed answer", replay.Code)
		}
	})

	t.Run("a retry 13.5 s after a commit ending 50 ms after T replays on a replica 900 ms behind, then reuses at 14.1 s", func(t *testing.T) {
		st := newTestStore(t, store.Config{})
		var rv revocations
		st.Revoked = rv.hook
		fA, clkA := refreshFlow(t, st)
		t0 := issueTokens(t, fA).RefreshToken
		realCommit := fA.s.commit
		fA.s.commit = func(ctx context.Context, key string, rev uint64, old, staged *store.GrantRecord, d time.Duration) (store.Outcome, *store.GrantRecord, error) {
			clkA.set(base.Add(50 * time.Millisecond))
			return realCommit(ctx, key, rev, old, staged, d)
		}
		first := fA.token(refreshForm(t0))
		if first.Code != http.StatusOK {
			t.Fatalf("rotation %d; want 200", first.Code)
		}
		fB, clkB := refreshFlow(t, st)
		// A-time 13.55 s reads as 12.65 s on replica B, which is 900 ms behind.
		clkB.set(base.Add(12650 * time.Millisecond))
		replay := fB.token(refreshForm(t0))
		if replay.Code != http.StatusOK || replay.Body.String() != first.Body.String() {
			t.Fatalf("retry at 13.5 s %d; want the committed answer", replay.Code)
		}
		// A-time 14.1 s reads as 13.2 s on replica B.
		clkB.set(base.Add(13200 * time.Millisecond))
		late := fB.token(refreshForm(t0))
		if late.Code != http.StatusBadRequest || errorOf(late) != "invalid_grant" {
			t.Fatalf("retry at 14.1 s %d; want 400 invalid_grant", late.Code)
		}
		if len(rv.reasons) != 1 || rv.reasons[0] != "reuse" {
			t.Fatalf("revocations %v; want one reuse", rv.reasons)
		}
	})

	t.Run("the replay of the first token after a second rotation gives the first answer's successor", func(t *testing.T) {
		f, clk := refreshFlow(t, newTestStore(t, store.Config{}))
		t0 := issueTokens(t, f).RefreshToken
		a1 := f.token(refreshForm(t0))
		t1 := tokenBodyOf(t, a1)
		clk.set(base.Add(time.Second))
		if a2 := f.token(refreshForm(t1)); a2.Code != http.StatusOK {
			t.Fatalf("second rotation %d; want 200", a2.Code)
		}
		clk.set(base.Add(2 * time.Second))
		replay := f.token(refreshForm(t0))
		if replay.Code != http.StatusOK || replay.Body.String() != a1.Body.String() {
			t.Fatalf("replay of the first token %d; want the first answer", replay.Code)
		}
	})
}
