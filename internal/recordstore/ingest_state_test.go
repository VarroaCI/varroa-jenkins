package recordstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/recordstore/blob"
)

// applyMeshRunState builds a run.state envelope for runID/intentKey and
// applies it through ingester, failing the test on error.
func applyMeshRunState(t *testing.T, ingester *Ingester, runID uuid.UUID, intentKey string, payload RunStatePayload) {
	t.Helper()
	env := newTestEnvelope(t, runID, intentKey, KindRunState, payload)
	if _, err := ingester.Apply(context.Background(), env); err != nil {
		t.Fatalf("apply run.state: %v", err)
	}
}

// readMeshFiles reads runID's mesh.files array.
func readMeshFiles(t *testing.T, db *sql.DB, runID uuid.UUID) []runStateFile {
	t.Helper()
	var raw []byte
	if err := db.QueryRow(`SELECT payload->'mesh'->'files' FROM varroa.runs WHERE run_id = $1`, runID).Scan(&raw); err != nil {
		t.Fatalf("read mesh.files: %v", err)
	}
	var files []runStateFile
	if err := json.Unmarshal(raw, &files); err != nil {
		t.Fatalf("decode mesh.files: %v", err)
	}
	return files
}

// TestApplyRunStateStoresFileAndSetsAnchor asserts a stored file sets
// mesh.state_at and adds one mesh.files entry carrying the pushed
// bytes, seq, and state_gen.
func TestApplyRunStateStoresFileAndSetsAnchor(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	intentKey := "manual:" + newTestUUIDv7String()
	runID := seedGrantedIntent(t, pool, intentKey)
	ingester := NewIngester(pool, nil, nil)

	applyMeshRunState(t, ingester, runID, intentKey, RunStatePayload{
		RelPath: meshProgramPath, Bytes: 4096, Seq: 1, StateGen: 3, PusherEpoch: meshPusherEpoch,
	})

	var stateAt sql.NullTime
	if err := db.QueryRow(`SELECT (payload->'mesh'->>'state_at')::timestamptz FROM varroa.runs WHERE run_id = $1`,
		runID).Scan(&stateAt); err != nil {
		t.Fatalf("read state_at: %v", err)
	}
	if !stateAt.Valid {
		t.Fatal("want mesh.state_at set")
	}

	files := readMeshFiles(t, db, runID)
	if len(files) != 1 {
		t.Fatalf("len(files) = %d, want 1", len(files))
	}
	if files[0].RelPath != meshProgramPath || files[0].Bytes != 4096 || files[0].Seq != 1 ||
		files[0].StateGen != 3 || files[0].Epoch != meshPusherEpoch {
		t.Fatalf("files[0] = %+v, want the stored payload", files[0])
	}
}

// TestApplyRunStateCapWarningLeavesAnchorUnchanged asserts a
// state-cap rejection sets mesh.cap_warned_at and leaves mesh.state_at
// unchanged: the gateway's own counter is advisory and must not end a
// run's replication.
func TestApplyRunStateCapWarningLeavesAnchorUnchanged(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	intentKey := "manual:" + newTestUUIDv7String()
	runID := seedGrantedIntent(t, pool, intentKey)
	ingester := NewIngester(pool, nil, nil)

	applyMeshRunState(t, ingester, runID, intentKey, RunStatePayload{
		RelPath: meshBuildRecordPath, Bytes: 100, Seq: 1, StateGen: 1,
	})
	var firstStateAt time.Time
	if err := db.QueryRow(`SELECT (payload->'mesh'->>'state_at')::timestamptz FROM varroa.runs WHERE run_id = $1`,
		runID).Scan(&firstStateAt); err != nil {
		t.Fatalf("read state_at after the stored file: %v", err)
	}

	applyMeshRunState(t, ingester, runID, intentKey, RunStatePayload{RejectedReason: runStateCapReason})

	var stateAt time.Time
	var capWarnedAt sql.NullTime
	if err := db.QueryRow(`
		SELECT (payload->'mesh'->>'state_at')::timestamptz, (payload->'mesh'->>'cap_warned_at')::timestamptz
		FROM varroa.runs WHERE run_id = $1
	`, runID).Scan(&stateAt, &capWarnedAt); err != nil {
		t.Fatalf("read run after the cap warning: %v", err)
	}
	if !stateAt.Equal(firstStateAt) {
		t.Fatalf("state_at changed to %v, want it left at %v", stateAt, firstStateAt)
	}
	if !capWarnedAt.Valid {
		t.Fatal("want mesh.cap_warned_at set")
	}
}

