package recordstore

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// rehomeFixture is one varroa.build call of alpha/caller for platform/release,
// whose home slot is 1 of 3.
type rehomeFixture struct {
	t         *testing.T
	deps      CrossTenantDeps
	db        *sql.DB
	callerRun string
	key       string
}

func newRehomeFixture(t *testing.T) *rehomeFixture {
	t.Helper()
	deps, db := buildTestDeps(t)
	callerRun := uuid.Must(uuid.NewV7())
	insertCallerIntent(t, db, callerRun, "alpha", "alpha/caller")
	seedGrantPlacement(t, db, testCluster, "platform", "cells", "cell-0", 1,
		`{"exports":[{"job":"release","callers":["alpha"]}]}`)
	fx := &rehomeFixture{t: t, deps: deps, db: db, callerRun: callerRun.String(), key: "upstream:" + callerRun.String() + ":s1"}
	fx.setHomeCell("cell-1")
	return fx
}

// setHomeCell puts the home slot of platform/release on cell. An empty cell
// leaves the slot with no member.
func (fx *rehomeFixture) setHomeCell(cell string) {
	fx.t.Helper()
	members := []member{activeMember("cell-0", 0, "i0"), activeMember("cell-2", 2, "i2")}
	if cell != "" {
		members = append(members, activeMember(cell, 1, "i-"+cell))
	}
	setPlacementMembers(fx.t, fx.db, "platform", members, map[string]int32{"platform/release": 1})
}

func (fx *rehomeFixture) build() CrossTenantResponse {
	fx.t.Helper()
	req := originBuildRequest(fx.callerRun)
	req.TargetTenant = "platform"
	resp, err := handleCrossTenantBuild(context.Background(), fx.deps, req)
	if err != nil {
		fx.t.Fatalf("handleCrossTenantBuild: %v", err)
	}
	return resp
}

func (fx *rehomeFixture) status() CrossTenantResponse {
	fx.t.Helper()
	resp, err := handleCrossTenantStatus(context.Background(), fx.deps, CrossTenantRequest{
		Cluster: testCluster, Namespace: "ns-a", Cell: "cell-a", CallerTenant: "alpha", PlacementGeneration: 1, IntentKey: fx.key,
	})
	if err != nil {
		fx.t.Fatalf("handleCrossTenantStatus: %v", err)
	}
	return resp
}

// wantPending asserts each answer is the pending state with no reason.
func (fx *rehomeFixture) wantPending(when string, answers ...CrossTenantResponse) {
	fx.t.Helper()
	for _, resp := range answers {
		if resp.ReasonCode != "" || resp.State != CrossTenantStatePending {
			fx.t.Fatalf("%s: response = %+v, want the pending state", when, resp)
		}
	}
}

func nextAction(t *testing.T, actions <-chan LedgerAction) LedgerAction {
	t.Helper()
	select {
	case a := <-actions:
		return a
	case <-time.After(3 * time.Second):
		t.Fatal("no ledger action")
		return LedgerAction{}
	}
}

// TestCrossTenantBuild_RepeatFollowsTheHomeUnderOneRun asserts a status poll
// answers NOT_READY only after the target job left the cell of its trigger. The
// repeated build call then triggers the new cell under the same run
// identifier. A repeat with an unchanged home publishes nothing.
func TestCrossTenantBuild_RepeatFollowsTheHomeUnderOneRun(t *testing.T) {
	t.Parallel()

	fx := newRehomeFixture(t)
	actions := subscribeLedgerActions(t, fx.deps)
	fx.wantPending("first call", fx.build())
	first := nextAction(t, actions)
	if first.Controller != "cell-1" {
		t.Fatalf("first action = %+v, want cell-1", first)
	}
	fx.wantPending("unchanged home", fx.status(), fx.build())
	assertNoLedgerAction(t, actions)

	for _, cell := range []string{"", "cell-3"} {
		fx.setHomeCell(cell)
		resp := fx.status()
		if resp.ReasonCode != ReasonNotReady || strings.Contains(resp.Message, "platform") {
			t.Fatalf("status with home %q = %+v, want NOT_READY that names no tenant", cell, resp)
		}
	}
	fx.wantPending("moved home", fx.build())
	second := nextAction(t, actions)
	if second.Controller != "cell-3" || second.RunID != first.RunID || second.IntentKey != first.IntentKey {
		t.Fatalf("second action = %+v, want run %s on cell-3", second, first.RunID)
	}
	fx.wantPending("after the repeat", fx.status())

	claim := newTestClaimRequest(second.IntentKey, 1)
	claim.RunID, claim.Tenant, claim.JobPath = second.RunID, "platform", second.JobPath
	mustGrant(t, NewLedger(fx.deps.Pool, nil), claim)
	fx.setHomeCell("cell-4")
	for name, resp := range map[string]CrossTenantResponse{"status": fx.status(), "build": fx.build()} {
		if resp.ReasonCode != "" || resp.RunID != first.RunID {
			t.Fatalf("%s after the claim = %+v, want run %s", name, resp, first.RunID)
		}
	}
	assertNoLedgerAction(t, actions)
}

