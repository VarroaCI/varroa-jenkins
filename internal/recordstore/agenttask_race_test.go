package recordstore

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// taskRaceRounds is the number of runs that TestTaskKindsRace races.
const taskRaceRounds = 200

// createEndGuard makes the database refuse the commit of a link row when the run
// ended before the check of the trigger. The check is a part of the commit. An end
// that commits between the check and the end of that commit passes, so this guard
// alone does not prove the lock of the run. TestEndWaitsForAReservation does.
const createEndGuard = `
	CREATE FUNCTION varroa.refuse_late_row() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN
		IF NOT EXISTS (SELECT 1 FROM varroa.runs
		                WHERE run_id = NEW.run_id AND created_at = NEW.run_created_at AND status = 'RUNNING') THEN
			RAISE EXCEPTION 'link row after the end of its run';
		END IF;
		RETURN NULL;
	END $$;
	CREATE CONSTRAINT TRIGGER refuse_late_row AFTER INSERT ON varroa.run_agent_tasks
	DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION varroa.refuse_late_row()`

// TestTaskKindsRace runs the three kinds against each other writer of a run: a
// repeated claim, the completion of the owner, a synthetic end, and a takeover. It
// proves that the writers give no fault and no deadlock, and that no row passes
// the guard. The order of the writers in a round is free.
func TestTaskKindsRace(t *testing.T) {
	t.Parallel()

	fx := newUnplacedTaskFixture(t)
	ctx := context.Background()
	conn := newTestActionConn(t)
	fx.deps.OnReservation = nil
	if _, err := fx.db.Exec(createEndGuard); err != nil {
		t.Fatalf("create the guard: %v", err)
	}
	// The old owner is confirmed gone and a new pod of the same cell is live. So
	// the placement of the old owner is current until the takeover moves its run.
	seedMeshPlacement(t, fx.db, meshResumeTarget, meshResumeTarget)
	fx.exec(t, `UPDATE varroa.tenant_placements SET cell = $2 WHERE tenant = $1`, testTenant, taskTestCell)

	ledger := NewLedger(fx.pool, NewPlacementFence(fx.pool, nil))
	outcomes, moved := map[string]int{}, 0
	for round := range taskRaceRounds {
		claim := newTestClaimRequest("manual:"+newTestUUIDv7String(), cellRunGeneration)
		claim.CellInstance = meshDeadInstance
		id := seedRaceRun(t, fx, claim)
		run := taskTestRun{id, claim.IntentKey}
		before := taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString())
		before.CallerInstance = meshDeadInstance
		candidate := fetchRunningCandidate(t, fx.pool, id)

		var (
			mu      sync.Mutex
			wg      sync.WaitGroup
			writers []func()
		)
		do := func(name string, fn func() error) {
			writers = append(writers, func() {
				if err := fn(); err != nil {
					mu.Lock()
					defer mu.Unlock()
					t.Errorf("round %d: %s: %v", round, name, err)
				}
			})
		}
		call := func(kind string) {
			req := before
			req.Kind = kind
			if kind == CrossTenantKindTaskCancel && round%4 != 0 {
				// The cancel of the same step wins most races, so it takes part in
				// one round of four.
				req.StepID = uuid.NewString()
			}
			do(kind, func() error {
				resp := dispatchCrossTenant(ctx, CrossTenantDeps{Pool: fx.pool, AgentTaskDeps: fx.deps}, req)
				if resp.Error != "" {
					return errors.New(resp.Error)
				}
				outcome := kind + " " + resp.ReasonCode
				if resp.Task != nil {
					outcome += resp.Task.Admission
				}
				mu.Lock()
				defer mu.Unlock()
				outcomes[outcome]++
				return nil
			})
		}
		call(CrossTenantKindTaskStart)
		call(CrossTenantKindTaskStatus)
		call(CrossTenantKindTaskCancel)
		do("claim", func() error {
			again := claim
			again.CellInstance = meshResumeTarget
			if resp := ledger.Claim(ctx, again); resp.Error != "" {
				return errors.New(resp.Error)
			}
			return nil
		})
		do("takeover", func() error {
			published, err := TakeOverLostRuns(ctx, fx.pool, conn, nil, nil, nil, testCluster, testTenant, testGrace, time.Now(), nil)
			mu.Lock()
			defer mu.Unlock()
			moved += published
			return err
		})
		// The two ends of a run take turns, and each third round has no end. So the
		// kinds also meet a takeover that no end stops.
		switch round % 3 {
		case 0:
			do("run.completed", func() error {
				env := newTestEnvelope(t, id, run.key, KindRunCompleted, RunCompletedPayload{Result: strPtr("SUCCESS")})
				env.CellInstance = meshDeadInstance
				_, err := fx.g.Apply(ctx, env)
				return err
			})
		case 1:
			do("synthetic end", func() error {
				_, err := markInterrupted(ctx, fx.pool, candidate, ReasonCellLost, time.Now(), "")
				return err
			})
		}
		// Another writer begins first in each round.
		for i := range writers {
			wg.Go(writers[(round+i)%len(writers)])
		}
		wg.Wait()
		// A run that a takeover moved is still live. Its end keeps it out of the
		// next round.
		if _, err := fx.db.Exec(`UPDATE varroa.runs SET status = 'COMPLETED' WHERE run_id = $1`, id); err != nil {
			t.Fatalf("end the run of round %d: %v", round, err)
		}
		if t.Failed() {
			break
		}
	}
	t.Logf("outcomes: %v, moved runs: %d", outcomes, moved)
	admitted, refused := 0, 0
	for outcome, n := range outcomes {
		if !strings.HasPrefix(outcome, CrossTenantKindTaskStart) {
			continue
		}
		if strings.HasSuffix(outcome, taskAdmissionPending) {
			admitted += n
		} else {
			refused += n
		}
	}
	if !t.Failed() && (admitted == 0 || refused == 0 || moved == 0) {
		t.Errorf("admitted starts = %d, other starts = %d, moved runs = %d: the rounds miss a case", admitted, refused, moved)
	}
}

