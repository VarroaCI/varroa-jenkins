package recordstore

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// claimKeyFor claims intentKey for a run of cluster, tenant, and jobPath
// through an allow-all ledger, and answers the granted run id.
func claimKeyFor(t *testing.T, pool *pgxpool.Pool, intentKey, cluster, tenant, jobPath string) string {
	t.Helper()
	req := newTestClaimRequest(intentKey, 0)
	req.Cluster, req.Tenant, req.JobPath = cluster, tenant, jobPath
	return mustGrant(t, NewLedger(pool, nil), req).RunID
}

// assertKeyRefused asserts resp refuses the intent key and carries nothing
// of the stored run: no run fields, no run id, and no name of its tenant.
func assertKeyRefused(t *testing.T, resp CrossTenantResponse, storedRunID, storedTenant string) {
	t.Helper()
	if resp.ReasonCode != ReasonInvalidKey {
		t.Fatalf("reason_code = %q, want %q (response %+v)", resp.ReasonCode, ReasonInvalidKey, resp)
	}
	if resp.RunID != "" || resp.State != "" || resp.Result != nil || resp.BuildNumber != nil ||
		resp.JobPath != "" || resp.URL != "" {
		t.Fatalf("response = %+v, want no field of the stored run", resp)
	}
	if strings.Contains(resp.Message, storedRunID) || strings.Contains(resp.Message, storedTenant) {
		t.Fatalf("message = %q, want no name of the stored run", resp.Message)
	}
}

// TestCrossTenantBuild_RowOfAnotherTargetIsRefused asserts a build call
// whose key holds a run of another tenant, or of another job of the target
// tenant, answers INVALID_KEY and publishes no action.
func TestCrossTenantBuild_RowOfAnotherTargetIsRefused(t *testing.T) {
	t.Parallel()

	for name, row := range map[string]struct{ tenant, jobPath string }{
		"another tenant": {"zeta", "zeta/other"},
		"another job":    {"alpha", "alpha/other"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			deps, db := buildTestDeps(t)
			actions := subscribeLedgerActions(t, deps)
			callerRun := uuid.Must(uuid.NewV7())
			insertCallerIntent(t, db, callerRun, "alpha", "alpha/caller")
			storedRunID := claimKeyFor(t, deps.Pool, "upstream:"+callerRun.String()+":s1", testCluster, row.tenant, row.jobPath)

			resp, err := handleCrossTenantBuild(context.Background(), deps, originBuildRequest(callerRun.String()))
			if err != nil {
				t.Fatalf("handleCrossTenantBuild: %v", err)
			}
			assertKeyRefused(t, resp, storedRunID, "zeta")
			assertNoLedgerAction(t, actions)
		})
	}
}

// TestCrossTenantBuild_RowOfAMovedTargetIsAccepted asserts the row test
// ignores the cluster: a target tenant that moved to another cluster after
// the claim keeps its run.
func TestCrossTenantBuild_RowOfAMovedTargetIsAccepted(t *testing.T) {
	t.Parallel()

	deps, db := buildTestDeps(t)
	actions := subscribeLedgerActions(t, deps)
	callerRun := uuid.Must(uuid.NewV7())
	insertCallerIntent(t, db, callerRun, "alpha", "alpha/caller")
	storedRunID := claimKeyFor(t, deps.Pool, "upstream:"+callerRun.String()+":s1", "member-b", "alpha", "alpha/release")

	resp, err := handleCrossTenantBuild(context.Background(), deps, originBuildRequest(callerRun.String()))
	if err != nil {
		t.Fatalf("handleCrossTenantBuild: %v", err)
	}
	if resp.ReasonCode != "" || resp.RunID != storedRunID {
		t.Fatalf("response = %+v, want the stored run %s", resp, storedRunID)
	}
	assertNoLedgerAction(t, actions)
}

// TestCrossTenantBuild_ForwardTestsTheTenantAlone asserts a forward accepts
// the row of its own tenant under an earlier job path, and refuses a row of
// another tenant.
func TestCrossTenantBuild_ForwardTestsTheTenantAlone(t *testing.T) {
	t.Parallel()

	deps, _ := buildForwardTestDeps(t)
	actions := subscribeLedgerActions(t, deps)

	renamedKey := "manual:" + newTestUUIDv7String()
	storedRunID := claimKeyFor(t, deps.Pool, renamedKey, testCluster, "alpha", "alpha/old-name")
	resp, err := handleCrossTenantBuild(context.Background(), deps, forwardRequest(renamedKey))
	if err != nil {
		t.Fatalf("forward of a renamed job: %v", err)
	}
	if resp.ReasonCode != "" || resp.RunID != storedRunID {
		t.Fatalf("response = %+v, want the stored run %s", resp, storedRunID)
	}

	foreignKey := "manual:" + newTestUUIDv7String()
	foreignRunID := claimKeyFor(t, deps.Pool, foreignKey, testCluster, "zeta", "zeta/other")
	resp, err = handleCrossTenantBuild(context.Background(), deps, forwardRequest(foreignKey))
	if err != nil {
		t.Fatalf("forward with a key of another tenant: %v", err)
	}
	assertKeyRefused(t, resp, foreignRunID, "zeta")
	assertNoLedgerAction(t, actions)
}

