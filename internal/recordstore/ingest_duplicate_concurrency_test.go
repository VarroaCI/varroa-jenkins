package recordstore

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// seedPolicy stores policyJSON as the placement policy of the test tenant.
func (r *backstopTestRig) seedPolicy(t *testing.T, policyJSON string) {
	t.Helper()
	if _, err := r.pool.Exec(context.Background(), `
		INSERT INTO varroa.tenant_placements (cluster, tenant, policy) VALUES ($1, $2, $3::jsonb)
	`, testCluster, testTenant, policyJSON); err != nil {
		t.Fatalf("seed tenant placement policy: %v", err)
	}
}

// claimWithConcurrencyCancel claims intentKey through a ledger that runs
// the concurrency cancel on the connection of the rig. It waits until the
// cancel returns, and it answers the granted run id.
func (r *backstopTestRig) claimWithConcurrencyCancel(t *testing.T, intentKey string) uuid.UUID {
	t.Helper()
	ledger := NewLedger(r.pool, nil)
	ledger.SetConcurrencyCancel(r.conn, nil, nil, nil)
	resp := ledger.Claim(context.Background(), newTestClaimRequest(intentKey, 0))
	if resp.Decision != DecisionGranted {
		t.Fatalf("claim %s: want granted, got %+v", intentKey, resp)
	}
	ledger.waitConcurrencyCancel()
	return uuid.MustParse(resp.RunID)
}

// TestDuplicateBackstopSkipsACancelInProgressTenant asserts that the
// newer run of one revision keeps running in a cancelInProgress tenant.
// The grant of the newer run cancels the older run. The start of the
// newer run then arrives before the abort of the older run. The backstop
// must not mark the newer run, or no run of the revision completes.
func TestDuplicateBackstopSkipsACancelInProgressTenant(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		olderKey string
		newerKey string
	}{
		{
			name:     "cron fire during a cron build",
			olderKey: "cron:acme/app:2026-12-06T10:00:00Z",
			newerKey: "cron:acme/app:2026-12-06T10:05:00Z",
		},
		{
			name:     "api trigger during a push build",
			olderKey: "scm:acme/app:rev-cancel-in-progress",
			newerKey: "api:" + newTestUUIDv7String(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := newBackstopTestRig(t)
			r.seedPolicy(t, `{"concurrency":"cancelInProgress"}`)
			const revision = "rev-cancel-in-progress"

			older := seedGrantedIntent(t, r.pool, tc.olderKey)
			r.start(t, older, tc.olderKey, revision, nil)

			newer := r.claimWithConcurrencyCancel(t, tc.newerKey)
			r.wantCancel(t, tc.name+": concurrency cancel", older)

			r.start(t, newer, tc.newerKey, revision, nil)
			r.wantStatus(t, tc.name+": newer run", newer, StatusRunning)
			r.wantStatus(t, tc.name+": older run", older, StatusRunning)
			r.wantNoAction(t, tc.name+": start of the newer run")
		})
	}
}

// TestDuplicateBackstopStillMarksAnAllowTenant asserts that the backstop
// keeps its rule in a tenant whose stored policy is allow. The grant of
// the newer run cancels nothing, and the start of the newer run marks it.
func TestDuplicateBackstopStillMarksAnAllowTenant(t *testing.T) {
	t.Parallel()

	r := newBackstopTestRig(t)
	r.seedPolicy(t, `{"concurrency":"allow"}`)
	const revision = "rev-allow"
	olderKey := "cron:acme/app:2026-12-06T11:00:00Z"
	newerKey := "cron:acme/app:2026-12-06T11:05:00Z"

	older := seedGrantedIntent(t, r.pool, olderKey)
	r.start(t, older, olderKey, revision, nil)

	newer := r.claimWithConcurrencyCancel(t, newerKey)
	r.wantNoAction(t, "grant of the newer run")

	r.start(t, newer, newerKey, revision, nil)
	r.wantStatus(t, "newer run", newer, StatusDuplicate)
	r.wantStatus(t, "older run", older, StatusRunning)
	r.wantCancel(t, "start of the newer run", newer)
}
