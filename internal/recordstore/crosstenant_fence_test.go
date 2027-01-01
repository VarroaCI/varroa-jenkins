package recordstore

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
)

// fenceTenantCreatedAt is the creation time of the present Tenant object in
// the run fence tests. Its fence instant is the end of that second, so the
// value is a whole second. The tests store runs around it, so it follows the
// present time and not a fixed month: a test database has partitions only
// around the present month.
var fenceTenantCreatedAt = time.Now().UTC().Truncate(time.Second).Add(-72 * time.Hour)

// seedLivePlacementCreatedAt inserts one live placement row (generation 1)
// of tenant on cluster, with policy and a tenant creation time. A zero
// created stores NULL.
func seedLivePlacementCreatedAt(t *testing.T, db *sql.DB, cluster, tenant, policyJSON string, created time.Time) {
	t.Helper()
	if _, err := db.Exec(`
		INSERT INTO varroa.tenant_placements (cluster, tenant, namespace, cell, generation, policy, tenant_created_at)
		VALUES ($1, $2, $3, $4, 1, $5::jsonb, $6)
	`, cluster, tenant, "ns-"+tenant, "cell-"+tenant, policyJSON, nullableTime(created)); err != nil {
		t.Fatalf("seed live placement: %v", err)
	}
}

// seedFencedIntent inserts one run_intents row of tenant and jobPath whose
// run id and created_at carry the time at, and answers the run id.
func seedFencedIntent(t *testing.T, db *sql.DB, tenant, jobPath, intentKey string, at time.Time) string {
	t.Helper()
	runID := runIDAt(t, at)
	if _, err := db.Exec(`
		INSERT INTO varroa.run_intents (intent_key, run_id, created_at, cluster, namespace, tenant, job_path, cell, placement_generation, state)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 1, 'GRANTED')
	`, intentKey, runID, at, testCluster, "ns-"+tenant, tenant, jobPath, "cell-"+tenant); err != nil {
		t.Fatalf("seed intent: %v", err)
	}
	return runID.String()
}

// seedSuccessRunAt inserts one COMPLETED, SUCCESS runs row of tenant and
// jobPath created at at.
func seedSuccessRunAt(t *testing.T, db *sql.DB, tenant, jobPath string, at time.Time) uuid.UUID {
	t.Helper()
	runID := runIDAt(t, at)
	if _, err := db.Exec(`
		INSERT INTO varroa.runs (run_id, created_at, intent_key, cluster, namespace, cell, tenant, job_path, status, result)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'COMPLETED', 'SUCCESS')
	`, runID, at, "manual:"+runID.String(), testCluster, "ns-"+tenant, "cell-"+tenant, tenant, jobPath); err != nil {
		t.Fatalf("seed success run: %v", err)
	}
	return runID
}

// runIDAt answers a UUIDv7 whose millisecond time is at.
func runIDAt(t *testing.T, at time.Time) uuid.UUID {
	t.Helper()
	id := uuid.Must(uuid.NewV7())
	ms := uint64(at.UnixMilli())
	for i := 0; i < 6; i++ {
		id[i] = byte(ms >> (40 - 8*uint(i)))
	}
	return id
}

// TestCrossTenantRunFence_ReadsTheNewestLiveRow asserts the fence instant
// is the end of the creation second of the newest live row of the name. A
// torn-down row, a row with no creation time, and another name add nothing.
func TestCrossTenantRunFence_ReadsTheNewestLiveRow(t *testing.T) {
	t.Parallel()

	deps, db := statusTestDeps(t)
	ctx := context.Background()

	fence, err := crossTenantRunFence(ctx, deps.Pool, "payments")
	if err != nil || !fence.IsZero() {
		t.Fatalf("fence with no row = %v, %v; want zero, nil", fence, err)
	}

	seedLivePlacementCreatedAt(t, db, testCluster, "payments", `{}`, time.Time{})
	fence, err = crossTenantRunFence(ctx, deps.Pool, "payments")
	if err != nil || !fence.IsZero() {
		t.Fatalf("fence with no creation time = %v, %v; want zero, nil", fence, err)
	}

	seedLivePlacementCreatedAt(t, db, "member-b", "payments", `{}`, fenceTenantCreatedAt.Add(500*time.Millisecond))
	if _, err := db.Exec(`
		INSERT INTO varroa.tenant_placements (cluster, tenant, namespace, cell, generation, tenant_created_at)
		VALUES ('member-c', 'payments', 'ns', 'cell', 0, $1)
	`, fenceTenantCreatedAt.Add(time.Hour)); err != nil {
		t.Fatalf("seed torn-down row: %v", err)
	}
	seedLivePlacementCreatedAt(t, db, testCluster, "other", `{}`, fenceTenantCreatedAt.Add(2*time.Hour))

	fence, err = crossTenantRunFence(ctx, deps.Pool, "payments")
	if err != nil {
		t.Fatalf("crossTenantRunFence: %v", err)
	}
	if want := fenceTenantCreatedAt.Add(time.Second); !fence.Equal(want) {
		t.Fatalf("fence = %v, want %v", fence, want)
	}
}