// TestApplyRunStateUpsertsByRelPath asserts a repeated relpath leaves
// one mesh.files entry, carrying the newer bytes, seq, and state_gen.
func TestApplyRunStateUpsertsByRelPath(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	intentKey := "manual:" + newTestUUIDv7String()
	runID := seedGrantedIntent(t, pool, intentKey)
	ingester := NewIngester(pool, nil, nil)

	applyMeshRunState(t, ingester, runID, intentKey, RunStatePayload{
		RelPath: meshProgramPath, Bytes: 1000, Seq: 1, StateGen: 1, PusherEpoch: meshPusherEpoch,
	})
	applyMeshRunState(t, ingester, runID, intentKey, RunStatePayload{
		RelPath: meshProgramPath, Bytes: 2000, Seq: 2, StateGen: 2, PusherEpoch: meshPusherEpoch,
	})

	files := readMeshFiles(t, db, runID)
	if len(files) != 1 {
		t.Fatalf("len(files) = %d, want 1: a repeated relpath must upsert", len(files))
	}
	if files[0].Bytes != 2000 || files[0].Seq != 2 || files[0].StateGen != 2 {
		t.Fatalf("files[0] = %+v, want the newer bytes/seq/state_gen", files[0])
	}
}

// TestApplyRunStateCapDeletesStateAndClearsResume asserts the durable
// cap: once the recorded file sizes pass 64 MiB, the recorder clears
// mesh.state_at to JSON null, sets mesh.rejected_reason, clears
// mesh.resume, and reports the run for a prefix delete.
func TestApplyRunStateCapDeletesStateAndClearsResume(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	intentKey := "manual:" + newTestUUIDv7String()
	runID := seedGrantedIntent(t, pool, intentKey)

	fake := &prefixRecordingStore{}
	ingester := NewIngester(pool, nil, nil)
	ingester.SetStateDeleter(fake)

	applyMeshRunState(t, ingester, runID, intentKey, RunStatePayload{
		RelPath: "small.txt", Bytes: 1, Seq: 1, StateGen: 1,
	})

	// Seed a live arm, matching a run the mesh has already claimed: the
	// cap must clear it, because a run whose state is gone can never
	// resume.
	if _, err := db.Exec(`
		UPDATE varroa.runs
		   SET payload = COALESCE(payload, '{}'::jsonb) || jsonb_build_object('mesh',
		         COALESCE(payload->'mesh', '{}'::jsonb) || jsonb_build_object('resume',
		           jsonb_build_object('armed_at', now(), 'arm_expires', now() + interval '10 minutes')))
		 WHERE run_id = $1
	`, runID); err != nil {
		t.Fatalf("seed an existing arm: %v", err)
	}

	applyMeshRunState(t, ingester, runID, intentKey, RunStatePayload{
		RelPath: meshBuildRecordPath, Bytes: 70 * 1024 * 1024, Seq: 1, StateGen: 1,
	})

	var stateAtText, rejectedReason string
	var hasResume bool
	if err := db.QueryRow(`
		SELECT (payload->'mesh'->'state_at')::text, COALESCE(payload->'mesh'->>'rejected_reason', ''),
		       (payload->'mesh' ? 'resume')
		FROM varroa.runs WHERE run_id = $1
	`, runID).Scan(&stateAtText, &rejectedReason, &hasResume); err != nil {
		t.Fatalf("read run after the cap: %v", err)
	}
	if stateAtText != "null" {
		t.Fatalf("mesh.state_at = %s, want JSON null", stateAtText)
	}
	if rejectedReason != runStateCapReason {
		t.Fatalf("rejected_reason = %q, want %q", rejectedReason, runStateCapReason)
	}
	if hasResume {
		t.Fatal("want mesh.resume cleared at the cap")
	}

	want := blob.RunStatePrefix(runID.String())
	if len(fake.prefixes) != 1 || fake.prefixes[0] != want {
		t.Fatalf("deleted prefixes = %v, want [%s]", fake.prefixes, want)
	}
}

// --- Pre-flight round 1: a proved resume is cleared ---

// seedDispatchedResume stamps runID with a mesh record whose resume
// names target, as the takeover's dispatch writes it.
func seedDispatchedResume(t *testing.T, db *sql.DB, runID uuid.UUID, target string) {
	t.Helper()
	seedDispatchedResumeAt(t, db, runID, target, time.Now().UTC())
}

// seedDispatchedResumeAt stamps a dispatched resume whose request time
// is requestedAt, so a test can place that moment either side of the
// recorder's own receive clock.
func seedDispatchedResumeAt(t *testing.T, db *sql.DB, runID uuid.UUID, target string, requestedAt time.Time) {
	t.Helper()
	now := requestedAt
	if _, err := db.Exec(`
		UPDATE varroa.runs
		   SET payload = COALESCE(payload, '{}'::jsonb) || jsonb_build_object('mesh', jsonb_build_object(
		         'state_at', $2::timestamptz,
		         'resume', jsonb_build_object(
		             'armed_at', $2::timestamptz, 'arm_expires', $3::timestamptz,
		             'instance', $4::text, 'requested_at', $2::timestamptz, 'deadline', $3::timestamptz)))
		 WHERE run_id = $1
	`, runID, now, now.Add(6*time.Minute), target); err != nil {
		t.Fatalf("seed a dispatched resume: %v", err)
	}
}

