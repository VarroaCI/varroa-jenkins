package mite

import (
	"testing"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// TestCompletedPayload_CancelledBy checks that cancelled_by is written only
// when the event names a canceller.
func TestCompletedPayload_CancelledBy(t *testing.T) {
	named := completedPayload(&mitev1.BuildEvent{
		Phase: phaseCompleted, RunId: "run-1", Result: "ABORTED", CancelledBy: "alice@example.com",
	})
	if v, ok := named["cancelled_by"]; !ok || v != "alice@example.com" {
		t.Fatalf("cancelled_by = %v, %v; want alice@example.com", v, ok)
	}
	unnamed := completedPayload(&mitev1.BuildEvent{Phase: phaseCompleted, RunId: "run-1", Result: "ABORTED"})
	if _, ok := unnamed["cancelled_by"]; ok {
		t.Fatal("cancelled_by present for an event that names no canceller")
	}
}
