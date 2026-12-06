package recordstore

import (
	"context"
	"testing"
)

// TestApplyRunCompletedStoresTheCanceller proves an owner completion that
// names a canceller stores it, and the run reader answers it.
func TestApplyRunCompletedStoresTheCanceller(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	const intentKey = "manual:completed-cancelled-1"
	runID := seedGrantedIntent(t, pool, intentKey)
	g := NewIngester(pool, nil, nil)
	startRunForSummary(t, pool, runID, intentKey)

	completed := newTestEnvelope(t, runID, intentKey, KindRunCompleted, RunCompletedPayload{
		Result:      strPtr("ABORTED"),
		CancelledBy: strPtr("alice@example.com"),
		Seq:         5,
	})
	if _, err := g.Apply(context.Background(), completed); err != nil {
		t.Fatalf("apply run.completed: %v", err)
	}

	run, _, err := NewReader(pool).GetRun(context.Background(), runID.String())
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if run.CancelledBy == nil || *run.CancelledBy != "alice@example.com" {
		t.Fatalf("cancelled_by = %v, want alice@example.com", run.CancelledBy)
	}
}

// TestApplyRunCompletedWithoutACancellerStoresNull proves a completion that
// names no canceller, and one that names the empty string, store NULL.
func TestApplyRunCompletedWithoutACancellerStoresNull(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		cancelledBy *string
	}{
		{"absent", nil},
		{"empty", strPtr("")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			pool, _ := setupLedgerPool(t)
			intentKey := "manual:completed-cancelled-none-" + tc.name
			runID := seedGrantedIntent(t, pool, intentKey)
			g := NewIngester(pool, nil, nil)
			startRunForSummary(t, pool, runID, intentKey)

			completed := newTestEnvelope(t, runID, intentKey, KindRunCompleted, RunCompletedPayload{
				Result:      strPtr("ABORTED"),
				CancelledBy: tc.cancelledBy,
				Seq:         5,
			})
			if _, err := g.Apply(context.Background(), completed); err != nil {
				t.Fatalf("apply run.completed: %v", err)
			}

			run, _, err := NewReader(pool).GetRun(context.Background(), runID.String())
			if err != nil {
				t.Fatalf("get run: %v", err)
			}
			if run.CancelledBy != nil {
				t.Fatalf("cancelled_by = %q, want NULL", *run.CancelledBy)
			}
		})
	}
}

// TestApplyRunCompletedForeignInstanceKeepsTheCanceller proves a completion
// from another cell instance writes no canceller and keeps the stored one.
func TestApplyRunCompletedForeignInstanceKeepsTheCanceller(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	const intentKey = "manual:completed-cancelled-foreign-1"
	runID := seedGrantedIntent(t, pool, intentKey)
	g := NewIngester(pool, nil, nil)
	startRunForSummary(t, pool, runID, intentKey)

	owner := newTestEnvelope(t, runID, intentKey, KindRunCompleted, RunCompletedPayload{
		Result:      strPtr("ABORTED"),
		CancelledBy: strPtr("alice@example.com"),
		Seq:         5,
	})
	if _, err := g.Apply(context.Background(), owner); err != nil {
		t.Fatalf("apply the owner run.completed: %v", err)
	}

	foreign := newTestEnvelope(t, runID, intentKey, KindRunCompleted, RunCompletedPayload{
		Result:      strPtr("ABORTED"),
		CancelledBy: strPtr("mallory@example.com"),
		Seq:         6,
	})
	foreign.CellInstance = "pod-b" // differs from the intent's own instance
	if _, err := g.Apply(context.Background(), foreign); err != nil {
		t.Fatalf("apply the foreign run.completed: %v", err)
	}

	run, _, err := NewReader(pool).GetRun(context.Background(), runID.String())
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if run.CancelledBy == nil || *run.CancelledBy != "alice@example.com" {
		t.Fatalf("cancelled_by = %v, want the owner's alice@example.com", run.CancelledBy)
	}
}