// readResumeInstance reads runID's mesh.resume.instance, reporting
// ok=false when the resume record is absent.
func readResumeInstance(t *testing.T, db *sql.DB, runID uuid.UUID) (string, bool) {
	t.Helper()
	var instance sql.NullString
	if err := db.QueryRow(
		`SELECT payload->'mesh'->'resume'->>'instance' FROM varroa.runs WHERE run_id = $1`,
		runID).Scan(&instance); err != nil {
		t.Fatalf("read mesh.resume.instance: %v", err)
	}
	return instance.String, instance.Valid
}

// TestHeartbeatFromTheTargetClearsTheResume proves the named target's
// own heartbeat clears mesh.resume. A resumed build emits no
// run.started, so the heartbeat is the only proof it took the run over,
// and a record left in place would shield the run from every
// interruption test for the rest of its life.
func TestHeartbeatFromTheTargetClearsTheResume(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	intentKey := "manual:" + newTestUUIDv7String()
	runID := seedGrantedIntent(t, pool, intentKey)
	ingester := NewIngester(pool, nil, nil)

	started := newTestEnvelope(t, runID, intentKey, KindRunStarted, RunStartedPayload{})
	if _, err := ingester.Apply(context.Background(), started); err != nil {
		t.Fatalf("apply run.started: %v", err)
	}
	seedDispatchedResume(t, db, runID, "pod-live")

	beat := newTestEnvelope(t, runID, intentKey, KindRunHeartbeat, map[string]any{})
	beat.CellInstance = "pod-live"
	if _, err := ingester.Apply(context.Background(), beat); err != nil {
		t.Fatalf("apply run.heartbeat: %v", err)
	}

	if _, ok := readResumeInstance(t, db, runID); ok {
		t.Fatal("the target's heartbeat left the resume record in place")
	}
}

// TestHeartbeatFromTheDeadInstanceKeepsTheResume proves a heartbeat the
// dead instance had in flight clears nothing. Only the named target
// proves the resume.
func TestHeartbeatFromTheDeadInstanceKeepsTheResume(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	intentKey := "manual:" + newTestUUIDv7String()
	runID := seedGrantedIntent(t, pool, intentKey)
	ingester := NewIngester(pool, nil, nil)

	started := newTestEnvelope(t, runID, intentKey, KindRunStarted, RunStartedPayload{})
	if _, err := ingester.Apply(context.Background(), started); err != nil {
		t.Fatalf("apply run.started: %v", err)
	}
	seedDispatchedResume(t, db, runID, "pod-live")

	beat := newTestEnvelope(t, runID, intentKey, KindRunHeartbeat, map[string]any{})
	beat.CellInstance = "pod-dead"
	if _, err := ingester.Apply(context.Background(), beat); err != nil {
		t.Fatalf("apply run.heartbeat: %v", err)
	}

	instance, ok := readResumeInstance(t, db, runID)
	if !ok || instance != "pod-live" {
		t.Fatalf("mesh.resume.instance = %q, ok = %v, want pod-live", instance, ok)
	}
}

// TestHeartbeatBeforeTheRequestKeepsTheResume proves a heartbeat that
// reaches the recorder before the dispatch clears nothing. Such a
// heartbeat proves the target was alive, never that it restored the
// run, and clearing on it would drop the run's protection before the
// target had taken the run over.
//
// The resume is seeded with a request time in the future, because the
// clear compares against the recorder's own receive clock and never the
// pod's.
func TestHeartbeatBeforeTheRequestKeepsTheResume(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	intentKey := "manual:" + newTestUUIDv7String()
	runID := seedGrantedIntent(t, pool, intentKey)
	ingester := NewIngester(pool, nil, nil)

	started := newTestEnvelope(t, runID, intentKey, KindRunStarted, RunStartedPayload{})
	if _, err := ingester.Apply(context.Background(), started); err != nil {
		t.Fatalf("apply run.started: %v", err)
	}
	seedDispatchedResumeAt(t, db, runID, "pod-live", time.Now().UTC().Add(time.Hour))

	beat := newTestEnvelope(t, runID, intentKey, KindRunHeartbeat, map[string]any{})
	beat.CellInstance = "pod-live"
	if _, err := ingester.Apply(context.Background(), beat); err != nil {
		t.Fatalf("apply run.heartbeat: %v", err)
	}

	instance, ok := readResumeInstance(t, db, runID)
	if !ok || instance != "pod-live" {
		t.Fatalf("mesh.resume.instance = %q, ok = %v, want pod-live", instance, ok)
	}
}

// TestApplyRunStateKeepsTheHigherEpoch asserts an older-epoch report
// that arrives after a newer one leaves the record on the newer epoch,
// and reports the older epoch's own key for deletion.
func TestApplyRunStateKeepsTheHigherEpoch(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	intentKey := "manual:" + newTestUUIDv7String()
	runID := seedGrantedIntent(t, pool, intentKey)

	fake := &prefixRecordingStore{}
	ingester := NewIngester(pool, nil, nil)
	ingester.SetStateDeleter(fake)

	applyMeshRunState(t, ingester, runID, intentKey, RunStatePayload{
		RelPath: meshProgramPath, Bytes: 2000, Seq: 2, StateGen: 4, PusherEpoch: 200,
	})
	applyMeshRunState(t, ingester, runID, intentKey, RunStatePayload{
		RelPath: meshProgramPath, Bytes: 1000, Seq: 1, StateGen: 9, PusherEpoch: 100,
	})

	files := readMeshFiles(t, db, runID)
	if len(files) != 1 {
		t.Fatalf("len(files) = %d, want 1", len(files))
	}
	if files[0].Epoch != 200 || files[0].Bytes != 2000 || files[0].StateGen != 4 {
		t.Fatalf("files[0] = %+v, want the epoch-200 entry", files[0])
	}

	want := blob.RunStateKey(runID.String(), 100, 9, meshProgramPath)
	if len(fake.keys) != 1 || fake.keys[0] != want {
		t.Fatalf("deleted keys = %v, want only %q", fake.keys, want)
	}
}

