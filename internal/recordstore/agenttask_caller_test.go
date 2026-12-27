package recordstore

import (
	"testing"

	"github.com/google/uuid"
)

func TestTaskCallerOwner(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	run := fx.newRun(t)
	step := fx.reserve(t, run)
	fx.link(t, run, step, taskSession{state: "running"})
	before := fx.rows(t, run)

	refuseAll := func(t *testing.T, reason string, edit func(*CrossTenantRequest)) {
		t.Helper()
		for _, kind := range taskKinds {
			req := taskRequestOf(kind, run, step)
			edit(&req)
			fx.wantRefusal(t, req, reason)
		}
		fx.wantSameRows(t, run, before)
	}

	t.Run("Another tenant of the cell gets nothing", func(t *testing.T) {
		seedTenantPlacement(t, fx.db, "search", testNamespace, taskTestCell, cellRunGeneration,
			runningOwnerInstance, runningOwnerInstance, nil)
		refuseAll(t, ReasonNotFound, func(r *CrossTenantRequest) { r.CallerTenant = "search" })
	})
	t.Run("Another job of the same tenant gets nothing", func(t *testing.T) {
		refuseAll(t, ReasonNotFound, func(r *CrossTenantRequest) { r.CallerJobPath = "acme/deploy" })
	})
	t.Run("A run id that is no UUID gets nothing", func(t *testing.T) {
		refuseAll(t, ReasonNotFound, func(r *CrossTenantRequest) { r.CallerRunID = "r1" })
		refuseAll(t, ReasonNotFound, func(r *CrossTenantRequest) { r.CallerRunID = uuid.NewString() })
	})
	t.Run("A cell of another namespace gets nothing", func(t *testing.T) {
		refuseAll(t, ReasonNotOwner, func(r *CrossTenantRequest) { r.Namespace = "cells-b" })
		refuseAll(t, ReasonNotOwner, func(r *CrossTenantRequest) { r.Cell = "cell-b" })
	})
	t.Run("A replacement pod waits for its takeover", func(t *testing.T) {
		refuseAll(t, ReasonNotReady, func(r *CrossTenantRequest) { r.CallerInstance = "pod-new" })
		refuseAll(t, ReasonNotReady, func(r *CrossTenantRequest) { r.CallerInstance = "" })
	})
	t.Run("A build reads no task run of another run", func(t *testing.T) {
		other := fx.newRun(t)
		fx.wantRefusal(t, taskRequestOf(CrossTenantKindTaskStatus, other, step), ReasonNotFound)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, other, step), taskAdmissionCancelled)
		fx.wantSameRows(t, run, before)
	})
	t.Run("A change of the job home keeps the wait", func(t *testing.T) {
		members := fenceScenarioMembers()
		members[0].Instance, members[0].RehydratedInstance = runningOwnerInstance, runningOwnerInstance
		homes := map[string]int32{testJobPath: 1}
		home := memberForJob(newPlacementMembers(members, homes, placementScalars{}), testJobPath)
		if members[0].Cell != taskTestCell || home.Cell == "" || home.Cell == taskTestCell {
			t.Fatalf("the home of the job is the cell %q, want another member than %s", home.Cell, taskTestCell)
		}
		seedTenantPlacementMembers(t, fx.db, testTenant, 9, members, homes)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStatus, run, step), taskAdmissionAccepted)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), taskAdmissionAccepted)
	})
}

