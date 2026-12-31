package recordstore

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// markEnd runs the synthetic end of the sweep with reason on run.
func (fx *taskFixture) markEnd(t *testing.T, run taskTestRun, reason string) {
	t.Helper()
	fx.exec(t, `UPDATE varroa.runs SET heartbeat_received_at = NULL WHERE run_id = $1`, run.id)
	changed, err := markInterrupted(context.Background(), fx.pool, fetchRunningCandidate(t, fx.pool, run.id), reason, time.Now(), "")
	if err != nil || !changed {
		t.Fatalf("mark %s: changed %v, error %v", reason, changed, err)
	}
}

func (fx *taskFixture) complete(t *testing.T, run taskTestRun) {
	t.Helper()
	fx.completeWith(t, run, "SUCCESS")
}

// completeWith ends run by its owner.
func (fx *taskFixture) completeWith(t *testing.T, run taskTestRun, result string) {
	t.Helper()
	env := newTestEnvelope(t, run.id, run.key, KindRunCompleted, RunCompletedPayload{Result: strPtr(result)})
	env.CellInstance = runningOwnerInstance
	mustApply(t, fx.g, env)
}

// TestTaskRunState has one case for each cell of the state table, and each case
// reads the run from the database.
func TestTaskRunState(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	set := func(query string) func(*testing.T, taskTestRun) {
		return func(t *testing.T, run taskTestRun) { t.Helper(); fx.exec(t, query, run.id) }
	}
	mark := func(reason string) func(*testing.T, taskTestRun) {
		return func(t *testing.T, run taskTestRun) { t.Helper(); fx.markEnd(t, run, reason) }
	}
	const noRecord = `UPDATE varroa.runs SET build_class = NULL WHERE run_id = $1`
	tests := []struct {
		name string
		edit func(*testing.T, taskTestRun)
		// start is the reason of a new start, and other is the one of each other
		// call. An empty text means that the call passes.
		start, other string
	}{
		{"no runs row", set(`DELETE FROM varroa.runs WHERE run_id = $1`), ReasonNotReady, ReasonNotReady},
		{"the status QUEUED", set(`UPDATE varroa.runs SET status = 'QUEUED' WHERE run_id = $1`), ReasonNotReady, ReasonNotReady},
		{"no provenance record", set(noRecord), ReasonNotReady, ReasonNotReady},
		{"no start mark", set(`UPDATE varroa.run_intents SET start_marked_at = NULL WHERE run_id = $1`), ReasonNotReady, ReasonNotReady},
		{"the status RUNNING", func(*testing.T, taskTestRun) {}, "", ""},
		{"start-lost", mark(ReasonStartLost), ReasonRunEnded, ""},
		{"heartbeat-lost", mark(ReasonHeartbeatLost), ReasonRunEnded, ""},
		{"cell-lost", mark(ReasonCellLost), ReasonRunEnded, ReasonRunEnded},
		{"COMPLETED", func(t *testing.T, run taskTestRun) { t.Helper(); fx.complete(t, run) }, ReasonRunEnded, ReasonRunEnded},
		{"heartbeat-lost and then the completion of the owner", func(t *testing.T, run taskTestRun) {
			t.Helper()
			fx.markEnd(t, run, ReasonHeartbeatLost)
			fx.complete(t, run)
		}, ReasonRunEnded, ReasonRunEnded},
		{"DUPLICATE", set(`UPDATE varroa.runs SET status = 'DUPLICATE' WHERE run_id = $1`), ReasonRunEnded, ReasonRunEnded},
		// A run can match two lines. A final end wins over a missing record, and
		// a missing record wins over a provisional end.
		{"COMPLETED with no provenance record", func(t *testing.T, run taskTestRun) {
			t.Helper()
			fx.complete(t, run)
			fx.exec(t, noRecord, run.id)
		}, ReasonRunEnded, ReasonRunEnded},
		{"heartbeat-lost with no provenance record", func(t *testing.T, run taskTestRun) {
			t.Helper()
			fx.markEnd(t, run, ReasonHeartbeatLost)
			fx.exec(t, noRecord, run.id)
		}, ReasonNotReady, ReasonNotReady},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run := fx.newRun(t)
			step := fx.reserve(t, run)
			tt.edit(t, run)
			before := fx.rows(t, run)

			start := taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString())
			if tt.start != "" {
				fx.wantRefusal(t, start, tt.start)
				fx.wantSameRows(t, run, before)
			} else {
				fx.wantAdmission(t, start, taskAdmissionPending)
			}
			for _, kind := range taskKinds {
				if tt.other != "" {
					fx.wantRefusal(t, taskRequestOf(kind, run, step), tt.other)
				} else {
					fx.wantAdmission(t, taskRequestOf(kind, run, step), taskAdmissionPending)
				}
			}
			if tt.other != "" {
				fx.wantRefusal(t, taskRequestOf(CrossTenantKindTaskCancel, run, uuid.NewString()), tt.other)
				fx.wantSameRows(t, run, before)
			}
		})
	}

	t.Run("A provisional mark keeps the wait", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		fx.link(t, run, step, taskSession{state: "running"})
		fx.markEnd(t, run, ReasonHeartbeatLost)
		if got := fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStatus, run, step), taskAdmissionAccepted); got.State != "running" {
			t.Fatalf("state = %q, want running", got.State)
		}
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), taskAdmissionAccepted)
	})
	t.Run("A provisional mark admits no new start", func(t *testing.T) {
		run := fx.newRun(t)
		fx.markEnd(t, run, ReasonHeartbeatLost)
		fx.wantRefusal(t, taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString()), ReasonRunEnded)
		fx.wantRows(t, run, 0)
	})
	t.Run("A duplicate run owns no task", func(t *testing.T) {
		run := fx.newRun(t)
		fx.exec(t, `UPDATE varroa.runs SET status = 'DUPLICATE' WHERE run_id = $1`, run.id)
		for _, kind := range taskKinds {
			fx.wantRefusal(t, taskRequestOf(kind, run, uuid.NewString()), ReasonRunEnded)
		}
		fx.wantRows(t, run, 0)
	})
	t.Run("A start before the provenance record waits", func(t *testing.T) {
		id, key := seedOwnedRun(t, fx.pool, runningOwnerInstance, cellRunGeneration)
		run := taskTestRun{id, key}
		fx.markStarted(t, id)
		fx.push(t, run, runningOwnerInstance, meshPusherEpoch, taskTestGeneration)
		req := taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString())
		fx.wantRefusal(t, req, ReasonNotReady)
		mustApply(t, fx.g, provenanceEnvelope(t, id, key, runningOwnerInstance, trustedPayload()))
		fx.wantAdmission(t, req, taskAdmissionPending)
	})
	t.Run("The ledger ends a run whose build still waits", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		fx.markEnd(t, run, ReasonCellLost)
		resp := fx.wantRefusal(t, taskRequestOf(CrossTenantKindTaskStatus, run, step), ReasonRunEnded)
		if !strings.Contains(resp.Message, "the ledger ended run") {
			t.Fatalf("message = %q, want the ledger as the cause", resp.Message)
		}
	})
}

