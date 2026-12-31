package recordstore

import (
	"testing"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
)

// TestAttemptNeedsItsCheckpoint sends the second attempt of a step whose first one was
// skipped. The flow program and the build record of the mesh record come from two
// pushes, in both orders.
func TestAttemptNeedsItsCheckpoint(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	const next = taskTestGeneration + 2
	for _, order := range [][2]string{{meshProgramPath, meshBuildRecordPath}, {meshBuildRecordPath, meshProgramPath}} {
		t.Run("the first file is "+order[0], func(t *testing.T) {
			run := fx.newRun(t)
			push := func(path string, generation int64) {
				file := meshPush(meshPusherEpoch, generation)
				file.RelPath = path
				applyMeshPush(t, fx.g, run.id, run.key, runningOwnerInstance, file)
			}
			// The runner skips the first attempt and starts the second one.
			sessions := map[int]uuid.UUID{}
			runner := &taskRunner{onStart: func(ask pipeapi.StartAsk) (pipeapi.StartReply, error) {
				attempt, state, outcome := ask.Caller.Attempt, "skipped", pipeapi.OutcomeSkipped
				if attempt > 1 {
					state, outcome = "running", pipeapi.OutcomeCreated
				}
				if _, repeated := sessions[attempt]; repeated {
					t.Errorf("a second ask for the attempt %d", attempt)
				}
				sessions[attempt] = fx.buildAttempt(t, run, ask.Caller.StepID, attempt, state, nil)
				return pipeapi.StartReply{Outcome: outcome, SessionID: sessions[attempt].String()}, nil
			}}
			starts := fx.startWorker(runner)

			first := taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString())
			fx.exec(t, `UPDATE varroa.run_intents SET incarnation = 'uid-1' WHERE run_id = $1`, run.id)
			fx.wantAdmission(t, first, taskAdmissionPending)
			doJobs(starts.next)
			wantFirst := func() {
				t.Helper()
				for _, kind := range []string{CrossTenantKindTaskStart, CrossTenantKindTaskStatus} {
					req := first
					req.Kind = kind
					if got := fx.wantAdmission(t, req, taskAdmissionAccepted); got.State != "skipped" || got.SkipReason != "concurrency" ||
						got.TaskRun != sessions[1].String() {
						t.Fatalf("%s of the attempt 1 = %+v, want its skipped run", kind, got)
					}
				}
			}
			wantFirst()

			second := first
			second.Attempt, second.StateGeneration = 2, next
			before := fx.wantRows(t, run, 1)
			notReady := func() {
				t.Helper()
				fx.wantRefusal(t, second, ReasonNotReady)
				fx.wantSameRows(t, run, before)
			}
			// Both files are of the attempt 1.
			notReady()
			push(order[0], next)
			notReady()
			push(order[0], next+1)
			push(order[1], next-1)
			// One file is after the checkpoint, and one is before it.
			notReady()
			push(order[1], next)
			fx.wantAdmission(t, second, taskAdmissionPending)
			fx.wantAdmission(t, second, taskAdmissionPending)
			fx.wantRows(t, run, 2)
			wantFirst()

			doJobs(starts.next)
			for range 2 {
				if got := fx.wantAdmission(t, second, taskAdmissionAccepted); got.State != "running" || got.TaskRun != sessions[2].String() {
					t.Fatalf("the attempt 2 = %+v, want its running task run", got)
				}
			}
			wantFirst()
			fx.wantRows(t, run, 2)
			doJobs(starts.next)
			if len(runner.starts) != 2 || len(sessions) != 2 {
				t.Fatalf("asks = %+v, want one for each attempt", runner.starts)
			}
		})
	}
}