// TestTaskCallerAfterAMove runs a real takeover, which moves the run to another
// cell.
func TestTaskCallerAfterAMove(t *testing.T) {
	t.Parallel()

	fx := newUnplacedTaskFixture(t)
	id, key := seedMovedCellRun(t, fx.pool, fx.db)
	run := taskTestRun{id, key}
	fx.markStarted(t, id)
	record := provenanceEnvelope(t, id, key, meshResumeTarget, trustedPayload())
	record.Cell = meshTargetCell
	mustApply(t, fx.g, record)
	step := uuid.NewString()
	fx.exec(t, `
		INSERT INTO varroa.run_agent_tasks
			(run_id, run_created_at, step_id, attempt, cluster, tenant, job_path, admission, start_mode, waited)
		SELECT run_id, created_at, $2, 1, cluster, tenant, job_path, 'pending', 'waited', true
		  FROM varroa.run_intents WHERE run_id = $1`, id, step)
	before := fx.rows(t, run)

	t.Run("The earlier cell loses its right at the move", func(t *testing.T) {
		for _, kind := range taskKinds {
			req := taskRequestOf(kind, run, step)
			req.CallerInstance = meshDeadInstance
			fx.wantRefusal(t, req, ReasonNotOwner)
		}
		fx.wantSameRows(t, run, before)
	})
	target := func(kind, step string) CrossTenantRequest {
		req := taskRequestOf(kind, run, step)
		req.Cell, req.CallerInstance = meshTargetCell, meshResumeTarget
		return req
	}
	t.Run("The target is the owner at its first call", func(t *testing.T) {
		fx.wantAdmission(t, target(CrossTenantKindTaskStatus, step), taskAdmissionPending)
	})
	t.Run("The files of the lost cell do not count", func(t *testing.T) {
		// The request has the epoch and the generation of the files.
		start := target(CrossTenantKindTaskStart, uuid.NewString())
		start.StateGeneration = 1
		fx.exec(t, `UPDATE varroa.runs SET payload = jsonb_set(payload, '{mesh,files}', jsonb_build_array(
			jsonb_build_object('relpath', $2::text, 'state_gen', 9, 'epoch', $4::bigint, 'instance', $5::text),
			jsonb_build_object('relpath', $3::text, 'state_gen', 9, 'epoch', $4::bigint, 'instance', $5::text)))
			WHERE run_id = $1`, id, meshProgramPath, meshBuildRecordPath, meshPusherEpoch, meshDeadInstance)
		fx.wantRefusal(t, start, ReasonNotReady)
		fx.wantRows(t, run, 1)
		fx.wantAdmission(t, target(CrossTenantKindTaskStatus, step), taskAdmissionPending)

		// The Jenkins process of the target can be older than the lost one.
		start.StateEpoch = meshPusherEpoch - 1000
		fx.wantRefusal(t, start, ReasonNotReady)
		fx.push(t, run, meshResumeTarget, start.StateEpoch, 1)
		fx.wantAdmission(t, start, taskAdmissionPending)
	})
}

func TestTaskCallerCluster(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	run := fx.newRun(t)
	step := fx.reserve(t, run)
	fx.link(t, run, step, taskSession{state: "completed", result: `{"ok":true}`})
	// The run, its row, and its placement are of the member cluster, so each
	// request below is valid in each other field.
	const member = "member-b"
	fx.exec(t, `UPDATE varroa.run_intents SET cluster = $2 WHERE run_id = $1`, run.id, member)
	fx.exec(t, `UPDATE varroa.runs SET cluster = $2 WHERE run_id = $1`, run.id, member)
	fx.exec(t, `UPDATE varroa.run_agent_tasks SET cluster = $2 WHERE run_id = $1`, run.id, member)
	fx.exec(t, `UPDATE varroa.tenant_placements SET cluster = $2 WHERE tenant = $1`, testTenant, member)
	before := fx.rows(t, run)
	from := func(kind, step string) CrossTenantRequest {
		req := taskRequestOf(kind, run, step)
		req.Cluster = member
		return req
	}

	t.Run("A build on a member cluster starts no task", func(t *testing.T) {
		fx.wantRefusal(t, from(CrossTenantKindTaskStart, uuid.NewString()), ReasonNotCore)
		fx.wantSameRows(t, run, before)
	})
	t.Run("Each other operation from a member cluster gets nothing", func(t *testing.T) {
		for _, kind := range taskKinds {
			fx.wantRefusal(t, from(kind, step), ReasonNotCore)
		}
		join := from(CrossTenantKindTaskStatus, step)
		join.Join, join.JoinID = true, uuid.NewString()
		join.StateEpoch, join.StateGeneration = meshPusherEpoch, taskTestGeneration
		fx.wantRefusal(t, join, ReasonNotCore)
		fx.wantSameRows(t, run, before)
	})
	t.Run("A recorder with no cluster name answers no build", func(t *testing.T) {
		deps := AgentTaskDeps{AgentTasks: true}
		req := from(CrossTenantKindTaskStatus, step)
		req.Cluster = ""
		if got := taskRequestRefusal(deps, req); got == nil || got.ReasonCode != ReasonNotCore {
			t.Fatalf("refusal = %+v, want NOT_CORE", got)
		}
	})
}
