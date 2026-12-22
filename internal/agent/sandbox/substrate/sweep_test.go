package substrate

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestSweepStopsLateRuns checks the grace after the deadline over more than one
// page of templates.
func TestSweepStopsLateRuns(t *testing.T) {
	t.Parallel()

	fake, c := startFake(t)
	rt := New(c, testConfig())
	now := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	for id, past := range map[string]time.Duration{
		"run-a": 3 * time.Minute, "run-b": time.Minute, "run-c": 2 * time.Minute, "run-d": -time.Hour, "run-e": 5 * time.Hour,
	} {
		spec := testSpec()
		spec.RunID, spec.Deadline = id, now.Add(-past)
		if err := rt.Start(context.Background(), spec); err != nil {
			t.Fatal(err)
		}
	}
	stopped, err := rt.Sweep(context.Background(), now)
	if err != nil || !slices.Equal(stopped, []string{"run-a", "run-e"}) {
		t.Fatalf("Sweep = %v, %v; want run-a and run-e", stopped, err)
	}
	want := []string{"run-b", "run-c", "run-d"}
	if a, tm := slices.Sorted(maps.Keys(fake.actors)), slices.Sorted(maps.Keys(fake.templates)); !slices.Equal(a, want) || !slices.Equal(tm, want) {
		t.Fatalf("actors = %v, templates = %v; want %v", a, tm, want)
	}
}

// TestSweepContinuesAfterAnError checks that an unreadable deadline stops
// nothing and does not hide a late run, and that a failed call is an error.
func TestSweepContinuesAfterAnError(t *testing.T) {
	t.Parallel()

	fake, c := startFake(t)
	rt := New(c, testConfig())
	now := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	for _, id := range []string{"run-a", "run-b"} {
		spec := testSpec()
		spec.RunID, spec.Deadline = id, now.Add(-time.Hour)
		if err := rt.Start(context.Background(), spec); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range fake.templates["run-a"].GetContainers()[0].GetEnv() {
		if e.GetName() == envRunDeadline {
			e.Value = "soon"
		}
	}
	stopped, err := rt.Sweep(context.Background(), now)
	if err == nil || !strings.Contains(err.Error(), "run-a") || !slices.Equal(stopped, []string{"run-b"}) {
		t.Fatalf("Sweep = %v, %v; want run-b and an error for run-a", stopped, err)
	}
	fake.fail["ListActorTemplates"] = status.Error(codes.Unavailable, "down")
	if stopped, err := rt.Sweep(context.Background(), now); status.Code(err) == codes.OK || len(stopped) != 0 {
		t.Fatalf("Sweep with a failed list = %v, %v", stopped, err)
	}
}

// TestBaseCommitReadsTheTemplate checks that only a missing template answers
// not found.
func TestBaseCommitReadsTheTemplate(t *testing.T) {
	t.Parallel()

	fake, c := startFake(t)
	rt := New(c, testConfig())
	if err := rt.Start(context.Background(), testSpec()); err != nil {
		t.Fatal(err)
	}
	commit, found, err := rt.BaseCommit(context.Background(), testRunID)
	if err != nil || !found || commit != testSpec().Workspace.BaseCommit {
		t.Fatalf("BaseCommit = %q, %v, %v", commit, found, err)
	}
	for _, code := range []codes.Code{codes.Unavailable, codes.PermissionDenied, codes.Unauthenticated} {
		fake.fail["GetActorTemplate"] = status.Error(code, "refused")
		if _, found, err := rt.BaseCommit(context.Background(), testRunID); found || status.Code(err) != code {
			t.Errorf("%v: BaseCommit = %v, %v; want the error", code, found, err)
		}
	}
}
