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

// TestCrossTenantBuild_KeyOfAnotherTargetIsRefused asserts a build call
// answers INVALID_KEY and publishes no action when its key holds a run of
// another job of the target tenant, or when the recorder triggered another
// tenant or another job under the key.
func TestCrossTenantBuild_KeyOfAnotherTargetIsRefused(t *testing.T) {
	t.Parallel()

	for name, seed := range map[string]func(t *testing.T, pool *pgxpool.Pool, key string) string{
		"a run of another job": func(t *testing.T, pool *pgxpool.Pool, key string) string {
			return claimKeyFor(t, pool, key, testCluster, "alpha", "alpha/other")
		},
		"an origin of another job": func(t *testing.T, pool *pgxpool.Pool, key string) string {
			seedUpstreamOriginFor(t, pool, key, "alpha", "alpha/other")
			return "no-run"
		},
		"an origin of another tenant": func(t *testing.T, pool *pgxpool.Pool, key string) string {
			seedUpstreamOriginFor(t, pool, key, "zeta", "zeta/other")
			return claimKeyFor(t, pool, key, testCluster, "zeta", "zeta/other")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			deps, db := buildTestDeps(t)
			actions := subscribeLedgerActions(t, deps)
			callerRun := uuid.Must(uuid.NewV7())
			insertCallerIntent(t, db, callerRun, "alpha", "alpha/caller")
			storedRunID := seed(t, deps.Pool, "upstream:"+callerRun.String()+":s1")

			resp, err := handleCrossTenantBuild(context.Background(), deps, originBuildRequest(callerRun.String()))
			if err != nil {
				t.Fatalf("handleCrossTenantBuild: %v", err)
			}
			assertKeyRefused(t, resp, storedRunID, "zeta")
			assertNoLedgerAction(t, actions)
		})
	}
}

// TestCrossTenantBuild_KeyUsedUpByAnotherTenantStillStarts asserts a cell
// that claims the key of another caller's build first changes nothing of that
// build. The call publishes its action, the target's claim is granted, and
// the status poll and a repeated call answer the target's run.
func TestCrossTenantBuild_KeyUsedUpByAnotherTenantStillStarts(t *testing.T) {
	t.Parallel()

	deps, db := buildTestDeps(t)
	actions := subscribeLedgerActions(t, deps)
	callerRun := uuid.Must(uuid.NewV7())
	insertCallerIntent(t, db, callerRun, "alpha", "alpha/caller")
	key := "upstream:" + callerRun.String() + ":s1"
	claimKeyFor(t, deps.Pool, key, testCluster, "zeta", "zeta/other")
	poll := func() CrossTenantResponse {
		t.Helper()
		resp, err := handleCrossTenantStatus(context.Background(), deps, CrossTenantRequest{
			Cluster: testCluster, Namespace: "ns-a", Cell: "cell-a", CallerTenant: "alpha", PlacementGeneration: 1, IntentKey: key,
		})
		if err != nil {
			t.Fatalf("handleCrossTenantStatus: %v", err)
		}
		return resp
	}
	build := func() CrossTenantResponse {
		t.Helper()
		resp, err := handleCrossTenantBuild(context.Background(), deps, originBuildRequest(callerRun.String()))
		if err != nil {
			t.Fatalf("handleCrossTenantBuild: %v", err)
		}
		return resp
	}

	if resp := build(); resp.ReasonCode != "" || resp.State != CrossTenantStatePending || resp.RunID != "" {
		t.Fatalf("build = %+v, want the pending state", resp)
	}
	action := <-actions
	if resp := poll(); resp.ReasonCode != "" || resp.State != CrossTenantStatePending {
		t.Fatalf("status before the claim = %+v, want the pending state", resp)
	}

	claim := newTestClaimRequest(action.IntentKey, 1)
	claim.RunID, claim.Tenant, claim.JobPath = action.RunID, "alpha", action.JobPath
	mustGrant(t, NewLedger(deps.Pool, nil), claim)
	for name, resp := range map[string]CrossTenantResponse{"status": poll(), "repeated build": build()} {
		if resp.ReasonCode != "" || resp.RunID != action.RunID {
			t.Fatalf("%s after the claim = %+v, want run %s", name, resp, action.RunID)
		}
	}
	assertNoLedgerAction(t, actions)
}