// TestCrossTenantLastSuccessful_SkipsARunOfAnEarlierTenantObject asserts
// lastSuccessful and the build cache restore of the tenant's own job read
// no run created before the fence of the present Tenant object.
func TestCrossTenantLastSuccessful_SkipsARunOfAnEarlierTenantObject(t *testing.T) {
	t.Parallel()

	deps, db := statusTestDeps(t)
	seedLivePlacementCreatedAt(t, db, testCluster, "payments", `{}`, fenceTenantCreatedAt)
	seedSuccessRunAt(t, db, "payments", "payments/release", fenceTenantCreatedAt.Add(-time.Hour))
	seedSuccessRunAt(t, db, "payments", "payments/release", fenceTenantCreatedAt.Add(300*time.Millisecond))

	req := CrossTenantRequest{
		Cluster: testCluster, Namespace: "ns-payments", Cell: "cell-payments", PlacementGeneration: 1,
		CallerTenant: "payments", TargetTenant: "payments", JobPath: "release",
	}
	resp, err := handleCrossTenantLastSuccessful(context.Background(), deps, req)
	if err != nil {
		t.Fatalf("handleCrossTenantLastSuccessful: %v", err)
	}
	if resp.ReasonCode != "" || resp.RunID != "" {
		t.Fatalf("response = %+v, want no run: both runs are older than the fence", resp)
	}

	fresh := seedSuccessRunAt(t, db, "payments", "payments/release", fenceTenantCreatedAt.Add(time.Hour))
	resp, err = handleCrossTenantLastSuccessful(context.Background(), deps, req)
	if err != nil {
		t.Fatalf("handleCrossTenantLastSuccessful: %v", err)
	}
	if resp.RunID != fresh.String() {
		t.Fatalf("run_id = %q, want the run of the present object %q", resp.RunID, fresh)
	}
}

// TestCrossTenantLastSuccessful_ExportReadTakesTheSourceFence asserts a
// legal read of another tenant's export reads the runs of the present
// object of the source tenant, and only those.
func TestCrossTenantLastSuccessful_ExportReadTakesTheSourceFence(t *testing.T) {
	t.Parallel()

	deps, db := statusTestDeps(t)
	seedLivePlacementCreatedAt(t, db, testCluster, "alpha", `{}`, fenceTenantCreatedAt.Add(24*time.Hour))
	seedLivePlacementCreatedAt(t, db, testCluster, "platform",
		`{"exports":[{"job":"release","callers":["alpha"]}]}`, fenceTenantCreatedAt)
	seedSuccessRunAt(t, db, "platform", "platform/release", fenceTenantCreatedAt.Add(-time.Minute))
	fresh := seedSuccessRunAt(t, db, "platform", "platform/release", fenceTenantCreatedAt.Add(time.Minute))
	seedSuccessRunAt(t, db, "platform", "platform/release", fenceTenantCreatedAt.Add(-time.Hour))

	resp, err := handleCrossTenantLastSuccessful(context.Background(), deps, CrossTenantRequest{
		Cluster: testCluster, Namespace: "ns-alpha", Cell: "cell-alpha", PlacementGeneration: 1,
		CallerTenant: "alpha", TargetTenant: "platform", JobPath: "release",
	})
	if err != nil {
		t.Fatalf("handleCrossTenantLastSuccessful: %v", err)
	}
	if resp.ReasonCode != "" || resp.RunID != fresh.String() {
		t.Fatalf("response = %+v, want run %s: the fence of the caller must not apply", resp, fresh)
	}
}