// TestEndWaitsForAReservation holds a start between its read of the run and its
// commit. The synthetic end locks no intent, so only the lock of the runs row
// orders it after the start.
func TestEndWaitsForAReservation(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	run := fx.newRun(t)
	candidate := fetchRunningCandidate(t, fx.pool, run.id)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	hold, err := fx.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = hold.Rollback(ctx) }()
	// This lock admits each read of the start and stops its insert.
	if _, err := hold.Exec(ctx, `LOCK TABLE varroa.run_agent_tasks IN SHARE MODE`); err != nil {
		t.Fatalf("lock the table: %v", err)
	}

	var resp CrossTenantResponse
	started := make(chan struct{})
	go func() {
		defer close(started)
		resp = dispatchCrossTenant(ctx, CrossTenantDeps{Pool: fx.pool, AgentTaskDeps: fx.deps},
			taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString()))
	}()
	waitForLockWaiters(ctx, t, fx.db, 1, started)

	var (
		marked  bool
		markErr error
	)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		marked, markErr = markInterrupted(ctx, fx.pool, candidate, ReasonCellLost, time.Now(), "")
	}()
	waitForLockWaiters(ctx, t, fx.db, 2, ended)
	select {
	case <-started:
		t.Fatalf("the start did not wait for its insert: %+v", resp)
	case <-ended:
		t.Fatalf("the end did not wait for the start: marked %v, error %v", marked, markErr)
	default:
	}

	if err := hold.Commit(ctx); err != nil {
		t.Fatalf("release the start: %v", err)
	}
	<-started
	<-ended
	if resp.Task == nil || resp.Task.Admission != taskAdmissionPending {
		t.Fatalf("the start answers %+v, want the admission pending", resp)
	}
	if markErr != nil || !marked {
		t.Fatalf("the end: marked %v, error %v, want a mark after the start", marked, markErr)
	}
	fx.wantRows(t, run, 1)
}

// seedRaceRun gives a RUNNING run of claim that can start a task.
func seedRaceRun(t *testing.T, fx *taskFixture, claim ClaimRequest) uuid.UUID {
	t.Helper()
	id := uuid.MustParse(mustGrant(t, NewLedger(fx.pool, nil), claim).RunID)
	started := newTestEnvelope(t, id, claim.IntentKey, KindRunStarted, RunStartedPayload{})
	started.CellInstance = claim.CellInstance
	mustApply(t, fx.g, started)
	fx.markStarted(t, id)
	mustApply(t, fx.g, provenanceEnvelope(t, id, claim.IntentKey, claim.CellInstance, trustedPayload()))
	fx.push(t, taskTestRun{id, claim.IntentKey}, claim.CellInstance, meshPusherEpoch, taskTestGeneration)
	return id
}