// TestRepeatUnderAProvisionalMark proves *A provisional mark keeps a lost answer*
// for the two provisional marks.
func TestRepeatUnderAProvisionalMark(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	for _, reason := range []string{ReasonStartLost, ReasonHeartbeatLost} {
		t.Run(reason, func(t *testing.T) {
			run := fx.newRun(t)
			step := fx.reserve(t, run)
			before := fx.rows(t, run)
			fx.markEnd(t, run, reason)
			fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStart, run, step), taskAdmissionPending)
			fx.wantRefusal(t, taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString()), ReasonRunEnded)
			fx.wantSameRows(t, run, before)
		})
	}
}

func classPayload(class string) RunProvenancePayload {
	return RunProvenancePayload{BuildClass: class, SourceBranch: "topic", RevisionDecision: revisionDecisionNone}
}

func TestTaskStartClass(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	refused := func(t *testing.T, run taskTestRun, reason string) {
		t.Helper()
		fx.wantRefusal(t, taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString()), reason)
		fx.wantRows(t, run, 0)
		var sessions int
		if err := fx.db.QueryRow(`SELECT count(*) FROM varroa.agent_sessions`).Scan(&sessions); err != nil || sessions != 0 {
			t.Fatalf("sessions = %d, error %v, want none", sessions, err)
		}
	}

	for _, name := range []string{"A fork starts no task", "A build of a fork pull request is refused"} {
		t.Run(name, func(t *testing.T) { refused(t, fx.newRunOf(t, classPayload(buildClassFork)), ReasonFork) })
	}
	for _, name := range []string{"A build of an unknown class starts no task", "A build of an unknown class is refused"} {
		t.Run(name, func(t *testing.T) {
			refused(t, fx.newRunOf(t, classPayload(buildClassUnknown)), ReasonBuildClassUnknown)
		})
	}
	t.Run("An input does not change the class", func(t *testing.T) {
		// The recorder reads no task, so no field of a task can reach the
		// decision.
		run := fx.newRunOf(t, classPayload(buildClassFork))
		req := taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString())
		req.Inputs = json.RawMessage(`{"allowForks":"true"}`)
		fx.wantRefusal(t, req, ReasonFork)
		fx.wantRows(t, run, 0)
	})
	t.Run("A replay from the Jenkins page starts no task", func(t *testing.T) {
		run := fx.newRun(t)
		fx.exec(t, `UPDATE varroa.run_intents SET script_replaced = true WHERE run_id = $1`, run.id)
		refused(t, run, ReasonBuildClassUnknown)
	})
	t.Run("A replay of a fork build is refused", func(t *testing.T) {
		source := fx.newRunOf(t, classPayload(buildClassFork))
		run := fx.newRun(t)
		fx.exec(t, `UPDATE varroa.runs SET replay_of = $2 WHERE run_id = $1`, run.id, source.id)
		refused(t, run, ReasonFork)
	})
	t.Run("A pull request of the same repository starts a task", func(t *testing.T) {
		run := fx.newRunOf(t, classPayload(buildClassChangeRequest))
		fx.reserve(t, run)
		var class, branch string
		var trusted bool
		if err := fx.db.QueryRow(`SELECT evidence->>'class', evidence->>'branch', evidence ? 'trusted_revision'
			FROM varroa.run_agent_tasks WHERE run_id = $1`, run.id).Scan(&class, &branch, &trusted); err != nil {
			t.Fatalf("read the evidence: %v", err)
		}
		if class != buildClassChangeRequest || branch != "topic" || trusted {
			t.Fatalf("evidence: class %q, branch %q, trusted %v", class, branch, trusted)
		}
	})
}

