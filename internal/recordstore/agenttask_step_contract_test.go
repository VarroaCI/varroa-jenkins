package recordstore

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
)

// stepRequest reads one request that the plugin tests wrote, and gives it the
// caller fields of the gateway and the coordinates of run. A field that the
// recorder does not know fails the test.
func stepRequest(t *testing.T, file string, run taskTestRun) CrossTenantRequest {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "agenttask_step", file))
	if err != nil {
		t.Fatalf("read the request: %v", err)
	}
	var req CrossTenantRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	if id, err := uuid.Parse(req.StepID); err != nil || id.String() != req.StepID {
		t.Fatalf("%s has the step id %q", file, req.StepID)
	}
	if req.CallerJobPath == "" || req.CallerRunID == "" || req.Attempt != 1 {
		t.Fatalf("%s misses a field of the key: %+v", file, req)
	}
	req.Cluster, req.Namespace, req.Cell = testCluster, testNamespace, taskTestCell
	req.CallerTenant, req.PlacementGeneration = testTenant, cellRunGeneration
	req.CallerInstance = runningOwnerInstance
	req.CallerJobPath, req.CallerRunID = testJobPath, run.id.String()
	return req
}

// newRunWithNoState gives a RUNNING run whose cell pushed no file yet.
func (fx *taskFixture) newRunWithNoState(t *testing.T) taskTestRun {
	t.Helper()
	id, key := seedOwnedRun(t, fx.pool, runningOwnerInstance, cellRunGeneration)
	fx.markStarted(t, id)
	mustApply(t, fx.g, provenanceEnvelope(t, id, key, runningOwnerInstance, trustedPayload()))
	return taskTestRun{id, key}
}

// pushProgram stores the flow program alone, so the build record is older.
func (fx *taskFixture) pushProgram(t *testing.T, run taskTestRun, req CrossTenantRequest) {
	t.Helper()
	applyMeshPush(t, fx.g, run.id, run.key, req.CallerInstance, meshPush(req.StateEpoch, req.StateGeneration))
}

func (fx *taskFixture) wantNoSession(t *testing.T, run taskTestRun) {
	t.Helper()
	var n int
	if err := fx.db.QueryRow(`SELECT count(*) FROM varroa.agent_sessions WHERE context->'caller'->>'runID' = $1`,
		run.id.String()).Scan(&n); err != nil || n != 0 {
		t.Fatalf("sessions = %d, error %v, want none", n, err)
	}
}

