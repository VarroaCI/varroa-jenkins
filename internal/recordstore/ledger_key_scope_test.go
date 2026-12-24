package recordstore

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

// testKeyOwner is the tenant and cluster of every claim that
// newTestClaimRequest builds.
var testKeyOwner = intentKeyOwner{cluster: testCluster, tenant: testTenant}

// controllerClaim builds the claim of a controller with no cell role. Such a
// controller is its own cell and its own tenant "<namespace>/<name>".
func controllerClaim(cluster, name, intentKey, jobPath string) ClaimRequest {
	req := newTestClaimRequest(intentKey, 0)
	req.Cluster, req.Cell, req.CellInstance = cluster, name, "pod-"+cluster+"-"+name
	req.Tenant, req.JobPath = testNamespace+"/"+name, jobPath
	return req
}

// TestClaimOneKeyOfTwoTenantsGrantsEach asserts one cron or scm key gives one
// build to each tenant of each cluster that claims it: two controllers with
// the same job path, one controller name on two clusters, and one tenant name
// on two clusters. A repeat and a start mark act on the claimer's own row. A
// second run of the same tenant under the key stays a duplicate.
func TestClaimOneKeyOfTwoTenantsGrantsEach(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	ledger := NewLedger(pool, nil)
	ctx := context.Background()

	for name, claims := range map[string]func(key, job string) (ClaimRequest, ClaimRequest){
		"two controllers of one cluster": func(key, job string) (ClaimRequest, ClaimRequest) {
			return controllerClaim(testCluster, "east", key, job), controllerClaim(testCluster, "west", key, job)
		},
		"one controller name on two clusters": func(key, job string) (ClaimRequest, ClaimRequest) {
			return controllerClaim(testCluster, "north", key, job), controllerClaim("member-b", "north", key, job)
		},
		"one tenant name on two clusters": func(key, job string) (ClaimRequest, ClaimRequest) {
			a, b := newTestClaimRequest(key, 3), newTestClaimRequest(key, 5)
			a.JobPath, b.JobPath = testTenant+"/"+job, testTenant+"/"+job
			b.Cluster, b.CellInstance = "member-b", "pod-b"
			return a, b
		},
	} {
		for job, key := range map[string]string{
			"nightly": "cron:nightly:2026-12-24T02:00", "scm": "scm:scm:8d9c1f0",
		} {
			t.Run(name+"/"+job, func(t *testing.T) {
				// Every subtest needs a key of its own in the shared store.
				key := key + " " + name
				a, b := claims(key, job)
				for _, req := range []ClaimRequest{a, b, a, b} {
					resp := ledger.Claim(ctx, req)
					if resp.Decision != DecisionGranted || resp.RunID != req.RunID || resp.BuildNumber != 1 {
						t.Fatalf("claim of %s on %s = %+v, want build 1 of its own run", req.Tenant, req.Cluster, resp)
					}
				}
				assertIntentRowCount(t, db, key, 2)

				mustMark(t, ledger, b)
				var marked string
				if err := db.QueryRow(`SELECT string_agg(run_id::text, ',') FROM varroa.run_intents
					WHERE intent_key = $1 AND start_marked_at IS NOT NULL`, key).Scan(&marked); err != nil {
					t.Fatalf("read marked runs: %v", err)
				}
				if marked != b.RunID {
					t.Fatalf("marked runs = %s, want %s alone", marked, b.RunID)
				}

				second := a
				second.RunID = newTestUUIDv7String()
				if resp := ledger.Claim(ctx, second); resp.Decision != DecisionDuplicate || resp.RunID != a.RunID {
					t.Fatalf("second run of one tenant = %+v, want a duplicate of %s", resp, a.RunID)
				}
			})
		}
	}
}