// TestApplyRunStateSupersedesTheOlderObject asserts a newer epoch
// replaces the entry and deletes the older epoch's object.
func TestApplyRunStateSupersedesTheOlderObject(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	intentKey := "manual:" + newTestUUIDv7String()
	runID := seedGrantedIntent(t, pool, intentKey)

	fake := &prefixRecordingStore{}
	ingester := NewIngester(pool, nil, nil)
	ingester.SetStateDeleter(fake)

	applyMeshRunState(t, ingester, runID, intentKey, RunStatePayload{
		RelPath: meshProgramPath, Bytes: 1000, Seq: 1, StateGen: 7, PusherEpoch: 100,
	})
	applyMeshRunState(t, ingester, runID, intentKey, RunStatePayload{
		RelPath: meshProgramPath, Bytes: 2000, Seq: 1, StateGen: 1, PusherEpoch: 200,
	})

	files := readMeshFiles(t, db, runID)
	if len(files) != 1 || files[0].Epoch != 200 || files[0].Bytes != 2000 {
		t.Fatalf("files = %+v, want one epoch-200 entry", files)
	}

	want := blob.RunStateKey(runID.String(), 100, 7, meshProgramPath)
	if len(fake.keys) != 1 || fake.keys[0] != want {
		t.Fatalf("deleted keys = %v, want only %q", fake.keys, want)
	}
}

// TestApplyRunStateSupersedesTheOlderGeneration asserts a newer
// generation of one epoch replaces the entry and deletes the older
// generation's own object. Two generations name two keys, so the older
// object is one no reader needs.
func TestApplyRunStateSupersedesTheOlderGeneration(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	intentKey := "manual:" + newTestUUIDv7String()
	runID := seedGrantedIntent(t, pool, intentKey)

	fake := &prefixRecordingStore{}
	ingester := NewIngester(pool, nil, nil)
	ingester.SetStateDeleter(fake)

	applyMeshRunState(t, ingester, runID, intentKey, RunStatePayload{
		RelPath: meshProgramPath, Bytes: 1000, Seq: 1, StateGen: 1, PusherEpoch: 100,
	})
	applyMeshRunState(t, ingester, runID, intentKey, RunStatePayload{
		RelPath: meshProgramPath, Bytes: 2000, Seq: 2, StateGen: 2, PusherEpoch: 100,
	})

	files := readMeshFiles(t, db, runID)
	if len(files) != 1 || files[0].StateGen != 2 || files[0].Bytes != 2000 {
		t.Fatalf("files = %+v, want the newer generation of one epoch", files)
	}
	want := blob.RunStateKey(runID.String(), 100, 1, meshProgramPath)
	if len(fake.keys) != 1 || fake.keys[0] != want {
		t.Fatalf("deleted keys = %v, want only %q", fake.keys, want)
	}
}

// TestHasStateRejectsAnEntryWithNoPush asserts the takeover gate. An
// entry whose epoch or generation is not positive names no object, so
// the run has no state a resume can read.
func TestHasStateRejectsAnEntryWithNoPush(t *testing.T) {
	now := time.Now().UTC()
	withPush := &runMeshRecord{
		StateAt: &now,
		Files:   []runStateFile{{RelPath: meshProgramPath, Epoch: 100, StateGen: 4}},
	}
	if !withPush.hasState() {
		t.Fatal("a record whose entries carry a push must report usable state")
	}

	noEpoch := &runMeshRecord{
		StateAt: &now,
		Files: []runStateFile{
			{RelPath: meshProgramPath, Epoch: 100, StateGen: 4},
			{RelPath: meshBuildRecordPath, StateGen: 4},
		},
	}
	if noEpoch.hasState() {
		t.Fatal("a record holding an entry with no epoch must report no usable state")
	}

	noGeneration := &runMeshRecord{
		StateAt: &now,
		Files: []runStateFile{
			{RelPath: meshProgramPath, Epoch: 100, StateGen: 4},
			{RelPath: meshBuildRecordPath, Epoch: 100},
		},
	}
	if noGeneration.hasState() {
		t.Fatal("a record holding an entry with no generation must report no usable state")
	}
}