// TestStepContract sends the bytes that the plugin tests compare with the
// requests of the step. A renamed field of one side therefore fails one of the
// two tests.
func TestStepContract(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)

	t.Run("start_fields", func(t *testing.T) {
		run := fx.newRunWithNoState(t)
		req := stepRequest(t, "start.json", run)
		if req.Kind != CrossTenantKindTaskStart || req.StateEpoch == 0 || req.StateGeneration == 0 ||
			req.Task != "review" || req.Wait == nil || !*req.Wait || req.StageID == "" {
			t.Fatalf("start = %+v", req)
		}
		if want := `{"pr":"7","title":"A \"quoted\" title"}`; string(req.Inputs) != want {
			t.Fatalf("inputs = %s, want %s", req.Inputs, want)
		}
	})
	t.Run("qualified_name", func(t *testing.T) {
		fx.exportsOf(t, "uid-beta", "[]")
		run := fx.newRunWithNoState(t)
		start := stepRequest(t, "start_qualified.json", run)
		if start.Task != "beta/review" {
			t.Fatalf("start = %+v, want the task beta/review", start)
		}
		fx.push(t, run, runningOwnerInstance, start.StateEpoch, start.StateGeneration)
		fx.wantRefusal(t, start, ReasonTaskNotAvailable)
		fx.wantRows(t, run, 0)
		fx.exportsOf(t, "uid-beta", `[{"tasks":["review"],"callers":["`+testTenant+`"]}]`)
		if got := fx.wantAdmission(t, start, taskAdmissionPending); got.Tenant != "beta" || got.Task != "review" {
			t.Fatalf("answer = %+v, want the task beta/review", got)
		}
		var uid string
		if err := fx.db.QueryRow(`SELECT task_tenant_uid FROM varroa.run_agent_tasks WHERE run_id = $1`, run.id).Scan(&uid); err != nil || uid != "uid-beta" {
			t.Fatalf("stored tenant UID = %q, error %v, want uid-beta", uid, err)
		}
	})
	t.Run("late_push", func(t *testing.T) {
		run := fx.newRunWithNoState(t)
		start := stepRequest(t, "start.json", run)
		fx.wantRefusal(t, start, ReasonNotReady)
		fx.pushProgram(t, run, start)
		fx.wantRefusal(t, start, ReasonNotReady)
		fx.wantRows(t, run, 0)
		fx.push(t, run, runningOwnerInstance, start.StateEpoch, start.StateGeneration)
		fx.wantAdmission(t, start, taskAdmissionPending)
		fx.wantAdmission(t, stepRequest(t, "status.json", run), taskAdmissionPending)
		fx.wantAdmission(t, start, taskAdmissionPending)
		fx.wantRows(t, run, 1)
	})
	t.Run("dropped_state", func(t *testing.T) {
		drop := func(run taskTestRun, epoch int64) {
			env := newTestEnvelope(t, run.id, run.key, KindRunState, runStateDrop(epoch))
			env.CellInstance = runningOwnerInstance
			mustApply(t, fx.g, env)
		}
		before := fx.newRunWithNoState(t)
		start := stepRequest(t, "start.json", before)
		drop(before, start.StateEpoch)
		fx.push(t, before, runningOwnerInstance, start.StateEpoch, start.StateGeneration)
		fx.wantRefusal(t, start, ReasonNotReady)
		fx.wantRows(t, before, 0)

		after := fx.newRunWithNoState(t)
		start = stepRequest(t, "start.json", after)
		fx.push(t, after, runningOwnerInstance, start.StateEpoch, start.StateGeneration)
		fx.wantAdmission(t, start, taskAdmissionPending)
		drop(after, start.StateEpoch)
		fx.wantAdmission(t, start, taskAdmissionPending)
		fx.wantAdmission(t, stepRequest(t, "status.json", after), taskAdmissionPending)
	})
	t.Run("moved_build", func(t *testing.T) {
		moved := newUnplacedTaskFixture(t)
		id, key := seedMovedCellRun(t, moved.pool, moved.db)
		run := taskTestRun{id, key}
		moved.markStarted(t, id)
		record := provenanceEnvelope(t, id, key, meshResumeTarget, trustedPayload())
		record.Cell = meshTargetCell
		mustApply(t, moved.g, record)

		earlier := stepRequest(t, "start.json", run)
		earlier.CallerInstance = meshDeadInstance
		moved.wantRefusal(t, earlier, ReasonNotOwner)

		target := func(file string) CrossTenantRequest {
			req := stepRequest(t, file, run)
			req.Cell, req.CallerInstance = meshTargetCell, meshResumeTarget
			return req
		}
		start := target("start_after_move.json")
		if start.StateEpoch >= earlier.StateEpoch || start.StepID != earlier.StepID {
			t.Fatalf("the start after the move has the epoch %d and the step %s", start.StateEpoch, start.StepID)
		}
		moved.wantRefusal(t, start, ReasonNotReady)
		moved.push(t, run, meshResumeTarget, start.StateEpoch, start.StateGeneration)
		moved.wantAdmission(t, start, taskAdmissionPending)
		moved.wantAdmission(t, target("status.json"), taskAdmissionPending)
		moved.wantAdmission(t, target("cancel.json"), taskAdmissionPending)
	})
	t.Run("three_cancels", func(t *testing.T) {
		run := fx.newRunWithNoState(t)
		start := stepRequest(t, "start.json", run)
		fx.push(t, run, runningOwnerInstance, start.StateEpoch, start.StateGeneration)
		fx.wantAdmission(t, start, taskAdmissionPending)
		cancel := stepRequest(t, "cancel.json", run)
		sent := fx.sent.count()
		fx.wantAdmission(t, cancel, taskAdmissionPending)
		if row := fx.oneRow(t, run); row.CancelRequestedAt == nil || row.CancelReason != taskCancelStepStopped {
			t.Fatalf("row = %+v, want a cancel request of the step", row)
		}
		rows := fx.wantRows(t, run, 1)
		fx.wantAdmission(t, cancel, taskAdmissionPending)
		fx.wantAdmission(t, cancel, taskAdmissionPending)
		fx.wantSameRows(t, run, rows)
		if got := fx.sent.count() - sent; got != 1 {
			t.Fatalf("notifications = %d, want 1", got)
		}
	})
	t.Run("killed_build", func(t *testing.T) {
		run := fx.newRunWithNoState(t)
		start := stepRequest(t, "start.json", run)
		fx.push(t, run, runningOwnerInstance, start.StateEpoch, start.StateGeneration)
		fx.wantAdmission(t, start, taskAdmissionPending)
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET task_tenant_uid = 'uid-1' WHERE run_id = $1`, run.id)
		session := fx.buildSession(t, run, start.StepID, "running", nil)
		if !fx.linkSession(t, run, start.StepID, session) {
			t.Fatal("the session was not linked")
		}
		// The step of a killed build sends no request.
		fx.setEnd(t, run, "COMPLETED", "ABORTED", "")
		runner := &taskRunner{}
		cancels := fx.cancelWorker(runner)
		fx.round(t, cancels)
		doJobs(cancels.next)
		if row := fx.oneRow(t, run); row.CancelRequestedAt == nil {
			t.Fatalf("row = %+v, want a cancel request", row)
		}
		if len(runner.cancels) != 1 || runner.cancels[0].SessionID != session.String() {
			t.Fatalf("cancels = %+v, want one for %s", runner.cancels, session)
		}
	})

	t.Run("A credential that allows forks does not open the door", func(t *testing.T) {
		task := v1alpha1.AgentTaskSpec{Reach: []v1alpha1.AgentTaskReach{{Host: "api.example.com", AllowForks: true}}}
		// The runner starts each run that the credentials of the task permit.
		runner := &taskRunner{onStart: func(ask pipeapi.StartAsk) (pipeapi.StartReply, error) {
			if ask.BuildClass == buildClassFork && !task.Reach[0].AllowForks {
				return pipeapi.StartReply{}, errNoTaskAnswer
			}
			return pipeapi.StartReply{}, nil
		}}
		start := func(payload RunProvenancePayload) (taskTestRun, CrossTenantRequest) {
			run := fx.newRunOf(t, payload)
			req := stepRequest(t, "start.json", run)
			req.StateEpoch, req.StateGeneration = meshPusherEpoch, taskTestGeneration
			return run, req
		}
		fork, req := start(classPayload(buildClassFork))
		fx.wantRefusal(t, req, ReasonFork)
		fx.wantRows(t, fork, 0)
		trusted := trustedPayload()
		trusted.TrustedCommit = strings.Repeat("a", 40)
		own, req := start(trusted)
		fx.wantAdmission(t, req, taskAdmissionPending)
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET task_tenant_uid = 'uid-1' WHERE run_id = $1`, own.id)
		starts := fx.startWorker(runner)
		doJobs(starts.next)
		asked := func(run taskTestRun) bool {
			return slices.ContainsFunc(runner.starts, func(a pipeapi.StartAsk) bool { return a.Caller.RunID == run.id.String() })
		}
		if asked(fork) || !asked(own) {
			t.Fatalf("asks = %+v, want one for the build of the repository and none for the fork", runner.starts)
		}
	})

	// The files of a join name the step of the start file alone.
	startOf := func(t *testing.T) (taskTestRun, string, uuid.UUID) {
		t.Helper()
		run := fx.newRunWithNoState(t)
		start := stepRequest(t, "start_no_wait.json", run)
		if start.Wait == nil || *start.Wait || start.Join || start.JoinID != "" {
			t.Fatalf("start = %+v, want wait: false", start)
		}
		fx.push(t, run, runningOwnerInstance, start.StateEpoch, start.StateGeneration)
		fx.wantAdmission(t, start, taskAdmissionPending)
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET task_tenant_uid = 'uid-1' WHERE run_id = $1`, run.id)
		session := fx.buildSession(t, run, start.StepID, "running", nil)
		if !fx.linkSession(t, run, start.StepID, session) {
			t.Fatal("the session was not linked")
		}
		if row := fx.oneRow(t, run); row.StartMode != taskStartModeStarted || row.Waited {
			t.Fatalf("row = %+v, want the start mode started", row)
		}
		return run, start.StepID, session
	}
	t.Run("join_fields", func(t *testing.T) {
		run, step, _ := startOf(t)
		join, cancel := stepRequest(t, "join.json", run), stepRequest(t, "cancel_join.json", run)
		if join.Kind != CrossTenantKindTaskStatus || !join.Join || join.StateEpoch == 0 || join.StateGeneration == 0 ||
			join.StepID != step || join.JoinID == step {
			t.Fatalf("join = %+v", join)
		}
		if cancel.Kind != CrossTenantKindTaskCancel || cancel.Join || cancel.JoinID != join.JoinID || cancel.StepID != step {
			t.Fatalf("cancel = %+v, want the id of the join %s", cancel, join.JoinID)
		}
	})
	t.Run("stopped_join", func(t *testing.T) {
		run, _, _ := startOf(t)
		join, cancel := stepRequest(t, "join.json", run), stepRequest(t, "cancel_join.json", run)
		// The stop before the first status, and its repeat after a lost reply.
		for range 2 {
			fx.wantRefusal(t, cancel, ReasonNotWaited)
		}
		fx.wantAdmission(t, join, taskAdmissionCancelled)
		if row := fx.oneRow(t, run); row.Waited || row.CancelRequestedAt != nil {
			t.Fatalf("row = %+v, want a free task run", row)
		}
	})
	t.Run("stopped_effective_join", func(t *testing.T) {
		run, step, session := startOf(t)
		join, cancel := stepRequest(t, "join.json", run), stepRequest(t, "cancel_join.json", run)
		if got := fx.wantAdmission(t, join, taskAdmissionAccepted); got.State != "running" {
			t.Fatalf("answer = %+v", got)
		}
		// The stop of the start is no stop of the join.
		plain := cancel
		plain.JoinID = ""
		fx.wantRefusal(t, plain, ReasonNotWaited)
		if row := fx.oneRow(t, run); row.CancelRequestedAt != nil {
			t.Fatalf("row = %+v, want no cancel request", row)
		}
		fx.wantAdmission(t, cancel, taskAdmissionAccepted)
		wantCancel(t, fx, run, step)
		rows := fx.rows(t, run)
		fx.wantAdmission(t, cancel, taskAdmissionAccepted)
		fx.wantSameRows(t, run, rows)
		fx.endSession(t, session, "cancelled")
		if got := fx.wantAdmission(t, cancel, taskAdmissionAccepted); got.State != "cancelled" {
			t.Fatalf("answer = %+v, want the end state", got)
		}
	})
	t.Run("stopped_join_of_a_failed_start", func(t *testing.T) {
		run := fx.newRunWithNoState(t)
		start := stepRequest(t, "start_no_wait.json", run)
		fx.push(t, run, runningOwnerInstance, start.StateEpoch, start.StateGeneration)
		fx.wantAdmission(t, start, taskAdmissionPending)
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET admission = 'refused', admission_reason = 'EXPIRED' WHERE run_id = $1`, run.id)
		rows := fx.rows(t, run)
		fx.wantAdmission(t, stepRequest(t, "cancel_join.json", run), taskAdmissionRefused)
		fx.wantAdmission(t, stepRequest(t, "join.json", run), taskAdmissionRefused)
		fx.wantSameRows(t, run, rows)
	})

	for _, name := range []string{"kill_before_repair", "abort_before_repair"} {
		t.Run(name, func(t *testing.T) {
			run := fx.newRunWithNoState(t)
			late := stepRequest(t, "start.json", run)
			fx.pushProgram(t, run, late)
			calls := fx.reservations
			if name == "kill_before_repair" {
				fx.wantRefusal(t, late, ReasonNotReady)
				fx.wantRows(t, run, 0)
			} else {
				cancel := stepRequest(t, "cancel_before_resume.json", run)
				if cancel.Kind != CrossTenantKindTaskCancel || cancel.StepID != late.StepID {
					t.Fatalf("cancel = %+v", cancel)
				}
				fx.wantAdmission(t, cancel, taskAdmissionCancelled)
				marker := fx.wantRows(t, run, 1)
				fx.wantAdmission(t, late, taskAdmissionCancelled)
				fx.push(t, run, runningOwnerInstance, late.StateEpoch, late.StateGeneration)
				fx.wantAdmission(t, late, taskAdmissionCancelled)
				fx.wantSameRows(t, run, marker)
			}
			if fx.reservations != calls {
				t.Fatal("the late start woke the start worker")
			}
			runner := &taskRunner{}
			starts := fx.startWorker(runner)
			doJobs(starts.next)
			if slices.ContainsFunc(runner.starts, func(a pipeapi.StartAsk) bool { return a.Caller.RunID == run.id.String() }) {
				t.Fatalf("the recorder asked for a start: %+v", runner.starts)
			}
			fx.wantNoSession(t, run)
		})
	}
}

