package recordstore

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCheckpointAdmitsAStart(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	startAt := func(run taskTestRun, generation int64) CrossTenantRequest {
		req := taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString())
		req.StateGeneration = generation
		return req
	}

	t.Run("A start waits for its push", func(t *testing.T) {
		run := fx.newRun(t)
		req := startAt(run, taskTestGeneration+1)
		fx.wantRefusal(t, req, ReasonNotReady)
		fx.wantRows(t, run, 0)
		fx.push(t, run, runningOwnerInstance, meshPusherEpoch, taskTestGeneration+1)
		fx.wantAdmission(t, req, taskAdmissionPending)
	})
	t.Run("One file alone is not enough", func(t *testing.T) {
		for _, path := range []string{meshProgramPath, meshBuildRecordPath} {
			run := fx.newRun(t)
			push := meshPush(meshPusherEpoch, taskTestGeneration+1)
			push.RelPath = path
			applyMeshPush(t, fx.g, run.id, run.key, runningOwnerInstance, push)
			fx.wantRefusal(t, startAt(run, taskTestGeneration+1), ReasonNotReady)
			fx.wantRows(t, run, 0)
		}
	})
	t.Run("A request with no checkpoint has no effect", func(t *testing.T) {
		run := fx.newRun(t)
		for _, edit := range []func(*CrossTenantRequest){
			func(r *CrossTenantRequest) { r.StateEpoch, r.StateGeneration = 0, 0 },
			func(r *CrossTenantRequest) { r.StateEpoch = 0 },
			func(r *CrossTenantRequest) { r.StateGeneration = 0 },
		} {
			req := startAt(run, taskTestGeneration)
			edit(&req)
			fx.wantRefusal(t, req, ReasonNotReady)
		}
		fx.wantRows(t, run, 0)
	})
	t.Run("An entry with no instance does not count", func(t *testing.T) {
		for _, entry := range []string{"0", "1"} {
			run := fx.newRun(t)
			fx.exec(t, `UPDATE varroa.runs SET payload = payload #- ARRAY['mesh','files',$2::text,'instance'] WHERE run_id = $1`, run.id, entry)
			fx.wantRefusal(t, startAt(run, taskTestGeneration), ReasonNotReady)
			fx.wantRows(t, run, 0)
		}
	})
	t.Run("The cap removed the stored state", func(t *testing.T) {
		run := fx.newRun(t)
		// A report above the cap makes the recorder run applyRunStateCap.
		over := meshPush(meshPusherEpoch, taskTestGeneration+1)
		over.Bytes = runStateCapBytes + 1
		applyMeshPush(t, fx.g, run.id, run.key, runningOwnerInstance, over)
		if at, reason, _ := readMeshCapState(t, fx.db, run.id); at != "null" || reason != runStateCapReason {
			t.Fatalf("mesh record after the cap: state_at %q, rejected_reason %q", at, reason)
		}
		if n := len(readMeshFiles(t, fx.db, run.id)); n != 2 {
			t.Fatalf("the cap kept %d entries, want 2, so the entries alone would pass", n)
		}
		req := startAt(run, taskTestGeneration)
		fx.wantRefusal(t, req, ReasonNotReady)

		fx.push(t, run, runningOwnerInstance, meshPusherEpoch, taskTestGeneration+2)
		if at, reason, _ := readMeshCapState(t, fx.db, run.id); at == "null" || reason != runStateCapReason {
			t.Fatalf("mesh record after a later report: state_at %q, rejected_reason %q", at, reason)
		}
		fx.wantRefusal(t, req, ReasonNotReady)
		fx.wantRows(t, run, 0)
	})
	t.Run("A late request of the earlier process admits nothing", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		fx.push(t, run, runningOwnerInstance, meshPusherEpoch+5000, 1)
		fx.push(t, run, runningOwnerInstance, meshPusherEpoch+5000, taskTestGeneration+3)
		fx.wantRefusal(t, startAt(run, taskTestGeneration), ReasonNotReady)
		fx.wantRows(t, run, 1)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStart, run, step), taskAdmissionPending)
	})
	t.Run("A repeated spool record does not count", func(t *testing.T) {
		run := fx.newRun(t)
		req := startAt(run, taskTestGeneration+1)
		fx.push(t, run, runningOwnerInstance, meshPusherEpoch, taskTestGeneration)
		fx.wantRefusal(t, req, ReasonNotReady)
	})
	t.Run("A dropped state holds no step", func(t *testing.T) {
		run := fx.newRun(t)
		drop := newTestEnvelope(t, run.id, run.key, KindRunState, runStateDrop(meshPusherEpoch))
		drop.CellInstance = runningOwnerInstance
		mustApply(t, fx.g, drop)
		fx.wantRefusal(t, startAt(run, taskTestGeneration), ReasonNotReady)
	})
}

func TestCheckpointNeedsStoredState(t *testing.T) {
	t.Parallel()

	now := time.Now()
	record := func() runMeshRecord {
		return runMeshRecord{StateAt: &now, Files: []runStateFile{
			{RelPath: meshProgramPath, StateGen: 8, Epoch: 100, Instance: "pod-a"},
			{RelPath: meshBuildRecordPath, StateGen: 9, Epoch: 100, Instance: "pod-a"},
		}}
	}
	tests := []struct {
		name string
		edit func(*runMeshRecord)
		want bool
	}{
		{"both entries pass", func(*runMeshRecord) {}, true},
		{"no state_at", func(r *runMeshRecord) { r.StateAt = nil }, false},
		{"a state_at with a rejected_reason", func(r *runMeshRecord) { r.RejectedReason = runStateCapReason }, false},
		{"an earlier owner with the same epoch", func(r *runMeshRecord) { r.Files[0].Instance = "pod-old" }, false},
		{"another epoch", func(r *runMeshRecord) { r.Files[1].Epoch = 101 }, false},
		{"an earlier generation", func(r *runMeshRecord) { r.Files[1].StateGen = 7 }, false},
		{"a file of a stage", func(r *runMeshRecord) { r.Files[0].RelPath = "jobs/j/builds/7/workflow/program.dat.xml" }, false},
		{"no files", func(r *runMeshRecord) { r.Files = nil }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := record()
			tt.edit(&rec)
			if got := meshHoldsCheckpoint(rec, "pod-a", 100, 8); got != tt.want {
				t.Fatalf("meshHoldsCheckpoint = %v, want %v", got, tt.want)
			}
		})
	}
	t.Run("an empty owner", func(t *testing.T) {
		rec := record()
		rec.Files[0].Instance, rec.Files[1].Instance = "", ""
		if meshHoldsCheckpoint(rec, "", 100, 8) {
			t.Fatal("an empty owner passes with entries that name no instance")
		}
	})
}