// TestCrossTenantBuild_RepeatAnswersAFailedTrigger asserts a repeated call
// answers the run whose trigger the target refused. It starts no other run,
// also after the home of the job moved.
func TestCrossTenantBuild_RepeatAnswersAFailedTrigger(t *testing.T) {
	t.Parallel()

	fx := newRehomeFixture(t)
	actions := subscribeLedgerActions(t, fx.deps)
	fx.build()
	first := nextAction(t, actions)
	ingestBackstopFailure(t, NewIngester(fx.deps.Pool, nil, nil), first, reasonTriggerUnreachable)
	if _, err := fx.db.Exec(`UPDATE varroa.runs SET tenant = 'platform' WHERE run_id = $1`, first.RunID); err != nil {
		t.Fatalf("set the tenant of the failed run: %v", err)
	}

	fx.setHomeCell("cell-3")
	for name, resp := range map[string]CrossTenantResponse{"status": fx.status(), "build": fx.build()} {
		if resp.RunID != first.RunID || resp.State != CrossTenantStateCompleted ||
			resp.Result == nil || *resp.Result != ResultTriggerFailed || resp.TriggerReasonCode != reasonTriggerUnreachable {
			t.Fatalf("%s = %+v, want the failed run %s", name, resp, first.RunID)
		}
	}
	assertNoLedgerAction(t, actions)
}

// TestCrossTenantStatus_ReadsAnInterruptedQueuedRun asserts a caller reads the
// end of a target run that Jenkins queued and whose cell died before the first
// claim. The run holds no intent. A repeated call answers that run and starts
// no other run, also after the home of the job moved.
func TestCrossTenantStatus_ReadsAnInterruptedQueuedRun(t *testing.T) {
	t.Parallel()

	fx := newRehomeFixture(t)
	ctx := context.Background()
	actions := subscribeLedgerActions(t, fx.deps)
	fx.build()
	first := nextAction(t, actions)
	accepted := alphaEnvelope(t, first.RunID, first.IntentKey, KindRunTriggerAccepted, "cell-1", "i-cell-1",
		time.Now(), map[string]any{"http_status": 201})
	accepted.Cluster, accepted.Namespace, accepted.Tenant, accepted.JobPath = testCluster, "cells", "platform", first.JobPath
	if _, err := NewIngester(fx.deps.Pool, nil, nil).Apply(ctx, accepted); err != nil {
		t.Fatalf("apply the accept: %v", err)
	}
	fx.wantPending("queued with no claim", fx.status())

	candidates, err := selectCandidatesForTenant(ctx, fx.deps.Pool, testCluster, "platform")
	if err != nil || len(candidates) != 1 {
		t.Fatalf("candidates = %+v, %v; want the queued run", candidates, err)
	}
	changed, err := markInterrupted(ctx, fx.deps.Pool, candidates[0], ReasonCellLost, time.Now(), "")
	if err != nil || !changed {
		t.Fatalf("markInterrupted = %v, %v; want a mark", changed, err)
	}

	for _, cell := range []string{"cell-1", "cell-3"} {
		fx.setHomeCell(cell)
		for name, resp := range map[string]CrossTenantResponse{"status": fx.status(), "build": fx.build()} {
			if resp.ReasonCode != "" || resp.RunID != first.RunID || resp.State != CrossTenantStateInterrupted {
				t.Fatalf("%s with home %s = %+v, want the interrupted run %s", name, cell, resp, first.RunID)
			}
		}
	}
	assertNoLedgerAction(t, actions)

	owners, err := readIntentKeyOwners(ctx, fx.deps.Pool, fx.key)
	if err != nil || len(owners) != 1 || owners[0].tenant != "platform" {
		t.Fatalf("owners = %+v, %v; want platform", owners, err)
	}
}

// TestCrossTenantStatus_RowOfAnEarlierVersionStaysPending asserts a poll reads
// no loss from an origin row that names no run.
func TestCrossTenantStatus_RowOfAnEarlierVersionStaysPending(t *testing.T) {
	t.Parallel()

	fx := newRehomeFixture(t)
	recordTestOrigin(t, fx.deps.Pool, fx.key, testCluster, "platform", "platform/release")
	if _, err := fx.db.Exec(`UPDATE varroa.upstream_origins SET run_id = NULL`); err != nil {
		t.Fatalf("clear run id: %v", err)
	}
	fx.wantPending("row with no run", fx.status())
}