// TestOldPluginRequests sends the requests of a plugin with no join. Each answer
// is the one that a recorder with no join gives, and the row has a waited start.
func TestOldPluginRequests(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	body := func(req CrossTenantRequest) string {
		resp := fx.call(t, req)
		raw, err := json.Marshal(resp)
		if err != nil {
			t.Fatalf("encode the answer: %v", err)
		}
		return string(raw)
	}
	pending := func(kind string) string {
		return `{"kind":"` + kind + `","task":{"admission":"pending","task":"review","tenant":"acme"}}`
	}
	cancelled := func(kind string) string { return `{"kind":"` + kind + `","task":{"admission":"cancelled"}}` }
	want := func(t *testing.T, run taskTestRun, file, answer string) {
		t.Helper()
		req := stepRequest(t, file, run)
		if req.Join || req.JoinID != "" {
			t.Fatalf("%s is no request of an old plugin: %+v", file, req)
		}
		if got := body(req); got != answer {
			t.Fatalf("%s: answer = %s, want %s", file, got, answer)
		}
	}
	ready := func(t *testing.T, start string) taskTestRun {
		t.Helper()
		run := fx.newRunWithNoState(t)
		req := stepRequest(t, start, run)
		fx.push(t, run, runningOwnerInstance, req.StateEpoch, req.StateGeneration)
		return run
	}

	for _, start := range []string{"start.json", "start_after_move.json"} {
		t.Run(start, func(t *testing.T) {
			run := ready(t, start)
			want(t, run, start, pending("task_start"))
			want(t, run, start, pending("task_start"))
			want(t, run, "status.json", pending("task_status"))
			if row := fx.oneRow(t, run); row.StartMode != taskStartModeWaited || !row.Waited || len(row.Joins) != 0 {
				t.Fatalf("row = %+v, want a waited start with no join", row)
			}
			want(t, run, "cancel.json", pending("task_cancel"))
			if row := fx.oneRow(t, run); row.CancelReason != taskCancelStepStopped {
				t.Fatalf("row = %+v, want the cancel of the step", row)
			}
		})
	}
	t.Run("cancel_before_resume.json", func(t *testing.T) {
		run := ready(t, "start.json")
		want(t, run, "cancel_before_resume.json", cancelled("task_cancel"))
		want(t, run, "start.json", cancelled("task_start"))
		want(t, run, "status.json", cancelled("task_status"))
	})
	t.Run("status.json", func(t *testing.T) {
		want(t, fx.newRun(t), "status.json",
			`{"kind":"task_status","reason_code":"NOT_FOUND","message":"this run started no task run with this step"}`)
	})
}
