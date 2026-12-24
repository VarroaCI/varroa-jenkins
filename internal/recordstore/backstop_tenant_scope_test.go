package recordstore

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestBackstopReadsOneControllerOfAJobPath asserts a missed occurrence of one
// controller stays a candidate while another controller of the cluster, with
// the same job path, ran it, fired it, or failed to trigger it. A later fire
// of the other controller supersedes nothing. The fires of the other
// controller do not count toward the attempt of a failed trigger.
func TestBackstopReadsOneControllerOfAJobPath(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	reader := NewReader(pool)
	g := NewIngester(pool, nil, nil)
	ctx := context.Background()
	now := time.Now().UTC()
	occ := now.Add(-10 * time.Minute).Truncate(time.Minute)
	east, west := testNamespace+"/east", testNamespace+"/west"
	// One event time and one content give one activity row, so each fire
	// takes its own time.
	firedAt := now.Add(-time.Minute)
	fire := func(jobPath, tenant, cell string, occurrence time.Time) {
		t.Helper()
		firedAt = firedAt.Add(time.Second)
		if err := writeBackstopActivity(ctx, pool, nil, backstopFireCandidate{
			cluster: testCluster, tenant: tenant, namespace: testNamespace, cell: cell,
			jobPath: jobPath, occurrence: occurrence, grace: backstopTestGrace,
		}, firedAt); err != nil {
			t.Fatalf("write backstop activity: %v", err)
		}
	}
	fail := func(jobPath, tenant, cell string) string {
		t.Helper()
		env := newTriggerFailedEnvelope(t, newTestUUIDv7String(), cronIntentKey(jobPath, occ))
		env.Tenant, env.Cell, env.JobPath = tenant, cell, jobPath
		mustApply(t, g, env)
		return env.RunID
	}

	for name, seed := range map[string]func(jobPath string){
		"ran": func(jobPath string) {
			mustGrant(t, NewLedger(pool, nil), controllerClaim(testCluster, "east", cronIntentKey(jobPath, occ), jobPath))
		},
		"fired":             func(jobPath string) { fire(jobPath, east, "east", occ) },
		"failed-to-trigger": func(jobPath string) { fail(jobPath, east, "east") },
	} {
		seed(name)
		for tenant, want := range map[string]bool{east: false, west: true} {
			got, err := isBackstopCandidate(ctx, reader, pool, testCluster, tenant, name, occ, now, backstopTestGrace)
			if err != nil {
				t.Fatalf("isBackstopCandidate: %v", err)
			}
			if got != want {
				t.Fatalf("job %s of %s: candidate = %v, want %v", name, tenant, got, want)
			}
		}
	}

	fire("superseded", east, "east", occ.Add(time.Minute))
	for tenant, want := range map[string]int{east: 0, west: 1} {
		kept, err := dropSupersededCandidates(ctx, pool, testCluster, tenant, "superseded", []time.Time{occ}, now)
		if err != nil {
			t.Fatalf("dropSupersededCandidates: %v", err)
		}
		if len(kept) != want {
			t.Fatalf("kept candidates of %s = %v, want %d", tenant, kept, want)
		}
	}

	for range 3 {
		fire("counted", east, "east", occ)
	}
	fire("counted", west, "west", occ)
	if _, attempt := readFailedTrigger(t, db, fail("counted", west, "west")); attempt != 1 {
		t.Fatalf("attempt = %d, want 1: the fires of the other controller count for nothing", attempt)
	}
	if _, attempt := readFailedTrigger(t, db, fail("counted", east, "east")); attempt != 3 {
		t.Fatalf("attempt = %d, want 3 after three own fires", attempt)
	}
}

// TestBackstopFiresOfACellReadTheTenant asserts the fires of a pipelines
// tenant are read by its tenant name, whatever cell each fire reached.
func TestBackstopFiresOfACellReadTheTenant(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	ctx := context.Background()
	now := time.Now().UTC()
	occ := now.Add(-10 * time.Minute)
	for _, cell := range []string{"cell-a", "cell-b-" + uuid.NewString()[:8]} {
		if err := writeBackstopActivity(ctx, pool, nil, backstopFireCandidate{
			cluster: testCluster, tenant: testTenant, namespace: testNamespace, cell: cell,
			jobPath: testJobPath, occurrence: occ, grace: backstopTestGrace,
		}, now.Add(-time.Minute)); err != nil {
			t.Fatalf("write backstop activity: %v", err)
		}
	}
	for tenant, want := range map[string]int{testTenant: 2, testNamespace + "/cell-a": 0} {
		got, _, err := backstopFiresOf(ctx, pool, testCluster, tenant, testJobPath, occurrenceMinuteKey(occ), now)
		if err != nil || got != want {
			t.Fatalf("fires of %s = %d, %v; want %d", tenant, got, err, want)
		}
	}
}