// TestApplyRunStateKeepsTheObjectADispatchedResumeNames asserts the
// superseded-object delete waits while a resume is in flight. The action
// named the epochs it read, and its target fetches them one at a time, so
// a delete could remove an object the target still needs.
func TestApplyRunStateKeepsTheObjectADispatchedResumeNames(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	intentKey := "manual:" + newTestUUIDv7String()
	runID := seedGrantedIntent(t, pool, intentKey)

	fake := &prefixRecordingStore{}
	ingester := NewIngester(pool, nil, nil)
	ingester.SetStateDeleter(fake)

	applyMeshRunState(t, ingester, runID, intentKey, RunStatePayload{
		RelPath: meshProgramPath, Bytes: 1000, Seq: 1, StateGen: 1, PusherEpoch: 100,
	})

	// The takeover dispatched a resume that names the epoch-100 object.
	if _, err := db.Exec(`
		UPDATE varroa.runs
		   SET payload = COALESCE(payload, '{}'::jsonb) || jsonb_build_object('mesh',
		         COALESCE(payload->'mesh', '{}'::jsonb) || jsonb_build_object('resume',
		           jsonb_build_object('armed_at', now(), 'arm_expires', now() + interval '10 minutes',
		                              'instance', 'pod-live', 'deadline', now() + interval '6 minutes')))
		 WHERE run_id = $1
	`, runID); err != nil {
		t.Fatalf("seed a dispatched resume: %v", err)
	}

	applyMeshRunState(t, ingester, runID, intentKey, RunStatePayload{
		RelPath: meshProgramPath, Bytes: 2000, Seq: 1, StateGen: 1, PusherEpoch: 200,
	})

	files := readMeshFiles(t, db, runID)
	if len(files) != 1 || files[0].Epoch != 200 {
		t.Fatalf("files = %+v, want the epoch-200 entry", files)
	}
	if len(fake.keys) != 0 {
		t.Fatalf("deleted keys = %v, want none while a resume is active", fake.keys)
	}
}

// --- The cap holds while a dispatched resume names a target ---

// seedDispatchedResumeKeepingMesh merges a dispatched resume into
// runID's existing mesh record, so the run keeps the files it already
// replicated. The takeover's own dispatch writes the same keys.
func seedDispatchedResumeKeepingMesh(t *testing.T, db *sql.DB, runID uuid.UUID, target string) {
	t.Helper()
	if _, err := db.Exec(`
		UPDATE varroa.runs
		   SET payload = COALESCE(payload, '{}'::jsonb) || jsonb_build_object('mesh',
		         COALESCE(payload->'mesh', '{}'::jsonb) || jsonb_build_object('resume',
		           jsonb_build_object('armed_at', now(), 'arm_expires', now() + interval '10 minutes',
		                              'instance', $2::text, 'requested_at', now(),
		                              'deadline', now() + interval '6 minutes')))
		 WHERE run_id = $1
	`, runID, target); err != nil {
		t.Fatalf("seed a dispatched resume: %v", err)
	}
}

// readMeshCapState reads the three values the cap writes: mesh.state_at
// as text, mesh.rejected_reason, and whether mesh.cap_warned_at is set.
func readMeshCapState(t *testing.T, db *sql.DB, runID uuid.UUID) (string, string, bool) {
	t.Helper()
	var stateAtText, rejectedReason string
	var capWarnedAt sql.NullTime
	if err := db.QueryRow(`
		SELECT COALESCE((payload->'mesh'->'state_at')::text, 'null'),
		       COALESCE(payload->'mesh'->>'rejected_reason', ''),
		       (payload->'mesh'->>'cap_warned_at')::timestamptz
		FROM varroa.runs WHERE run_id = $1
	`, runID).Scan(&stateAtText, &rejectedReason, &capWarnedAt); err != nil {
		t.Fatalf("read the run's cap state: %v", err)
	}
	return stateAtText, rejectedReason, capWarnedAt.Valid
}

// TestApplyRunStateCapHoldsWhileAResumeIsDispatched asserts the durable
// cap waits while mesh.resume names a target. The target reads exactly
// the objects the cap deletes, so the cap keeps the resume, the anchor,
// and every object. It records mesh.cap_warned_at alone.
func TestApplyRunStateCapHoldsWhileAResumeIsDispatched(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	intentKey := "manual:" + newTestUUIDv7String()
	runID := seedGrantedIntent(t, pool, intentKey)

	fake := &prefixRecordingStore{}
	ingester := NewIngester(pool, nil, nil)
	ingester.SetStateDeleter(fake)

	applyMeshRunState(t, ingester, runID, intentKey, RunStatePayload{
		RelPath: meshProgramPath, Bytes: 1000, Seq: 1, StateGen: 1, PusherEpoch: meshPusherEpoch,
	})
	seedDispatchedResumeKeepingMesh(t, db, runID, "pod-live")

	applyMeshRunState(t, ingester, runID, intentKey, RunStatePayload{
		RelPath: meshBuildRecordPath, Bytes: 70 * 1024 * 1024, Seq: 1, StateGen: 1, PusherEpoch: meshPusherEpoch,
	})

	instance, ok := readResumeInstance(t, db, runID)
	if !ok || instance != "pod-live" {
		t.Fatalf("mesh.resume.instance = %q, ok = %v, want pod-live: the cap must wait", instance, ok)
	}
	stateAtText, rejectedReason, capWarned := readMeshCapState(t, db, runID)
	if stateAtText == "null" {
		t.Fatal("mesh.state_at = JSON null, want the anchor left in place")
	}
	if rejectedReason != "" {
		t.Fatalf("rejected_reason = %q, want none while a resume is active", rejectedReason)
	}
	if !capWarned {
		t.Fatal("want mesh.cap_warned_at set, the one signal that the run passed the cap")
	}
	if len(fake.prefixes) != 0 || len(fake.keys) != 0 {
		t.Fatalf("deleted prefixes = %v, keys = %v, want none while a resume is active",
			fake.prefixes, fake.keys)
	}
	if files := readMeshFiles(t, db, runID); len(files) != 2 {
		t.Fatalf("len(files) = %d, want 2: the record must keep every stored object", len(files))
	}
}

