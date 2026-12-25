package recordstore

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// fanoutHomeKeyJob is the subscriber job path of every test in this file.
const fanoutHomeKeyJob = "beta/" + fanoutSubscriberJob

// newRefireFixture seeds one granted subscriber on the tenant beta, whose
// home slot is 1 of 3.
func newRefireFixture(t *testing.T) *fanoutTestFixture {
	t.Helper()
	fx := newFanoutFixture(t)
	fx.setExports([]string{"beta"})
	seedGrantPlacement(t, fx.db, testCluster, "beta", "cells", "cell-0", 1, "{}")
	fx.setHomeCell("")
	fx.seedSubscriber(testCluster, "beta", false)
	return fx
}

// setHomeCell puts the subscriber's home slot on cell. An empty cell leaves
// the slot with no member.
func (fx *fanoutTestFixture) setHomeCell(cell string) {
	fx.t.Helper()
	members := []member{activeMember("cell-0", 0, "i0"), activeMember("cell-2", 2, "i2")}
	if cell != "" {
		members = append(members, activeMember(cell, 1, "i-"+cell))
	}
	setPlacementMembers(fx.t, fx.db, "beta", members, map[string]int32{fanoutHomeKeyJob: 1})
}

// fanOut runs the fan-out of the fixture's producer over conn.
func (fx *fanoutTestFixture) fanOut(conn *bus.Conn) {
	fx.t.Helper()
	deps := fx.deps(nil)
	deps.Conn = conn
	if err := RunUpstreamFanout(context.Background(), deps, fx.producer, time.Now(), nil); err != nil {
		fx.t.Fatalf("RunUpstreamFanout: %v", err)
	}
}

// refire runs the re-fire step as a round does that starts after the delay,
// and answers its published count.
func (fx *fanoutTestFixture) refire(after time.Duration) int {
	fx.t.Helper()
	n, err := refireFanoutTriggers(context.Background(), fx.pool, fx.conn, nil, nil, time.Now().Add(after), slog.Default())
	if err != nil {
		fx.t.Fatalf("refireFanoutTriggers: %v", err)
	}
	return n
}

// nextTrigger waits for one trigger_run action to cell.
func nextTrigger(t *testing.T, actions <-chan LedgerAction, cell string) LedgerAction {
	t.Helper()
	select {
	case a := <-actions:
		if a.Kind != LedgerActionTriggerRun || a.Namespace != "cells" || a.Controller != cell || a.JobPath != fanoutHomeKeyJob {
			t.Fatalf("action = %+v, want a trigger_run of %s to cells/%s", a, fanoutHomeKeyJob, cell)
		}
		return a
	case <-time.After(3 * time.Second):
		t.Fatalf("no trigger_run action to %s", cell)
		return LedgerAction{}
	}
}

// TestBackstopRound_PublishesAFanoutThatFoundNoCell asserts a trigger whose
// home slot held no cell waits, and that one backstop round publishes it one
// time when the slot holds a cell.
func TestBackstopRound_PublishesAFanoutThatFoundNoCell(t *testing.T) {
	t.Parallel()

	fx := newRefireFixture(t)
	received := subscribeCancelActions(t, fx.conn, 8)
	fx.fanOut(fx.conn)
	if n := fx.refire(2 * time.Minute); n != 0 {
		t.Fatalf("published with no cell = %d, want 0", n)
	}
	assertNoLedgerAction(t, received)

	mp, reader := newTestMeterProvider(t)
	metrics, err := NewUpstreamFanoutMetrics(mp)
	if err != nil {
		t.Fatalf("new fan-out metrics: %v", err)
	}
	fx.setHomeCell("cell-1")
	// The round recomputes the home map first, so read the home it leaves.
	if _, err := RefreshJobHomes(context.Background(), fx.pool, nil, nil); err != nil {
		t.Fatalf("RefreshJobHomes: %v", err)
	}
	home, err := resolveJobHome(context.Background(), fx.pool, testCluster, "beta", fanoutHomeKeyJob)
	if err != nil {
		t.Fatalf("resolveJobHome: %v", err)
	}
	for range 2 {
		if _, err := RunBackstopRound(context.Background(), fx.pool, fx.conn, BackstopConfig{
			Now:           func() time.Time { return time.Now().Add(2 * time.Minute) },
			FanoutMetrics: metrics,
		}); err != nil {
			t.Fatalf("RunBackstopRound: %v", err)
		}
	}
	action := nextTrigger(t, received, home.Cell)
	if action.Actor != upstreamFanoutActorPrefix+fanoutProducerTenant || action.RunID == "" {
		t.Fatalf("action = %+v, want the producer's actor and a run id", action)
	}
	assertNoLedgerAction(t, received)
	if got := fanoutMetricSum(t, reader, "recorder_upstream_fanout_total", nil); got != 1 {
		t.Fatalf("published metric = %d, want 1", got)
	}
}

