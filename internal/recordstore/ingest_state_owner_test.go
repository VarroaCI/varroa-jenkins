package recordstore

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/varroaci/varroa-jenkins/internal/recordstore/blob"
)

// The two owners of the run-state owner tests. The lost cell runs the
// newer Jenkins process, and the resume target runs the older one.
const (
	meshLiveInstance = "pod-live"
	meshLostEpoch    = int64(200)
	meshTargetEpoch  = int64(100)
)

// seedMeshCellRun starts one RUNNING cell run that meshDeadInstance owns.
// Its claim holds placement generation 1, as each claim of a cell does.
func seedMeshCellRun(t *testing.T, pool *pgxpool.Pool) (uuid.UUID, string) {
	t.Helper()
	req := newTestClaimRequest("manual:"+newTestUUIDv7String(), 1)
	req.CellInstance = meshDeadInstance
	return seedRunningRun(t, pool, req), req.IntentKey
}

// applyMeshPush applies one stored-file report from instance.
func applyMeshPush(t *testing.T, g *Ingester, runID uuid.UUID, intentKey, instance string,
	payload RunStatePayload) ApplyResult {
	t.Helper()
	env := newTestEnvelope(t, runID, intentKey, KindRunState, payload)
	env.CellInstance = instance
	res, err := g.Apply(context.Background(), env)
	if err != nil {
		t.Fatalf("apply run.state from %s: %v", instance, err)
	}
	return res
}

// meshPush is a flow program report of one process and one generation.
func meshPush(epoch, gen int64) RunStatePayload {
	return RunStatePayload{RelPath: meshProgramPath, Bytes: 1000 + gen, StateGen: gen, PusherEpoch: epoch}
}

// proveMeshResume applies the first heartbeat of the resume target, which
// clears mesh.resume.
func proveMeshResume(t *testing.T, db *sql.DB, g *Ingester, runID uuid.UUID, intentKey string) {
	t.Helper()
	beat := newTestEnvelope(t, runID, intentKey, KindRunHeartbeat, map[string]any{})
	beat.CellInstance = meshLiveInstance
	if _, err := g.Apply(context.Background(), beat); err != nil {
		t.Fatalf("apply run.heartbeat: %v", err)
	}
	if _, ok := readResumeInstance(t, db, runID); ok {
		t.Fatal("the heartbeat of the target left mesh.resume in place")
	}
}

// wantOneMeshFile fails the test unless the record holds one entry, which
// names instance, epoch, and gen.
func wantOneMeshFile(t *testing.T, db *sql.DB, runID uuid.UUID, instance string, epoch, gen int64) {
	t.Helper()
	files := readMeshFiles(t, db, runID)
	if len(files) != 1 || files[0].Instance != instance || files[0].Epoch != epoch || files[0].StateGen != gen {
		t.Fatalf("files = %+v, want one entry of %s at epoch %d, generation %d", files, instance, epoch, gen)
	}
}

// moveMeshRun runs one real takeover of the lost run to meshLiveInstance.
func moveMeshRun(t *testing.T, pool *pgxpool.Pool, db *sql.DB) {
	t.Helper()
	seedMeshPlacement(t, db, meshLiveInstance, meshLiveInstance)
	metrics, err := NewInterruptedMetrics(noop.NewMeterProvider())
	if err != nil {
		t.Fatalf("new interrupted metrics: %v", err)
	}
	actionMetrics, err := NewActionMetrics(noop.NewMeterProvider())
	if err != nil {
		t.Fatalf("new action metrics: %v", err)
	}
	if got := runTakeover(t, pool, newTestActionConn(t), metrics, actionMetrics); got != 1 {
		t.Fatalf("published resumes = %d, want 1", got)
	}
}