// TestUnknownClassText compares each text of the recorder. The ledger is the
// author of a cause, so the test takes the cause from effectiveProvenance. The
// recorder names no configuration of a job, because only the step knows it.
func TestUnknownClassText(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	const start = "the class of this build is unknown"
	message := func(t *testing.T, run taskTestRun) string {
		t.Helper()
		got := fx.wantRefusal(t, taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString()), ReasonBuildClassUnknown).Message
		if strings.Contains(got, "SCM") {
			t.Errorf("message = %q, want no remedy for the job", got)
		}
		return got
	}
	ledgerCause := func(t *testing.T, run taskTestRun, names uuid.UUID) {
		t.Helper()
		ctx := context.Background()
		tx, err := fx.pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		intent, err := readIntent(ctx, tx, run.id)
		if err != nil {
			t.Fatalf("read the intent: %v", err)
		}
		prov, err := effectiveProvenance(ctx, tx, intent)
		if err != nil || !strings.Contains(prov.Cause, names.String()) {
			t.Fatalf("cause = %q, error %v, want a cause that names %s", prov.Cause, err, names)
		}
		if got, want := message(t, run), start+": "+prov.Cause; got != want {
			t.Fatalf("message = %q, want %q", got, want)
		}
	}

	t.Run("the own class", func(t *testing.T) {
		if got := message(t, fx.newRunOf(t, classPayload(buildClassUnknown))); got != start {
			t.Fatalf("message = %q, want %q", got, start)
		}
	})
	t.Run("a source run that is gone", func(t *testing.T) {
		run, source := fx.newRun(t), uuid.New()
		fx.exec(t, `UPDATE varroa.runs SET replay_of = $2 WHERE run_id = $1`, run.id, source)
		ledgerCause(t, run, source)
	})
	t.Run("a source run with no record", func(t *testing.T) {
		run, source := fx.newRun(t), fx.newRun(t)
		fx.exec(t, `UPDATE varroa.runs SET build_class = NULL WHERE run_id = $1`, source.id)
		fx.exec(t, `UPDATE varroa.runs SET restart_of = $2 WHERE run_id = $1`, run.id, source.id)
		ledgerCause(t, run, source.id)
	})
	t.Run("a script that a person changed in Jenkins", func(t *testing.T) {
		run := fx.newRun(t)
		fx.exec(t, `UPDATE varroa.run_intents SET script_replaced = true WHERE run_id = $1`, run.id)
		ledgerCause(t, run, run.id)
	})
}