// TestClaimKeyUsedUpByAnotherTenantStillGrants asserts a cell that claims the
// key of another tenant's build first takes nothing from it: the owner's
// claim is granted, also against its concurrency limit.
func TestClaimKeyUsedUpByAnotherTenantStillGrants(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	ledger := NewLedger(pool, nil)
	seedCapPolicy(t, db, capTenantLimitOne)

	for _, key := range []string{"cron:acme/app:2026-12-24T02:00", "upstream:" + newTestUUIDv7String() + ":s1"} {
		foreign := newTestClaimRequest(key, 0)
		foreign.Tenant, foreign.JobPath = "zeta", "zeta/other"
		mustGrant(t, ledger, foreign)

		own := newTestClaimRequest(key, 0)
		if resp := ledger.Claim(context.Background(), own); resp.Decision != DecisionGranted || resp.RunID != own.RunID {
			t.Fatalf("claim of %s after a foreign claim = %+v, want granted", key, resp)
		}
		assertIntentRowCount(t, db, key, 2)
		capConsumeIntent(t, db, own.RunID)
	}

	// The foreign row on the same cell name does not hold the slot of the
	// tenant that is at its limit.
	mustGrant(t, ledger, newTestClaimRequest("manual:"+newTestUUIDv7String(), 0))
	key := "cron:acme/app:2026-12-24T03:00"
	foreign := newTestClaimRequest(key, 0)
	foreign.Tenant, foreign.JobPath = "zeta", "zeta/other"
	mustGrant(t, ledger, foreign)
	if resp := ledger.Claim(context.Background(), newTestClaimRequest(key, 0)); resp.ReasonCode != ReasonCapped {
		t.Fatalf("claim above the limit = %+v, want %s", resp, ReasonCapped)
	}
}

// TestClaimFindsItsRunAfterAClusterMove asserts a repeat claim of a tenant
// that moved to another cluster finds its run there, and the new cluster's
// own row under the key does not hide it.
func TestClaimFindsItsRunAfterAClusterMove(t *testing.T) {
	t.Parallel()

	for name, rowOnNewCluster := range map[string]bool{"key unused on the new cluster": false, "key used on the new cluster": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pool, db := setupLedgerPool(t)
			ledger := NewLedger(pool, nil)
			req := newTestClaimRequest("scm:acme/app:8d9c1f0", 3)
			grant := mustGrant(t, ledger, req)
			want := 1
			if rowOnNewCluster {
				other := newTestClaimRequest(req.IntentKey, 1)
				other.Cluster = "member-b"
				mustGrant(t, ledger, other)
				want = 2
			}

			moved := req
			moved.Cluster, moved.CellInstance, moved.PlacementGeneration = "member-b", "pod-b", 4
			if resp := ledger.Claim(context.Background(), moved); resp.Decision != DecisionGranted ||
				resp.RunID != req.RunID || resp.BuildNumber != grant.BuildNumber {
				t.Fatalf("repeat after the move = %+v, want the grant of run %s", resp, req.RunID)
			}
			mustMark(t, ledger, moved)
			assertIntentRowCount(t, db, req.IntentKey, want)
		})
	}
}

// TestClaimRunOfAnotherTenantChangesNoRow asserts a claim that names the run
// identifier of another tenant, or of another key, answers no decision and
// leaves the stored intent as it was.
func TestClaimRunOfAnotherTenantChangesNoRow(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	ledger := NewLedger(pool, nil)
	req := newTestClaimRequest("manual:"+newTestUUIDv7String(), 0)
	mustGrant(t, ledger, req)
	before := snapshotStartedRun(t, db, req.IntentKey, req.RunID)

	foreign := req
	foreign.Tenant, foreign.CellInstance = "zeta", "pod-z"
	otherKey := req
	otherKey.IntentKey = "manual:" + newTestUUIDv7String()
	for name, claim := range map[string]ClaimRequest{"another tenant": foreign, "another key": otherKey} {
		if resp := ledger.Claim(context.Background(), claim); resp.Decision != "" || resp.Code != CodeInternal {
			t.Fatalf("claim under %s = %+v, want code %s and no decision", name, resp, CodeInternal)
		}
		assertStartedRunUnchanged(t, db, req.IntentKey, req.RunID, before)
	}
	if resp := ledger.Claim(context.Background(), startMarkOf(foreign)); resp.Decision == DecisionGranted {
		t.Fatalf("start mark of another tenant = %+v, want no grant", resp)
	}
	assertStartedRunUnchanged(t, db, req.IntentKey, req.RunID, before)
}

