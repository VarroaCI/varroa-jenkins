package recordstore

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
)

func TestCancelBeforeStart(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	wantNoSession := func(t *testing.T) {
		t.Helper()
		var n int
		if err := fx.db.QueryRow(`SELECT count(*) FROM varroa.agent_sessions`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("sessions = %d, error %v, want none", n, err)
		}
	}

	for _, name := range []string{"A cancel arrives before its start", "The cancel arrives before its start"} {
		t.Run(name, func(t *testing.T) {
			run, step := fx.newRun(t), uuid.NewString()
			sent, calls := fx.sent.count(), fx.reservations
			// A stale placement takes no right to stop.
			cancel := taskRequestOf(CrossTenantKindTaskCancel, run, step)
			cancel.PlacementGeneration = 77
			got := fx.wantAdmission(t, cancel, taskAdmissionCancelled)
			if !sameJSON(t, got, TaskAnswer{Admission: taskAdmissionCancelled}) {
				t.Fatalf("answer = %+v, want the admission alone", got)
			}
			rows := fx.wantRows(t, run, 1)
			var marker map[string]any
			if err := json.Unmarshal([]byte(rows[0]), &marker); err != nil {
				t.Fatalf("decode the marker: %v", err)
			}
			for _, column := range []string{"request", "evidence", "start_mode", "session_id", "ask_deadline", "cancel_requested_at"} {
				if marker[column] != nil {
					t.Errorf("the marker row has %s = %v", column, marker[column])
				}
			}
			fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStart, run, step), taskAdmissionCancelled)
			fx.wantSameRows(t, run, rows)
			if fx.sent.count() != sent || fx.reservations != calls {
				t.Fatal("a marker row sent a notification or woke the start worker")
			}
			wantNoSession(t)
		})
	}
	t.Run("A repeated cancel writes one marker", func(t *testing.T) {
		run, step := fx.newRun(t), uuid.NewString()
		cancel := taskRequestOf(CrossTenantKindTaskCancel, run, step)
		fx.wantAdmission(t, cancel, taskAdmissionCancelled)
		before := fx.wantRows(t, run, 1)
		fx.wantAdmission(t, cancel, taskAdmissionCancelled)
		fx.wantSameRows(t, run, before)
	})
	t.Run("A start arrives before its cancel", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		sent := fx.sent.count()
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), taskAdmissionPending)
		wantCancel(t, fx, run, step, taskCancelStepStopped)
		if got := fx.sent.count() - sent; got != 1 {
			t.Fatalf("notifications = %d, want 1", got)
		}
	})
	for _, name := range []string{"The cancel before the start at the limit", "A cancel at the limit writes nothing"} {
		t.Run(name, func(t *testing.T) {
			run, step := fx.newRun(t), uuid.NewString()
			fx.fillRows(t, run, taskRowLimit)
			fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), taskAdmissionCancelled)
			fx.wantRows(t, run, taskRowLimit)
			fx.wantRefusal(t, taskRequestOf(CrossTenantKindTaskStart, run, step), ReasonCapped)
			fx.wantRows(t, run, taskRowLimit)
			wantNoSession(t)
		})
	}
	t.Run("A marker row counts for the limit", func(t *testing.T) {
		run := fx.newRun(t)
		fx.fillRows(t, run, taskRowLimit-1)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, uuid.NewString()), taskAdmissionCancelled)
		fx.wantRefusal(t, taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString()), ReasonCapped)
		fx.wantRows(t, run, taskRowLimit)
	})
}

// wantCancel fails unless the row of step holds a cancel request with reason.
func wantCancel(t *testing.T, fx *taskFixture, run taskTestRun, step, reason string) {
	t.Helper()
	var ok bool
	if err := fx.db.QueryRow(`
		SELECT cancel_requested_at IS NOT NULL AND cancel_reason = $3
		       AND next_check_at = cancel_requested_at AND updated_at = cancel_requested_at
		  FROM varroa.run_agent_tasks WHERE run_id = $1 AND step_id = $2`, run.id, step, reason).Scan(&ok); err != nil {
		t.Fatalf("read the cancel request: %v", err)
	}
	if !ok {
		t.Fatalf("the row holds no cancel request with the reason %s that is due now", reason)
	}
}