// TestRefireFanout_FollowsTheHomeUnderOneRun asserts a trigger is published
// again only after its home moved to another cell, each time under the same
// run identifier and key, and never after a claim.
func TestRefireFanout_FollowsTheHomeUnderOneRun(t *testing.T) {
	t.Parallel()

	fx := newRefireFixture(t)
	fx.setHomeCell("cell-1")
	received := subscribeCancelActions(t, fx.conn, 8)
	fx.fanOut(fx.conn)
	first := nextTrigger(t, received, "cell-1")

	// The command waits for an unchanged home, and an empty slot has no
	// address.
	if n := fx.refire(time.Hour); n != 0 {
		t.Fatalf("published to an unchanged home = %d, want 0", n)
	}
	fx.setHomeCell("")
	if n := fx.refire(time.Hour); n != 0 {
		t.Fatalf("published to an empty slot = %d, want 0", n)
	}

	fx.setHomeCell("cell-3")
	if n := fx.refire(time.Hour); n != 1 {
		t.Fatalf("published after the move = %d, want 1", n)
	}
	second := nextTrigger(t, received, "cell-3")
	if second.RunID != first.RunID || second.IntentKey != first.IntentKey || second.Actor != first.Actor {
		t.Fatalf("second action = %+v, want the run, key, and actor of %+v", second, first)
	}

	claim := newTestClaimRequest(first.IntentKey, 1)
	claim.RunID, claim.Tenant, claim.JobPath = first.RunID, "beta", fanoutHomeKeyJob
	mustGrant(t, NewLedger(fx.pool, nil), claim)
	fx.setHomeCell("cell-4")
	if n := fx.refire(time.Hour); n != 0 {
		t.Fatalf("published after the claim = %d, want 0", n)
	}
	assertNoLedgerAction(t, received)
}

// TestRefireFanout_PublishesAFailedPublish asserts a trigger whose publish
// failed goes out on a later round.
func TestRefireFanout_PublishesAFailedPublish(t *testing.T) {
	t.Parallel()

	fx := newRefireFixture(t)
	fx.setHomeCell("cell-1")
	received := subscribeCancelActions(t, fx.conn, 8)
	closed := newTestActionConn(t)
	closed.Close()
	fx.fanOut(closed)

	if n := fx.refire(2 * time.Minute); n != 1 {
		t.Fatalf("published = %d, want 1", n)
	}
	nextTrigger(t, received, "cell-1")
	assertNoLedgerAction(t, received)
}

// TestRefireFanout_LeavesASettledTrigger asserts the step publishes nothing
// for a trigger that is too young, that expired, that has a runs row, that an
// earlier version wrote, or that a varroa.build call made.
func TestRefireFanout_LeavesASettledTrigger(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		after  time.Duration
		settle func(t *testing.T, fx *fanoutTestFixture)
	}{
		"too young": {after: 30 * time.Second},
		"expired":   {after: 25 * time.Hour},
		"a failed trigger answered": {after: time.Hour, settle: func(t *testing.T, fx *fanoutTestFixture) {
			var a LedgerAction
			if err := fx.db.QueryRow(`SELECT run_id, intent_key FROM varroa.upstream_origins`).Scan(&a.RunID, &a.IntentKey); err != nil {
				t.Fatalf("read origin: %v", err)
			}
			a.Namespace, a.Controller, a.JobPath = "cells", "cell-9", fanoutHomeKeyJob
			ingestBackstopFailure(t, NewIngester(fx.pool, nil, nil), a, reasonTriggerUnreachable)
		}},
		"a queued run of a lost cell ended": {after: time.Hour, settle: func(t *testing.T, fx *fanoutTestFixture) {
			req := newTestClaimRequest("", 0)
			if err := fx.db.QueryRow(`SELECT run_id, intent_key FROM varroa.upstream_origins`).Scan(&req.RunID, &req.IntentKey); err != nil {
				t.Fatalf("read origin: %v", err)
			}
			seedAcceptedRunRow(t, fx.db, req)
			if _, err := fx.db.Exec(`UPDATE varroa.runs SET status = 'COMPLETED', result = 'INTERRUPTED' WHERE run_id = $1`, req.RunID); err != nil {
				t.Fatalf("end the run: %v", err)
			}
		}},
		"a row of an earlier version": {after: time.Hour, settle: func(t *testing.T, fx *fanoutTestFixture) {
			if _, err := fx.db.Exec(`UPDATE varroa.upstream_origins SET run_id = NULL`); err != nil {
				t.Fatalf("clear run id: %v", err)
			}
		}},
		"a varroa.build call": {after: time.Hour, settle: func(t *testing.T, fx *fanoutTestFixture) {
			if _, err := fx.db.Exec(`UPDATE varroa.upstream_origins SET intent_key = 'upstream:' || run_id || ':s1'`); err != nil {
				t.Fatalf("rename key: %v", err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fx := newRefireFixture(t)
			fx.fanOut(fx.conn)
			if tc.settle != nil {
				tc.settle(t, fx)
			}
			fx.setHomeCell("cell-1")
			received := subscribeCancelActions(t, fx.conn, 8)
			if n := fx.refire(tc.after); n != 0 {
				t.Fatalf("published = %d, want 0", n)
			}
			assertNoLedgerAction(t, received)
		})
	}
}