// TestApplyRunStateCapEndsReplicationOnceTheResumeClears asserts the
// held cap is a wait and not an exemption. Once the target's heartbeat
// clears mesh.resume, the next report ends the run's replication.
func TestApplyRunStateCapEndsReplicationOnceTheResumeClears(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	intentKey := "manual:" + newTestUUIDv7String()
	runID := seedGrantedIntent(t, pool, intentKey)

	fake := &prefixRecordingStore{}
	ingester := NewIngester(pool, nil, nil)
	ingester.SetStateDeleter(fake)

	applyMeshRunState(t, ingester, runID, intentKey, RunStatePayload{
		RelPath: meshProgramPath, Bytes: 1000, Seq: 1, StateGen: 1, PusherEpoch: meshPusherEpoch,
	})
	seedDispatchedResumeKeepingMesh(t, db, runID, "pod-live")

	applyMeshRunState(t, ingester, runID, intentKey, RunStatePayload{
		RelPath: meshBuildRecordPath, Bytes: 70 * 1024 * 1024, Seq: 1, StateGen: 1, PusherEpoch: meshPusherEpoch,
	})
	if len(fake.prefixes) != 0 {
		t.Fatalf("deleted prefixes = %v, want none while a resume is active", fake.prefixes)
	}

	// The target's heartbeat clears the resume.
	if _, err := db.Exec(`
		UPDATE varroa.runs
		   SET payload = COALESCE(payload, '{}'::jsonb) || jsonb_build_object('mesh',
		         COALESCE(payload->'mesh', '{}'::jsonb) - 'resume')
		 WHERE run_id = $1
	`, runID); err != nil {
		t.Fatalf("clear the resume: %v", err)
	}

	applyMeshRunState(t, ingester, runID, intentKey, RunStatePayload{
		RelPath: meshProgramPath, Bytes: 2000, Seq: 2, StateGen: 2, PusherEpoch: meshPusherEpoch,
	})

	stateAtText, rejectedReason, _ := readMeshCapState(t, db, runID)
	if stateAtText != "null" {
		t.Fatalf("mesh.state_at = %s, want JSON null once the resume is gone", stateAtText)
	}
	if rejectedReason != runStateCapReason {
		t.Fatalf("rejected_reason = %q, want %q", rejectedReason, runStateCapReason)
	}
	want := blob.RunStatePrefix(runID.String())
	if len(fake.prefixes) != 1 || fake.prefixes[0] != want {
		t.Fatalf("deleted prefixes = %v, want [%s]", fake.prefixes, want)
	}
}

// --- The drop of the stored state ---

// runStateDrop is the drop report of one Jenkins process.
func runStateDrop(epoch int64) RunStatePayload {
	return RunStatePayload{Drop: true, PusherEpoch: epoch}
}

// readMeshDrop reads the parts of the mesh record that a drop changes.
func readMeshDrop(t *testing.T, db *sql.DB, runID uuid.UUID) (dropped, hasFiles, hasResume, hasStateAt bool) {
	t.Helper()
	if err := db.QueryRow(`
		SELECT COALESCE(payload->'mesh'->>'dropped_at', '') <> '', payload->'mesh' ? 'files',
		       payload->'mesh' ? 'resume', COALESCE(payload->'mesh'->>'state_at', '') <> ''
		  FROM varroa.runs WHERE run_id = $1
	`, runID).Scan(&dropped, &hasFiles, &hasResume, &hasStateAt); err != nil {
		t.Fatalf("read the mesh record: %v", err)
	}
	return dropped, hasFiles, hasResume, hasStateAt
}