// TestCrossTenantRunReads_AnswerAFencedRunAsMissing asserts the status, the
// artifact list, and the artifact URL answer a run of an earlier Tenant
// object as a missing run, and still answer a run of the present object.
func TestCrossTenantRunReads_AnswerAFencedRunAsMissing(t *testing.T) {
	t.Parallel()

	deps, db := statusTestDeps(t)
	deps.Blob = &fakeCrossTenantBlobSigner{url: "https://signed.example/build.log"}
	seedLivePlacementCreatedAt(t, db, testCluster, "payments", `{}`, fenceTenantCreatedAt)
	old := seedFencedIntent(t, db, "payments", "payments/release", "cron:old", fenceTenantCreatedAt.Add(-time.Hour))
	fresh := seedFencedIntent(t, db, "payments", "payments/release", "cron:fresh", fenceTenantCreatedAt.Add(time.Hour))
	seedCrossTenantArtifact(t, db, old, "blobs/old.tar")
	seedCrossTenantArtifact(t, db, fresh, "blobs/fresh.tar")

	ctx := context.Background()
	base := CrossTenantRequest{
		Cluster: testCluster, Namespace: "ns-payments", Cell: "cell-payments", PlacementGeneration: 1,
		CallerTenant: "payments",
	}
	byRun := func(runID string) CrossTenantRequest {
		req := base
		req.RunID = runID
		req.Path = crossTenantTestArtifactPath
		return req
	}

	for name, handle := range map[string]func(context.Context, CrossTenantDeps, CrossTenantRequest) (CrossTenantResponse, error){
		"status":        handleCrossTenantStatus,
		"artifact_list": handleCrossTenantArtifactList,
		"artifact_url":  handleCrossTenantArtifactURL,
	} {
		resp, err := handle(ctx, deps, byRun(old))
		if err != nil {
			t.Fatalf("%s of the old run: %v", name, err)
		}
		if resp.Code != CodeNotFound {
			t.Fatalf("%s of the old run = %+v, want code %s", name, resp, CodeNotFound)
		}
		resp, err = handle(ctx, deps, byRun(fresh))
		if err != nil {
			t.Fatalf("%s of the fresh run: %v", name, err)
		}
		if resp.Code != "" || resp.ReasonCode != "" {
			t.Fatalf("%s of the fresh run = %+v, want an answer", name, resp)
		}
	}

	byKey := base
	byKey.IntentKey = "cron:old"
	resp, err := handleCrossTenantStatus(ctx, deps, byKey)
	if err != nil {
		t.Fatalf("status by the old intent key: %v", err)
	}
	if resp.State != CrossTenantStatePending || resp.RunID != "" {
		t.Fatalf("status by the old intent key = %+v, want pending with no run", resp)
	}
}

// TestCrossTenantRunReads_NoCreationTimeAppliesNoFence asserts a placement
// row with no tenant creation time, such as a row from before the upgrade,
// hides no run.
func TestCrossTenantRunReads_NoCreationTimeAppliesNoFence(t *testing.T) {
	t.Parallel()

	deps, db := statusTestDeps(t)
	seedLivePlacementCreatedAt(t, db, testCluster, "payments", `{}`, time.Time{})
	old := seedFencedIntent(t, db, "payments", "payments/release", "cron:old", fenceTenantCreatedAt.Add(-time.Hour))

	resp, err := handleCrossTenantStatus(context.Background(), deps, CrossTenantRequest{
		Cluster: testCluster, Namespace: "ns-payments", Cell: "cell-payments", PlacementGeneration: 1,
		CallerTenant: "payments", RunID: old,
	})
	if err != nil {
		t.Fatalf("handleCrossTenantStatus: %v", err)
	}
	if resp.Code != "" || resp.RunID != old {
		t.Fatalf("response = %+v, want run %s", resp, old)
	}
}
