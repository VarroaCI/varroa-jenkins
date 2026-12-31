package recordstore

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestLinkTransition(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	t.Run("A notice arrives before the answer of the worker", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		session := fx.buildSession(t, run, step, "running", nil)
		if !fx.linkSession(t, run, step, session) {
			t.Fatal("the notice links nothing")
		}
		before := fx.wantRows(t, run, 1)
		if fx.linkSession(t, run, step, session) {
			t.Fatal("the answer of the worker changed the row")
		}
		fx.wantSameRows(t, run, before)
		if row := fx.oneRow(t, run); row.Admission != "accepted" || row.SessionID != session.String() {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("A notice arrives after the lease ended", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET ask_token = gen_random_uuid(), ask_leased_until = now() - interval '1 second' WHERE run_id = $1`, run.id)
		if !fx.linkSession(t, run, step, fx.buildSession(t, run, step, "running", nil)) {
			t.Fatal("no link after the lease")
		}
		if row := fx.oneRow(t, run); row.Admission != "accepted" {
			t.Fatalf("admission = %s", row.Admission)
		}
	})
	t.Run("A session after the deadline", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET admission = 'start_lost', start_mode = 'started', waited = false WHERE run_id = $1`, run.id)
		session := fx.buildSession(t, run, step, "running", nil)
		fx.round(t, nil)
		row := fx.oneRow(t, run)
		if row.Admission != "start_lost" || row.SessionID != session.String() || row.State != "running" ||
			row.CancelReason != "late_start" || row.CancelRequestedAt == nil {
			t.Fatalf("row = %+v", row)
		}
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStatus, run, step), taskAdmissionStartLost)
	})
	t.Run("A cancelled session is linked", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		session := fx.buildSession(t, run, step, "running", nil)
		fx.cancelledBy(t, session, "alice")
		fx.linkSession(t, run, step, session)
		if row := fx.oneRow(t, run); row.State != "cancelled" || row.CancelledBy != "alice" || row.EndedAt == nil {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("A notice before the answer is an ordinary start", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		fx.linkSession(t, run, step, fx.buildSession(t, run, step, "running", nil))
		answer := fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStatus, run, step), taskAdmissionAccepted)
		if answer.State != "running" {
			t.Fatalf("state = %q", answer.State)
		}
	})
	t.Run("An ended session is linked with its end", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		session := fx.buildSession(t, run, step, "failed", map[string]any{"pull_request_url": "https://git.example.com/pr/1"})
		fx.exec(t, `UPDATE varroa.agent_sessions SET exit_code = 3 WHERE id = $1`, session)
		fx.event(t, session, "error", `{"code":"first"}`)
		fx.event(t, session, "error", `{"code":"timeout"}`)
		fx.linkSession(t, run, step, session)
		row := fx.oneRow(t, run)
		if row.State != "failed" || row.ExitCode == nil || *row.ExitCode != 3 || row.ErrorCode != "timeout" ||
			row.PullRequestURL != "https://git.example.com/pr/1" || row.CancelledBy != "" {
			t.Fatalf("row = %+v", row)
		}
	})

	// Each pair of the admission and the session, with and without a cancel
	// request, against the three lines of the transition.
	for _, admission := range []string{"pending", "accepted", "refused", "start_lost", "cancelled"} {
		for _, hasSession := range []bool{false, true} {
			for _, asked := range []bool{false, true} {
				name := admission
				if hasSession {
					name += " with a session"
				}
				if asked {
					name += " and a cancel request"
				}
				t.Run(name, func(t *testing.T) {
					run := fx.newRun(t)
					step := fx.reserve(t, run)
					fx.exec(t, `UPDATE varroa.run_agent_tasks SET admission = $2 WHERE run_id = $1`, run.id, admission)
					if hasSession {
						fx.exec(t, `UPDATE varroa.run_agent_tasks SET session_id = $2 WHERE run_id = $1`, run.id, uuid.New())
					}
					if asked {
						fx.exec(t, `UPDATE varroa.run_agent_tasks SET cancel_requested_at = '2020-01-01', cancel_reason = 'step_stopped' WHERE run_id = $1`, run.id)
					}
					session := fx.buildSession(t, run, step, "running", nil)
					before, text := fx.oneRow(t, run), fx.wantRows(t, run, 1)
					changed := fx.linkSession(t, run, step, session)
					// An accepted row always has a session, so the table names no such row.
					if hasSession || admission == "accepted" {
						if changed {
							t.Error("the row changed")
						}
						fx.wantSameRows(t, run, text)
						return
					}
					row := fx.oneRow(t, run)
					if !changed || row.SessionID != session.String() || row.State != "running" {
						t.Fatalf("changed %v, row %+v", changed, row)
					}
					if admission == "pending" {
						if row.Admission != "accepted" || row.CancelReason != before.CancelReason ||
							(row.CancelRequestedAt == nil) != (before.CancelRequestedAt == nil) {
							t.Fatalf("row = %+v", row)
						}
						return
					}
					if row.Admission != admission || row.CancelReason != "late_start" || row.CancelRequestedAt == nil {
						t.Fatalf("row = %+v", row)
					}
					if asked && !row.CancelRequestedAt.Equal(*before.CancelRequestedAt) {
						t.Error("the request lost its time")
					}
				})
			}
		}
	}
}

// TestFollow proves the canceller of each end, and that an end never changes.
func TestFollow(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	t.Run("A denied approval names its canceller", func(t *testing.T) {
		run, _, session := fx.linked(t)
		for _, a := range []struct{ state, by, at string }{{"approved", "carol", "now()"}, {"denied", "bob", "now() - interval '1 minute'"}} {
			fx.exec(t, `INSERT INTO varroa.agent_approvals (id, session_id, call_id, tool, arguments, target_kind, state, requested_at, expires_at, resolved_by, resolved_at)
				VALUES (gen_random_uuid(), $1, 'c', 'open_pull_request', '{}', 'none', $2, now(), now(), $3, `+a.at+`)`, session, a.state, a.by)
		}
		fx.endSession(t, session, "cancelled")
		fx.round(t, nil)
		if row := fx.oneRow(t, run); row.State != "cancelled" || row.CancelledBy != "bob" {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("A completed push keeps no canceller", func(t *testing.T) {
		run, _, session := fx.linked(t)
		fx.exec(t, `UPDATE varroa.agent_sessions SET context = context || '{"report":{"cancel_requested":true,"cancel_requested_by":"run:acme/x"}}' WHERE id = $1`, session)
		fx.endSession(t, session, "completed")
		fx.round(t, nil)
		if row := fx.oneRow(t, run); row.State != "completed" || row.CancelledBy != "" {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("An end stays", func(t *testing.T) {
		run, _, session := fx.linked(t)
		fx.endSession(t, session, "completed")
		fx.round(t, nil)
		before := fx.wantRows(t, run, 1)
		if !strings.Contains(before[0], `"completed"`) {
			t.Fatalf("row = %s", before[0])
		}
		fx.exec(t, `UPDATE varroa.agent_sessions SET state = 'failed' WHERE id = $1`, session)
		fx.round(t, nil)
		fx.wantSameRows(t, run, before)
	})
}