// TestDropDeletesThePrefix asserts that a drop clears the record, build.xml
// included, and deletes both prefixes of the run. A file or a restart copy that
// arrives after the drop records nothing, and its object goes. A repeated drop
// changes nothing more.
func TestDropDeletesThePrefix(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	fake := &prefixRecordingStore{}
	g := NewIngester(pool, nil, nil)
	g.SetStateDeleter(fake)
	runID, intentKey := seedReplicatedRun(t, pool, g, meshBuildRecordPath, meshProgramPath)
	applyMeshRunState(t, g, runID, intentKey, restartCopyPayload(restartSourceBuildXML, 4, meshPusherEpoch, 1, 4))
	seedDispatchedResumeKeepingMesh(t, db, runID, meshLiveInstance)
	fake.keys, fake.prefixes = nil, nil

	assertDropped := func() {
		t.Helper()
		dropped, hasFiles, hasResume, hasStateAt := readMeshDrop(t, db, runID)
		if !dropped || hasFiles || hasResume || hasStateAt {
			t.Fatalf("dropped=%t files=%t resume=%t state_at=%t, want the drop mark alone", dropped, hasFiles, hasResume, hasStateAt)
		}
		if rec := readRestartManifest(t, db, runID); rec != nil {
			t.Fatalf("restart manifest = %+v, want none", rec)
		}
	}

	applyMeshRunState(t, g, runID, intentKey, runStateDrop(meshPusherEpoch))
	assertDropped()
	want := []string{blob.RunStatePrefix(runID.String()), blob.RestartSourcePrefix(runID.String())}
	if !slices.Equal(fake.prefixes, want) || len(fake.keys) != 0 {
		t.Fatalf("deleted prefixes = %v, keys = %v, want the prefixes %v alone", fake.prefixes, fake.keys, want)
	}

	// The late objects of the run.
	fake.prefixes = nil
	applyMeshRunState(t, g, runID, intentKey, RunStatePayload{
		RelPath: meshProgramPath, Bytes: 9, StateGen: 2, PusherEpoch: meshPusherEpoch,
	})
	applyMeshRunState(t, g, runID, intentKey, restartCopyPayload(restartSourceBuildXML, 4, meshPusherEpoch+1, 1, 4))
	applyMeshRunState(t, g, runID, intentKey, RunStatePayload{RejectedReason: runStateCapReason})
	assertDropped()
	wantKeys := []string{
		blob.RunStateKey(runID.String(), meshPusherEpoch, 2, meshProgramPath),
		blob.RestartSourceKey(runID.String(), restartSourceBuildXML),
	}
	if !slices.Equal(fake.keys, wantKeys) || len(fake.prefixes) != 0 {
		t.Fatalf("deleted keys = %v, prefixes = %v, want the keys %v alone", fake.keys, fake.prefixes, wantKeys)
	}

	fake.keys = nil
	applyMeshRunState(t, g, runID, intentKey, runStateDrop(meshPusherEpoch))
	assertDropped()

	// The end of the run deletes the prefix one more time, so an object that the
	// first delete missed does not stay.
	fake.prefixes = nil
	result := "SUCCESS"
	completed := newTestEnvelope(t, runID, intentKey, KindRunCompleted, RunCompletedPayload{Result: &result, Seq: 1})
	if _, err := g.Apply(context.Background(), completed); err != nil {
		t.Fatalf("apply run.completed: %v", err)
	}
	if !slices.Equal(fake.prefixes, want[:1]) || len(fake.keys) != 0 {
		t.Fatalf("deleted prefixes = %v, keys = %v at the end of the run, want %v", fake.prefixes, fake.keys, want[:1])
	}
}

// TestDropOfTheLostCellChangesNothing asserts that a drop from a cell that does
// not own the run changes no record and deletes no object of the present owner.
// The drop of the present owner then ends the replication.
func TestDropOfTheLostCellChangesNothing(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	runID, intentKey := seedMeshCellRun(t, pool)
	fake := &prefixRecordingStore{}
	g := NewIngester(pool, nil, nil)
	g.SetStateDeleter(fake)

	applyMeshPush(t, g, runID, intentKey, meshDeadInstance, meshPush(meshLostEpoch, 40))
	moveMeshRun(t, pool, db)
	proveMeshResume(t, db, g, runID, intentKey)
	applyMeshPush(t, g, runID, intentKey, meshLiveInstance, meshPush(meshTargetEpoch, 1))
	fake.keys = nil

	if res := applyMeshPush(t, g, runID, intentKey, meshDeadInstance, runStateDrop(meshLostEpoch)); !res.ForeignSender {
		t.Fatalf("result = %+v, want ForeignSender for the lost cell", res)
	}
	wantOneMeshFile(t, db, runID, meshLiveInstance, meshTargetEpoch, 1)
	if len(fake.keys) != 0 || len(fake.prefixes) != 0 {
		t.Fatalf("deleted keys = %v, prefixes = %v, want none", fake.keys, fake.prefixes)
	}

	applyMeshPush(t, g, runID, intentKey, meshLiveInstance, runStateDrop(meshTargetEpoch))
	if dropped, hasFiles, _, _ := readMeshDrop(t, db, runID); !dropped || hasFiles {
		t.Fatalf("dropped = %t, files = %t after the drop of the owner, want the drop mark alone", dropped, hasFiles)
	}
}