// TestExistingKeyDecisionNeverMovesTheRowOfAnotherTenant asserts a claim at a
// higher placement generation moves no unstarted intent of another tenant.
// Each tenant builds its own run. A claim of the same tenant still takes the
// intent over.
func TestExistingKeyDecisionNeverMovesTheRowOfAnotherTenant(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	ledger := NewLedger(pool, nil)
	key := "scm:acme/app:8d9c1f0"
	own := newTestClaimRequest(key, 1)
	mustGrant(t, ledger, own)
	owner := func(tenant string) string {
		t.Helper()
		var runID string
		if err := db.QueryRow(`SELECT run_id FROM varroa.run_intents WHERE intent_key = $1 AND tenant = $2`,
			key, tenant).Scan(&runID); err != nil {
			t.Fatalf("read the intent of %s: %v", tenant, err)
		}
		return runID
	}

	foreign := newTestClaimRequest(key, 9)
	foreign.Tenant, foreign.CellInstance = "zeta", "pod-z"
	if resp := mustGrant(t, ledger, foreign); resp.RunID != foreign.RunID {
		t.Fatalf("foreign claim = %+v, want its own run %s", resp, foreign.RunID)
	}
	if a, z := owner(testTenant), owner("zeta"); a != own.RunID || z != foreign.RunID {
		t.Fatalf("intents = %s and %s, want %s and %s", a, z, own.RunID, foreign.RunID)
	}

	next := newTestClaimRequest(key, 2)
	next.CellInstance = "pod-b"
	mustGrant(t, ledger, next)
	if a, z := owner(testTenant), owner("zeta"); a != next.RunID || z != foreign.RunID {
		t.Fatalf("intents after the own transfer = %s and %s, want %s and %s", a, z, next.RunID, foreign.RunID)
	}
	assertIntentRowCount(t, db, key, 2)
}

// TestMarkStartTxReadsTheOwnTenantAlone asserts a start mark acts on the
// intent of its own tenant. With only a row of another tenant under the key,
// it answers INVALID_KEY and names no foreign run.
func TestMarkStartTxReadsTheOwnTenantAlone(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	ledger := NewLedger(pool, nil)
	key := "cron:acme/app:2026-12-24T02:00"
	foreign := newTestClaimRequest(key, 0)
	foreign.Tenant = "zeta"
	mustGrant(t, ledger, foreign)

	own := newTestClaimRequest(key, 0)
	if resp := ledger.Claim(context.Background(), startMarkOf(own)); resp.Decision != DecisionVetoed ||
		resp.ReasonCode != ReasonInvalidKey || resp.RunID == foreign.RunID {
		t.Fatalf("start mark with no own intent = %+v, want %s", resp, ReasonInvalidKey)
	}

	mustGrant(t, ledger, own)
	if resp := mustMark(t, ledger, own); resp.RunID != own.RunID {
		t.Fatalf("start mark = %+v, want run %s", resp, own.RunID)
	}
	var marked string
	if err := db.QueryRow(`SELECT tenant FROM varroa.run_intents
		WHERE intent_key = $1 AND start_marked_at IS NOT NULL`, key).Scan(&marked); err != nil {
		t.Fatalf("read the marked intent: %v", err)
	}
	if marked != testTenant {
		t.Fatalf("marked intent belongs to %s, want %s", marked, testTenant)
	}
}

// TestAcceptedTriggerIgnoresTheKeyOfAnotherTenant asserts an accepted trigger
// stays QUEUED while only another tenant's run holds its key, and turns
// DUPLICATE for a run of its own tenant.
func TestAcceptedTriggerIgnoresTheKeyOfAnotherTenant(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	ledger := NewLedger(pool, nil)
	g := NewIngester(pool, nil, nil)
	key := "cron:acme/app:2026-12-24T02:00"

	foreign := newTestClaimRequest(key, 0)
	foreign.Tenant = "zeta"
	mustGrant(t, ledger, foreign)
	for i, want := range []string{StatusQueued, StatusDuplicate} {
		if i == 1 {
			mustGrant(t, ledger, newTestClaimRequest(key, 0))
		}
		runID := newTestUUIDv7String()
		mustApply(t, g, newTriggerAcceptedEnvelope(t, runID, key))
		var status string
		if err := db.QueryRow(`SELECT status FROM varroa.runs WHERE run_id = $1`, runID).Scan(&status); err != nil {
			t.Fatalf("read status: %v", err)
		}
		if status != want {
			t.Fatalf("status = %s, want %s", status, want)
		}
	}
}