func TestCancelOfWaitedStart(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)

	failed := func(t *testing.T, admission, reason, mode string, late bool) {
		t.Helper()
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		if late {
			fx.link(t, run, step, taskSession{state: "running"})
			fx.exec(t, `UPDATE varroa.run_agent_tasks SET cancel_requested_at = now(), cancel_reason = 'late_start' WHERE run_id = $1`, run.id)
		}
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET admission = $2, admission_reason = $3, start_mode = $4 WHERE run_id = $1`,
			run.id, admission, reason, mode)
		before, sent := fx.rows(t, run), fx.sent.count()
		got := fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), admission)
		if got.AdmissionReason != reason || got.State != "" || got.TaskRun != "" {
			t.Fatalf("answer = %+v, want the failed admission alone", got)
		}
		fx.wantSameRows(t, run, before)
		if fx.sent.count() != sent {
			t.Fatal("a cancel that changed no row sent a notification")
		}
	}
	t.Run("A cancel of a failed admission `refused` writes nothing", func(t *testing.T) {
		failed(t, taskAdmissionRefused, ReasonTaskNotAvailable, taskStartModeWaited, false)
	})
	t.Run("A cancel of a failed admission `start_lost` writes nothing", func(t *testing.T) {
		failed(t, taskAdmissionStartLost, "", taskStartModeWaited, false)
		failed(t, taskAdmissionStartLost, "", taskStartModeStarted, false)
	})
	for _, name := range []string{"A cancel of a failed admission writes nothing", "A cancel of a failed admission with a late session writes nothing"} {
		t.Run(name, func(t *testing.T) { failed(t, taskAdmissionStartLost, "", taskStartModeWaited, true) })
	}

	t.Run("A stop during the reservation is kept", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), taskAdmissionPending)
		fx.link(t, run, step, taskSession{state: "running"})
		wantCancel(t, fx, run, step, taskCancelStepStopped)
	})
	t.Run("A cancel after the end changes nothing", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		session := fx.link(t, run, step, taskSession{state: "completed"})
		before := fx.rows(t, run)
		if got := fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), taskAdmissionAccepted); got.State != "completed" {
			t.Fatalf("state = %q, want completed", got.State)
		}
		fx.wantSameRows(t, run, before)

		// The row keeps the end after the retention deleted the session.
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET state = 'completed', ended_at = now() WHERE run_id = $1`, run.id)
		fx.exec(t, `DELETE FROM varroa.agent_sessions WHERE id = $1`, session)
		before = fx.rows(t, run)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), taskAdmissionAccepted)
		fx.wantSameRows(t, run, before)
	})
	t.Run("A build cannot cancel the task run of another build", func(t *testing.T) {
		victim, run := fx.newRun(t), fx.newRun(t)
		step := fx.reserve(t, victim)
		fx.link(t, victim, step, taskSession{state: "running"})
		before := fx.rows(t, victim)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), taskAdmissionCancelled)
		fx.wantSameRows(t, victim, before)
	})
	t.Run("Two stops send one cancel request to the task", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		fx.link(t, run, step, taskSession{state: "waiting_approval"})
		sent := fx.sent.count()
		cancel := taskRequestOf(CrossTenantKindTaskCancel, run, step)
		if got := fx.wantAdmission(t, cancel, taskAdmissionAccepted); got.State != "waiting_approval" {
			t.Fatalf("state = %q, want waiting_approval", got.State)
		}
		wantCancel(t, fx, run, step, taskCancelStepStopped)
		before := fx.rows(t, run)
		fx.wantAdmission(t, cancel, taskAdmissionAccepted)
		fx.wantAdmission(t, cancel, taskAdmissionAccepted)
		fx.wantSameRows(t, run, before)
		if got := fx.sent.count() - sent; got != 1 {
			t.Fatalf("notifications = %d, want 1", got)
		}
	})
	t.Run("A cancel writes four columns", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		fx.link(t, run, step, taskSession{state: "running"})
		before := fx.rows(t, run)[0]
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), taskAdmissionAccepted)
		var old, now map[string]any
		if err := json.Unmarshal([]byte(before), &old); err != nil {
			t.Fatalf("decode the row: %v", err)
		}
		if err := json.Unmarshal([]byte(fx.rows(t, run)[0]), &now); err != nil {
			t.Fatalf("decode the row: %v", err)
		}
		for _, column := range []string{"cancel_requested_at", "cancel_reason", "next_check_at", "updated_at"} {
			delete(old, column)
			delete(now, column)
		}
		if !sameJSON(t, old, now) {
			t.Fatalf("another column changed:\n%v\n%v", old, now)
		}
	})
	t.Run("A start that the step does not wait for", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET start_mode = 'started' WHERE run_id = $1`, run.id)
		before := fx.rows(t, run)
		fx.wantRefusal(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), ReasonNotWaited)
		fx.wantSameRows(t, run, before)
	})
}