// TestDroppedRunIsNeverArmed asserts that the takeover arms no resume for a run
// whose state is dropped, and that the run ends as INTERRUPTED when its cell is
// gone.
func TestDroppedRunIsNeverArmed(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	runID, intentKey := seedMeshCellRun(t, pool)
	g := NewIngester(pool, nil, nil)
	g.SetStateDeleter(&prefixRecordingStore{})
	applyMeshPush(t, g, runID, intentKey, meshDeadInstance, meshPush(meshLostEpoch, 40))
	applyMeshPush(t, g, runID, intentKey, meshDeadInstance, runStateDrop(meshLostEpoch))
	applyMeshPush(t, g, runID, intentKey, meshDeadInstance, meshPush(meshLostEpoch, 41))

	seedMeshPlacement(t, db, meshLiveInstance, meshLiveInstance)
	metrics, err := NewInterruptedMetrics(noop.NewMeterProvider())
	if err != nil {
		t.Fatalf("new interrupted metrics: %v", err)
	}
	if got := runTakeover(t, pool, newTestActionConn(t), metrics, nil); got != 0 {
		t.Fatalf("published resumes = %d, want 0 for a dropped run", got)
	}
	if _, _, hasResume, _ := readMeshDrop(t, db, runID); hasResume {
		t.Fatal("the takeover armed a dropped run")
	}

	row, ok, err := readTenantPlacementLivenessRow(context.Background(), pool, testCluster, testTenant)
	if err != nil || !ok {
		t.Fatalf("read the placement: ok = %t, error = %v", ok, err)
	}
	if _, err := MarkMovedRunsForTenant(context.Background(), pool, nil, nil, nil, nil, nil, nil, nil,
		testCluster, testTenant, row, time.Now().UTC(), testGrace, "", nil); err != nil {
		t.Fatalf("mark the runs of the lost cell: %v", err)
	}
	var status, result string
	if err := db.QueryRow(`SELECT status, COALESCE(result, '') FROM varroa.runs WHERE run_id = $1`, runID).
		Scan(&status, &result); err != nil {
		t.Fatalf("read the run: %v", err)
	}
	if status != StatusCompleted || result != "INTERRUPTED" {
		t.Fatalf("status = %q, result = %q, want an INTERRUPTED run", status, result)
	}
}

// TestStaleCandidateOfADroppedRunIsNotArmed asserts that the arm write refuses a
// run whose state a drop deleted after the round read its candidate.
func TestStaleCandidateOfADroppedRunIsNotArmed(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	runID, intentKey := seedMeshCellRun(t, pool)
	g := NewIngester(pool, nil, nil)
	g.SetStateDeleter(&prefixRecordingStore{})
	applyMeshPush(t, g, runID, intentKey, meshDeadInstance, meshPush(meshLostEpoch, 40))
	candidates, err := selectMeshCandidates(context.Background(), pool, testCluster, testTenant)
	if err != nil {
		t.Fatalf("select the candidates: %v", err)
	}
	if len(candidates) != 1 || !candidates[0].mesh.hasState() {
		t.Fatalf("candidates = %+v, want one with state", candidates)
	}
	applyMeshPush(t, g, runID, intentKey, meshDeadInstance, runStateDrop(meshLostEpoch))

	armed, err := armMeshRun(context.Background(), pool, candidates[0], time.Now())
	if err != nil {
		t.Fatalf("arm the run: %v", err)
	}
	if _, _, hasResume, _ := readMeshDrop(t, db, runID); armed || hasResume {
		t.Fatalf("armed = %t, resume = %t, want a dropped run with no arm", armed, hasResume)
	}
}

// failingPrefixStore fails the first fails prefix deletes.
type failingPrefixStore struct {
	prefixRecordingStore
	fails atomic.Int32
	done  atomic.Int32
}

func (s *failingPrefixStore) DeletePrefix(context.Context, string) error {
	if s.fails.Add(-1) >= 0 {
		return errors.New("the store does not answer")
	}
	s.done.Add(1)
	return nil
}

// TestFailedDeleteOfADropIsDeliveredAgain asserts that the consumer repeats a
// drop until both prefixes are deleted, and then acknowledges it.
func TestFailedDeleteOfADropIsDeliveredAgain(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	s := startIngestTestServer(t)
	conn, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	if err := EnsureBuildsStream(conn, 1); err != nil {
		t.Fatalf("ensure stream: %v", err)
	}
	store := &failingPrefixStore{}
	// The first delivery deletes one of the two prefixes, and the second one deletes both.
	store.fails.Store(1)
	g := NewIngester(pool, nil, nil)
	g.SetStateDeleter(store)
	runID, intentKey := seedReplicatedRun(t, pool, g, meshProgramPath)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = RunIngestConsumer(ctx, conn, g, nil, 24*time.Hour, nil) }()
	publishBuildEvent(t, conn, newTestEnvelope(t, runID, intentKey, KindRunState, runStateDrop(meshPusherEpoch)))

	waitForRow(t, func() bool {
		info, err := conn.JetStream().ConsumerInfo(bus.BuildsStreamName, RecorderConsumerName)
		return err == nil && store.done.Load() == 3 && info.NumPending == 0 && info.NumAckPending == 0
	})
	if dropped, hasFiles, _, _ := readMeshDrop(t, db, runID); !dropped || hasFiles {
		t.Fatalf("dropped = %t, files = %t, want the drop mark alone", dropped, hasFiles)
	}
}
