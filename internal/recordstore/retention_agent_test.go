package recordstore

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// seedAgentSession inserts one agent session with two events and one
// approval. A nil ended leaves the session open. A skipped session takes
// ended equal to started, as the store writes it.
func seedAgentSession(ctx context.Context, t *testing.T, pool *pgxpool.Pool, tenant, state string, started time.Time, ended *time.Time) uuid.UUID {
	t.Helper()
	id := uuid.Must(uuid.NewV7())
	var skipReason any
	if state == "skipped" {
		skipReason = "budget_day"
		ended = &started
	}
	var endedAt any
	if ended != nil {
		endedAt = *ended
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO varroa.agent_sessions
		  (id, kind, principal, tenant, cluster, provider, model, key_source, data_sharing,
		   state, skip_reason, started_at, ended_at)
		VALUES ($1, 'tenant_agent', 'alice', $2, $3, 'anthropic', 'm', 'chart', 'logs',
		        $4, $5, $6, $7)`,
		id, tenant, "core", state, skipReason, started, endedAt,
	); err != nil {
		t.Fatalf("insert agent session: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO varroa.agent_session_events (session_id, seq, type, payload)
		VALUES ($1, 1, 'user', '{"text":"hi"}'), ($1, 2, 'done', '{"state":"completed"}')`,
		id,
	); err != nil {
		t.Fatalf("insert agent events: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO varroa.agent_approvals
		  (id, session_id, call_id, tool, arguments, target_kind, state, requested_at, expires_at)
		VALUES ($1, $2, 'call-1', 'run_pipeline', '{}', 'none', 'expired', $3, $3)`,
		uuid.Must(uuid.NewV7()), id, started,
	); err != nil {
		t.Fatalf("insert agent approval: %v", err)
	}
	return id
}

// agentRowCount counts the rows of one agent table that belong to session
// id, or every row when id is uuid.Nil.
func agentRowCount(ctx context.Context, t *testing.T, pool *pgxpool.Pool, table string, id uuid.UUID) int {
	t.Helper()
	column := "id"
	if table == "agent_session_events" || table == "agent_approvals" {
		column = "session_id"
	}
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM varroa."+table+" WHERE "+column+" = $1 OR $1 = '00000000-0000-0000-0000-000000000000'::uuid", id).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func agentSessionExists(ctx context.Context, t *testing.T, pool *pgxpool.Pool, id uuid.UUID) bool {
	t.Helper()
	return agentRowCount(ctx, t, pool, "agent_sessions", id) == 1
}

// TestAgentRetentionDeletesOldSessionWithTranscript asserts that a final
// session past the store window goes with its events and approvals.
func TestAgentRetentionDeletesOldSessionWithTranscript(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	ctx := context.Background()
	now := time.Now().UTC()
	ended := now.Add(-40 * 24 * time.Hour)
	old := seedAgentSession(ctx, t, pool, "acme", "completed", ended.Add(-time.Hour), &ended)

	n, err := deleteExpiredAgentSessions(ctx, pool, now, 30*24*time.Hour, agentRetentionRoundBudget, nil)
	if err != nil {
		t.Fatalf("deleteExpiredAgentSessions: %v", err)
	}
	if n != 1 {
		t.Fatalf("deleted %d sessions, want 1", n)
	}
	if agentSessionExists(ctx, t, pool, old) {
		t.Fatal("expired session still exists")
	}
	for _, table := range []string{"agent_session_events", "agent_approvals"} {
		if got := agentRowCount(ctx, t, pool, table, old); got != 0 {
			t.Fatalf("%s rows left for the deleted session: %d", table, got)
		}
	}
}

// TestAgentRetentionTenantWindowShortensTenantSession asserts that a tenant
// window shorter than the store window deletes that tenant's session and
// keeps another tenant's session of the same age.
func TestAgentRetentionTenantWindowShortensTenantSession(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := pool.Exec(ctx, `
		INSERT INTO varroa.tenant_placements (cluster, tenant, policy)
		VALUES ('core', 'acme', '{"retention":{"runs":"30d"}}')`,
	); err != nil {
		t.Fatalf("insert tenant placement: %v", err)
	}
	ended := now.Add(-40 * 24 * time.Hour)
	acme := seedAgentSession(ctx, t, pool, "acme", "completed", ended.Add(-time.Hour), &ended)
	other := seedAgentSession(ctx, t, pool, "billing", "completed", ended.Add(-time.Hour), &ended)

	if _, err := deleteExpiredAgentSessions(ctx, pool, now, 365*24*time.Hour, agentRetentionRoundBudget, nil); err != nil {
		t.Fatalf("deleteExpiredAgentSessions: %v", err)
	}
	if agentSessionExists(ctx, t, pool, acme) {
		t.Fatal("tenant session past the tenant window still exists")
	}
	if !agentSessionExists(ctx, t, pool, other) {
		t.Fatal("session of a tenant without a shorter window was deleted")
	}
}

// TestAgentRetentionKeepsWaitingSession asserts that a waiting or running
// session survives, however old it is.
func TestAgentRetentionKeepsWaitingSession(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	ctx := context.Background()
	now := time.Now().UTC()
	old := now.Add(-400 * 24 * time.Hour)
	waiting := seedAgentSession(ctx, t, pool, "acme", "waiting_approval", old, nil)
	running := seedAgentSession(ctx, t, pool, "acme", "running", old, nil)

	if _, err := deleteExpiredAgentSessions(ctx, pool, now, 30*24*time.Hour, agentRetentionRoundBudget, nil); err != nil {
		t.Fatalf("deleteExpiredAgentSessions: %v", err)
	}
	if !agentSessionExists(ctx, t, pool, waiting) || !agentSessionExists(ctx, t, pool, running) {
		t.Fatal("a waiting or running session was deleted")
	}
}

// TestAgentRetentionSkippedCountsFromStart asserts that a skipped session
// ages from its start, which is also its end.
func TestAgentRetentionSkippedCountsFromStart(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	ctx := context.Background()
	now := time.Now().UTC()
	stale := seedAgentSession(ctx, t, pool, "acme", "skipped", now.Add(-40*24*time.Hour), nil)
	fresh := seedAgentSession(ctx, t, pool, "acme", "skipped", now.Add(-2*24*time.Hour), nil)

	if _, err := deleteExpiredAgentSessions(ctx, pool, now, 30*24*time.Hour, agentRetentionRoundBudget, nil); err != nil {
		t.Fatalf("deleteExpiredAgentSessions: %v", err)
	}
	if agentSessionExists(ctx, t, pool, stale) {
		t.Fatal("skipped session past the window still exists")
	}
	if !agentSessionExists(ctx, t, pool, fresh) {
		t.Fatal("recent skipped session was deleted")
	}
}

// TestReaderAcceptsSchema37 asserts that the record-store reader still
// reads a schema at version 37, so a BFF without the assistant keeps
// working on an older record store.
func TestReaderAcceptsSchema37(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `DELETE FROM varroa.goose_db_version WHERE version_id >= 38`); err != nil {
		t.Fatalf("remove migration 00038 record: %v", err)
	}
	version, err := NewReader(pool).SchemaVersion(ctx)
	if err != nil {
		t.Fatalf("SchemaVersion at 37: %v", err)
	}
	if version != 37 {
		t.Fatalf("SchemaVersion = %d, want 37", version)
	}
}

// deleteSessions deletes each ended session of the fixture. A nil runs is the
// delete with the feature off.
func (fx *taskFixture) deleteSessions(runs *RunNotifier) (int, error) {
	return deleteExpiredAgentSessions(context.Background(), fx.pool, time.Now().Add(2*testDay), testDay, agentRetentionRoundBudget, runs)
}

func (fx *taskFixture) wantDeleted(t *testing.T, want int) {
	t.Helper()
	if n, err := fx.deleteSessions(fx.deps.Runs); err != nil || n != want {
		t.Fatalf("deleted = %d, %v, want %d", n, err, want)
	}
}

func TestCopyBeforeSessionDelete(t *testing.T) {
	t.Parallel()

	status := func(run taskTestRun, step string) CrossTenantRequest {
		return taskRequestOf(CrossTenantKindTaskStatus, run, step)
	}
	t.Run("A build outlives the session window", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, step, session := fx.linked(t)
		fx.event(t, session, "result", `{"result":{"ok":true}}`)
		fx.exec(t, `UPDATE varroa.agent_sessions SET exit_code = 0 WHERE id = $1`, session)
		fx.endSession(t, session, "completed")
		before := fx.wantAdmission(t, status(run, step), taskAdmissionAccepted)
		fx.wantDeleted(t, 1)
		after := fx.wantAdmission(t, status(run, step), taskAdmissionAccepted)
		if after.State != "completed" || !sameJSON(t, before, after) {
			t.Fatalf("answer = %+v, want %+v", after, before)
		}
		fx.wantDeleted(t, 0)
	})
	t.Run("A read during the delete", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, step, session := fx.linked(t)
		fx.event(t, session, "result", `{"result":"whole"}`)
		fx.endSession(t, session, "completed")
		// The delete waits on the event, after the copy and before its commit.
		tx, err := fx.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.Exec(`SELECT 1 FROM varroa.agent_session_events WHERE session_id = $1 FOR UPDATE`, session); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := fx.deleteSessions(nil)
			done <- err
		}()
		fx.waitForLock(t, "DELETE FROM varroa.agent_session_events")
		read := func() {
			if got := fx.wantAdmission(t, status(run, step), taskAdmissionAccepted); string(got.Result) != `"whole"` {
				t.Fatalf("answer = %+v", got)
			}
		}
		read()
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		for running := true; running; {
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
				running = false
			default:
			}
			read()
		}
		if fx.oneRow(t, run).Result == nil {
			t.Fatal("the row holds no result")
		}
	})
	t.Run("A result that is JSON null", func(t *testing.T) {
		fx := newTaskFixture(t)
		for payload, want := range map[string]sql.NullString{"null": {String: "null", Valid: true}, "": {}} {
			run, step, session := fx.linked(t)
			if payload != "" {
				fx.event(t, session, "result", `{"result":`+payload+`}`)
			}
			fx.endSession(t, session, "completed")
			before := fx.wantAdmission(t, status(run, step), taskAdmissionAccepted)
			fx.wantDeleted(t, 1)
			var got sql.NullString
			if err := fx.db.QueryRow(`SELECT result::text FROM varroa.run_agent_tasks WHERE run_id = $1`, run.id).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("result %q: the row holds %+v, want %+v", payload, got, want)
			}
			if after := fx.wantAdmission(t, status(run, step), taskAdmissionAccepted); !sameJSON(t, before, after) {
				t.Errorf("result %q: answer = %+v, want %+v", payload, after, before)
			}
		}
	})
	t.Run("A result file at the limit", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, _, session := fx.linked(t)
		file := `[` + strings.Repeat("1e900,", 100) + `"`
		file += strings.Repeat("x", 64<<10-len(file)-2) + `"]`
		fx.event(t, session, "result", `{"result":`+file+`}`)
		fx.endSession(t, session, "completed")
		fx.wantDeleted(t, 1)
		var size int
		var same bool
		if err := fx.db.QueryRow(`SELECT length(result::text), result = $2::jsonb FROM varroa.run_agent_tasks WHERE run_id = $1`,
			run.id, file).Scan(&size, &same); err != nil {
			t.Fatal(err)
		}
		if len(file) != 64<<10 || size <= 64<<10 || !same {
			t.Fatalf("file of %d bytes, stored form of %d, whole = %v", len(file), size, same)
		}
	})
	t.Run("A run with a pull request and a result", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, _, session := fx.linked(t)
		fx.event(t, session, "result", `{"bundle":{"bytes":7}}`)
		fx.event(t, session, "result", `{"result":"text"}`)
		fx.exec(t, `UPDATE varroa.agent_sessions SET context = context ||
			'{"report":{"pull_request_url":"https://git.example.com/acme/app/pulls/4"}}' WHERE id = $1`, session)
		fx.endSession(t, session, "completed")
		fx.wantDeleted(t, 1)
		if row := fx.oneRow(t, run); string(row.Result) != `"text"` || row.PullRequestURL != "https://git.example.com/acme/app/pulls/4" {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("A late session of a failed start", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, step := fx.failedStart(t, time.Minute)
		session := fx.buildSession(t, run, step, "running", nil)
		fx.linkSession(t, run, step, session)
		fx.cancelledBy(t, session, "varroa")
		fx.wantDeleted(t, 1)
		if row := fx.oneRow(t, run); row.Admission != "start_lost" || row.State != "cancelled" || row.CancelledBy != "varroa" || row.EndedAt == nil {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("The delete of a session publishes its copy", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, _, session := fx.linked(t)
		fx.event(t, session, "result", `{"result":1}`)
		fx.endSession(t, session, "completed")
		fx.round(t, nil)
		ended := fx.oneRow(t, run).EndedAt
		fx.wantSent(t, run, 1, func() { fx.wantDeleted(t, 1) })
		if row := fx.oneRow(t, run); string(row.Result) != "1" || !row.EndedAt.Equal(*ended) {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("The delete of a session with nothing new", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, _, session := fx.linked(t)
		fx.endSession(t, session, "completed")
		fx.round(t, nil)
		before := fx.wantRows(t, run, 1)
		fx.wantSent(t, run, 0, func() { fx.wantDeleted(t, 1) })
		fx.wantSameRows(t, run, before)
	})
	t.Run("The delete with the feature off publishes nothing", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, _, session := fx.linked(t)
		fx.endSession(t, session, "completed")
		fx.wantSent(t, run, 0, func() {
			if n, err := fx.deleteSessions(nil); err != nil || n != 1 {
				t.Fatalf("deleted = %d, %v", n, err)
			}
		})
		if fx.oneRow(t, run).State != "completed" {
			t.Fatal("the row holds no end")
		}
	})
	t.Run("A delete before the link of its session", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		session := fx.buildSession(t, run, step, "completed", nil)
		fx.event(t, session, "result", `{"result":1}`)
		// Another transaction holds the reservation, so the scan of the round passes it.
		tx, err := fx.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.Exec(`SELECT 1 FROM varroa.run_agent_tasks WHERE run_id = $1 FOR UPDATE`, run.id); err != nil {
			t.Fatal(err)
		}
		fx.maintenanceRound(t, 40*testDay)
		if !agentSessionExists(context.Background(), t, fx.pool, session) || fx.oneRow(t, run).SessionID != "" {
			t.Fatal("the round deleted a session that no row names yet")
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		fx.maintenanceRound(t, 40*testDay)
		if agentSessionExists(context.Background(), t, fx.pool, session) {
			t.Fatal("the linked session stays")
		}
		if row := fx.oneRow(t, run); row.Admission != "accepted" || row.State != "completed" || string(row.Result) != "1" {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("A link holds its session", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		session := fx.buildSession(t, run, step, "completed", nil)
		fx.event(t, session, "result", `{"result":1}`)
		ctx := context.Background()
		tx, err := fx.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if changed, err := linkTaskSession(ctx, tx, taskRowKey{run.id, step, 1}, session); err != nil || !changed {
			t.Fatalf("link: %v, %v", changed, err)
		}
		fx.wantDeleted(t, 0)
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		fx.wantDeleted(t, 1)
		if row := fx.oneRow(t, run); row.State != "completed" || string(row.Result) != "1" {
			t.Fatalf("row = %+v", row)
		}
	})
}