// TestCrossTenantBuild_MovedTargetTriggersOnItsNewCluster asserts a repeated
// call for a target that moved before its cell claimed the key triggers the
// build on the new cluster, and the origin row then names that cluster.
func TestCrossTenantBuild_MovedTargetTriggersOnItsNewCluster(t *testing.T) {
	t.Parallel()

	deps, db := buildTestDeps(t)
	actions := subscribeLedgerActions(t, deps)
	callerRun := uuid.Must(uuid.NewV7())
	insertCallerIntent(t, db, callerRun, "alpha", "alpha/caller")
	key := "upstream:" + callerRun.String() + ":s1"
	if err := recordUpstreamOrigin(context.Background(), deps.Pool, key, "member-b", "alpha", "alpha/release"); err != nil {
		t.Fatalf("record upstream origin: %v", err)
	}

	if _, err := handleCrossTenantBuild(context.Background(), deps, originBuildRequest(callerRun.String())); err != nil {
		t.Fatalf("handleCrossTenantBuild: %v", err)
	}
	if action := <-actions; action.Cluster != testCluster || action.IntentKey != key {
		t.Fatalf("action = %+v, want the key on cluster %s", action, testCluster)
	}
	origin, _, err := readUpstreamOrigin(context.Background(), deps.Pool, key)
	if err != nil || origin.cluster != testCluster {
		t.Fatalf("origin = %+v, %v; want cluster %s", origin, err, testCluster)
	}
}

// TestCrossTenantBuild_RowOfAMovedTargetIsAccepted asserts the ledger read
// names the cluster of the first call: a target tenant that moved to another
// cluster after the claim keeps its run.
func TestCrossTenantBuild_RowOfAMovedTargetIsAccepted(t *testing.T) {
	t.Parallel()

	deps, db := buildTestDeps(t)
	actions := subscribeLedgerActions(t, deps)
	callerRun := uuid.Must(uuid.NewV7())
	insertCallerIntent(t, db, callerRun, "alpha", "alpha/caller")
	key := "upstream:" + callerRun.String() + ":s1"
	if err := recordUpstreamOrigin(context.Background(), deps.Pool, key, "member-b", "alpha", "alpha/release"); err != nil {
		t.Fatalf("record upstream origin: %v", err)
	}
	storedRunID := claimKeyFor(t, deps.Pool, key, "member-b", "alpha", "alpha/release")

	resp, err := handleCrossTenantBuild(context.Background(), deps, originBuildRequest(callerRun.String()))
	if err != nil {
		t.Fatalf("handleCrossTenantBuild: %v", err)
	}
	if resp.ReasonCode != "" || resp.RunID != storedRunID {
		t.Fatalf("response = %+v, want the stored run %s", resp, storedRunID)
	}
	assertNoLedgerAction(t, actions)
}

// TestCrossTenantBuild_ForwardReadsTheOwnTenantAlone asserts a forward
// accepts the row of its own tenant under an earlier job path, and a row of
// another tenant does not stop the forward.
func TestCrossTenantBuild_ForwardReadsTheOwnTenantAlone(t *testing.T) {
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
	claimKeyFor(t, deps.Pool, foreignKey, testCluster, "zeta", "zeta/other")
	resp, err = handleCrossTenantBuild(context.Background(), deps, forwardRequest(foreignKey))
	if err != nil {
		t.Fatalf("forward with a key of another tenant: %v", err)
	}
	if resp.ReasonCode != "" || resp.RunID != forwardCallerRunID {
		t.Fatalf("response = %+v, want the forwarded run %s", resp, forwardCallerRunID)
	}
	if action := <-actions; action.IntentKey != foreignKey || action.RunID != forwardCallerRunID {
		t.Fatalf("action = %+v, want the forward of %s", action, foreignKey)
	}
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
	origin, found, err := readUpstreamOrigin(context.Background(), deps.Pool, "upstream:"+callerRun.String()+":s1")
	if err != nil || !found || origin.tenant != "platform" {
		t.Fatalf("origin = %+v, %v, %v; want tenant platform", origin, found, err)
	}
	assertNoLedgerAction(t, actions)
}

// TestCrossTenantStatus_KeyReadsTheRunOfItsOrigin asserts a status poll by
// intent key reads the run of the tenant that the origin row names. With only
// a run of another tenant it stays pending, also when that tenant exports its
// job to the caller. A run of the origin tenant answers under a job path that
// differs from the origin path. A key with no origin row answers its only
// run, and INVALID_KEY when two tenants hold one.
func TestCrossTenantStatus_KeyReadsTheRunOfItsOrigin(t *testing.T) {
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
	claimKeyFor(t, deps.Pool, foreignKey, testCluster, "zeta", "zeta/other")
	if resp := poll(foreignKey); resp.ReasonCode != "" || resp.RunID != "" || resp.State != CrossTenantStatePending {
		t.Fatalf("response = %+v, want the pending state", resp)
	}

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
	claimKeyFor(t, deps.Pool, bareKey, testCluster, "zeta", "zeta/other")
	assertKeyRefused(t, poll(bareKey), bareRunID, "platform")
}