// TestCrossTenantBuild_PendingWithNoTargetCellWritesOrigin asserts a call
// whose target slot holds no cell stores the origin row with its pending
// answer, so the later status polls can test the run of the key.
func TestCrossTenantBuild_PendingWithNoTargetCellWritesOrigin(t *testing.T) {
	t.Parallel()

	deps, db := buildTestDeps(t)
	seedGrantPlacement(t, db, "core", "platform", "", "", 1, `{"exports":[{"job":"release","callers":["alpha"]}]}`)
	actions := subscribeLedgerActions(t, deps)
	callerRun := uuid.Must(uuid.NewV7())
	insertCallerIntent(t, db, callerRun, "alpha", "alpha/caller")

	req := originBuildRequest(callerRun.String())
	req.TargetTenant = "platform"
	resp, err := handleCrossTenantBuild(context.Background(), deps, req)
	if err != nil {
		t.Fatalf("handleCrossTenantBuild: %v", err)
	}
	if resp.ReasonCode != "" || resp.State != CrossTenantStatePending {
		t.Fatalf("response = %+v, want the pending state", resp)
	}
	origin, found, err := upstreamOriginTenant(context.Background(), deps.Pool, "upstream:"+callerRun.String()+":s1")
	if err != nil || !found || origin != "platform" {
		t.Fatalf("origin tenant = %q, %v, %v; want platform, true, nil", origin, found, err)
	}
	assertNoLedgerAction(t, actions)
}

// TestCrossTenantStatus_KeyWithARowOfAnotherTenantIsRefused asserts a status
// poll by intent key reads the run of the tenant that the origin row names.
// A run of another tenant answers INVALID_KEY, also when that tenant exports
// its job to the caller. A run of the origin tenant answers under a job path
// that differs from the origin path.
func TestCrossTenantStatus_KeyWithARowOfAnotherTenantIsRefused(t *testing.T) {
	t.Parallel()

	deps, db := statusTestDeps(t)
	seedTenantPlacement(t, db, "alpha", "ns-alpha", "cell-alpha", 0, "pod-a", "pod-a", nil)
	for _, tenant := range []string{"platform", "zeta"} {
		seedGrantPlacement(t, db, testCluster, tenant, "ns-"+tenant, "cell-"+tenant, 0,
			`{"exports":[{"job":"*","callers":["alpha"]}]}`)
	}
	poll := func(key string) CrossTenantResponse {
		t.Helper()
		resp, err := handleCrossTenantStatus(context.Background(), deps, CrossTenantRequest{
			Cluster: testCluster, Namespace: "ns-alpha", Cell: "cell-alpha", CallerTenant: "alpha", IntentKey: key,
		})
		if err != nil {
			t.Fatalf("handleCrossTenantStatus: %v", err)
		}
		return resp
	}

	foreignKey := "upstream:" + newTestUUIDv7String() + ":s1"
	seedUpstreamOriginFor(t, deps.Pool, foreignKey, "platform", "platform/release")
	foreignRunID := claimKeyFor(t, deps.Pool, foreignKey, testCluster, "zeta", "zeta/other")
	assertKeyRefused(t, poll(foreignKey), foreignRunID, "zeta")

	ownKey := "upstream:" + newTestUUIDv7String() + ":s1"
	seedUpstreamOriginFor(t, deps.Pool, ownKey, "platform", "platform/Release")
	ownRunID := claimKeyFor(t, deps.Pool, ownKey, testCluster, "platform", "platform/release")
	if resp := poll(ownKey); resp.ReasonCode != "" || resp.RunID != ownRunID {
		t.Fatalf("response = %+v, want run %s of the origin tenant", resp, ownRunID)
	}

	bareKey := "upstream:" + newTestUUIDv7String() + ":s1"
	bareRunID := claimKeyFor(t, deps.Pool, bareKey, testCluster, "platform", "platform/release")
	if resp := poll(bareKey); resp.ReasonCode != "" || resp.RunID != bareRunID {
		t.Fatalf("response = %+v, want run %s of a key with no origin row", resp, bareRunID)
	}
}