// TestRunStateOfAnOlderResumeTargetReplacesTheLostCell proves that the
// present owner's push replaces the lost cell's entry when the owner's
// Jenkins process is the older one. A second loss then resumes the build
// from the push of the present owner.
func TestRunStateOfAnOlderResumeTargetReplacesTheLostCell(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	runID, intentKey := seedMeshCellRun(t, pool)
	fake := &prefixRecordingStore{}
	g := NewIngester(pool, nil, nil)
	g.SetStateDeleter(fake)

	applyMeshPush(t, g, runID, intentKey, meshDeadInstance, meshPush(meshLostEpoch, 40))
	wantOneMeshFile(t, db, runID, meshDeadInstance, meshLostEpoch, 40)
	moveMeshRun(t, pool, db)

	// The target still fetches the lost cell's object, so no delete runs.
	applyMeshPush(t, g, runID, intentKey, meshLiveInstance, meshPush(meshTargetEpoch, 1))
	wantOneMeshFile(t, db, runID, meshLiveInstance, meshTargetEpoch, 1)
	if len(fake.keys) != 0 {
		t.Fatalf("deleted keys = %v, want none while a resume is dispatched", fake.keys)
	}

	proveMeshResume(t, db, g, runID, intentKey)
	applyMeshPush(t, g, runID, intentKey, meshLiveInstance, meshPush(meshTargetEpoch, 2))
	wantOneMeshFile(t, db, runID, meshLiveInstance, meshTargetEpoch, 2)
	want := blob.RunStateKey(runID.String(), meshTargetEpoch, 1, meshProgramPath)
	if len(fake.keys) != 1 || fake.keys[0] != want {
		t.Fatalf("deleted keys = %v, want only %q", fake.keys, want)
	}
}

// TestLateRunStateOfTheLostCellChangesNothing proves that a report of the
// lost cell that arrives after the move changes no entry and no anchor,
// before and after the first push of the new owner.
func TestLateRunStateOfTheLostCellChangesNothing(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	runID, intentKey := seedMeshCellRun(t, pool)
	fake := &prefixRecordingStore{}
	g := NewIngester(pool, nil, nil)
	g.SetStateDeleter(fake)

	applyMeshPush(t, g, runID, intentKey, meshDeadInstance, meshPush(meshLostEpoch, 40))
	moveMeshRun(t, pool, db)
	readStateAt := func() time.Time {
		t.Helper()
		var at time.Time
		if err := db.QueryRow(`SELECT (payload->'mesh'->>'state_at')::timestamptz FROM varroa.runs WHERE run_id = $1`,
			runID).Scan(&at); err != nil {
			t.Fatalf("read state_at: %v", err)
		}
		return at
	}

	// The resume is dispatched, so the late object stays in the store.
	before := readStateAt()
	if res := applyMeshPush(t, g, runID, intentKey, meshDeadInstance, meshPush(meshLostEpoch, 41)); !res.ForeignSender {
		t.Fatalf("result = %+v, want ForeignSender for the lost cell", res)
	}
	wantOneMeshFile(t, db, runID, meshDeadInstance, meshLostEpoch, 40)
	if after := readStateAt(); !after.Equal(before) {
		t.Fatalf("state_at moved from %v to %v on a report of the lost cell", before, after)
	}
	if len(fake.keys) != 0 {
		t.Fatalf("deleted keys = %v, want none while a resume is dispatched", fake.keys)
	}

	// A redelivery of the recorded push must not delete the recorded object.
	proveMeshResume(t, db, g, runID, intentKey)
	applyMeshPush(t, g, runID, intentKey, meshDeadInstance, meshPush(meshLostEpoch, 40))
	if len(fake.keys) != 0 {
		t.Fatalf("deleted keys = %v, want the recorded object kept", fake.keys)
	}

	applyMeshPush(t, g, runID, intentKey, meshLiveInstance, meshPush(meshTargetEpoch, 1))
	fake.keys = nil
	applyMeshPush(t, g, runID, intentKey, meshDeadInstance, meshPush(meshLostEpoch, 42))
	wantOneMeshFile(t, db, runID, meshLiveInstance, meshTargetEpoch, 1)
	want := blob.RunStateKey(runID.String(), meshLostEpoch, 42, meshProgramPath)
	if len(fake.keys) != 1 || fake.keys[0] != want {
		t.Fatalf("deleted keys = %v, want only %q", fake.keys, want)
	}
}

// TestRunStateOfAControllerKeepsTheEpochOrder proves that a controller
// with no cell role keeps the epoch order and admits its replacement pod
// before any other event moves the run. The pods of one StatefulSet run
// one after the other, so the epoch orders them.
func TestRunStateOfAControllerKeepsTheEpochOrder(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	intentKey := "manual:" + newTestUUIDv7String()
	runID := seedGrantedIntent(t, pool, intentKey)
	g := NewIngester(pool, nil, nil)

	applyMeshPush(t, g, runID, intentKey, "pod-a", meshPush(100, 7))
	applyMeshPush(t, g, runID, intentKey, "pod-b", meshPush(200, 1))
	wantOneMeshFile(t, db, runID, "pod-b", 200, 1)
	applyMeshPush(t, g, runID, intentKey, "pod-a", meshPush(100, 8))
	wantOneMeshFile(t, db, runID, "pod-b", 200, 1)
}