// TestRejectedTriggerKeepsTheMarkerOfAnotherTenant asserts a failed trigger
// clears the re-fire marker of its own tenant's intent alone.
func TestRejectedTriggerKeepsTheMarkerOfAnotherTenant(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	key := "cron:acme/app:2026-12-24T02:00"
	seedRefireIntent(t, db, key, refireDeadInstance, "")
	if _, err := db.Exec(`UPDATE varroa.run_intents SET tenant = 'zeta', refired_at = now(), refire_attempts = 1`); err != nil {
		t.Fatalf("mark the foreign intent: %v", err)
	}

	ingestRejectedTrigger(t, pool, nil, uuid.Must(uuid.NewV7()), key, reasonTriggerRejected, 401)
	if refiredAt(t, db, key) == nil {
		t.Fatal("the failed trigger cleared the marker of another tenant")
	}
}

// TestListRunsCauseReadsTheOwnIntent asserts the cause filter joins a run to
// the intent of its own tenant, so one key of two tenants gives one row each.
func TestListRunsCauseReadsTheOwnIntent(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	ledger := NewLedger(pool, nil)
	g := NewIngester(pool, nil, nil)
	key := "cron:acme/app:2026-12-24T02:00"

	foreign := newTestClaimRequest(key, 0)
	foreign.Tenant, foreign.Cause = "zeta", "TimerTrigger"
	mustGrant(t, ledger, foreign)
	own := newTestClaimRequest(key, 0)
	own.Cause = "TimerTrigger"
	mustGrant(t, ledger, own)
	mustApply(t, g, newTestEnvelope(t, parseTestUUID(t, own.RunID), key, KindRunStarted, RunStartedPayload{}))

	page, err := NewReader(pool).ListRuns(context.Background(),
		RunQuery{Cluster: testCluster, Tenant: testTenant, Cause: "TimerTrigger", Limit: 10})
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(page.Runs) != 1 || page.Runs[0].RunID != own.RunID {
		t.Fatalf("runs = %+v, want run %s once", page.Runs, own.RunID)
	}
}

// TestRunIntentsTenantKeyMigration applies migration 00055 on a table with a
// row, checks the scope of the new primary key, and reverses the migration.
// The down step keeps the oldest intent of each key.
func TestRunIntentsTenantKeyMigration(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db, err := sql.Open("pgx", emptyTestDB(t))
	if err != nil {
		t.Fatalf("open test connection: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(ctx, "CREATE SCHEMA varroa"); err != nil {
		t.Fatalf("create schema varroa: %v", err)
	}
	insert := func(cluster, tenant string, at time.Time) error {
		_, err := db.ExecContext(ctx, `
			INSERT INTO varroa.run_intents (intent_key, run_id, created_at, cluster, namespace, tenant, job_path, state)
			VALUES ('cron:nightly:2026-12-24T02:00', $1, $2, $3, 'ci', $4, 'nightly', 'GRANTED')
		`, uuid.Must(uuid.NewV7()), at, cluster, tenant)
		return err
	}
	base := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)

	migrateTo(t, db, 54)
	if err := insert("core", "ci/east", base.Add(time.Minute)); err != nil {
		t.Fatalf("insert before the migration: %v", err)
	}
	migrateTo(t, db, 55)
	for _, owner := range [][2]string{{"core", "ci/west"}, {"member-b", "ci/east"}} {
		if err := insert(owner[0], owner[1], base); err != nil {
			t.Fatalf("insert the key for %v: %v", owner, err)
		}
		base = base.Add(2 * time.Minute)
	}
	if err := insert("core", "ci/east", base); err == nil {
		t.Fatal("the new primary key accepts a second row of one tenant and cluster")
	}

	goosePackageMu.Lock()
	goose.SetTableName("varroa.goose_db_version")
	err = goose.DownTo(db, migrationsDir, 54)
	goosePackageMu.Unlock()
	if err != nil {
		t.Fatalf("reverse migration 00055: %v", err)
	}
	assertInt(ctx, t, db, 1, "SELECT count(*) FROM varroa.run_intents", "intents after the down step")
	assertInt(ctx, t, db, 1, "SELECT count(*) FROM varroa.run_intents WHERE tenant = 'ci/west'", "oldest intent after the down step")
	if err := insert("core", "ci/north", base); err == nil {
		t.Fatal("the reversed primary key accepts one key for two tenants")
	}
}
