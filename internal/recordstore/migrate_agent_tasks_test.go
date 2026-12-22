package recordstore

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

// TestMigration00053AgentTasks applies migration 00053, writes one task run
// with each new value, reverses the migration, and applies it again. The down
// step removes the task run with its event and its approval, and it keeps the
// rows of the other kinds.
func TestMigration00053AgentTasks(t *testing.T) {
	t.Parallel()

	dsn := emptyTestDB(t)
	ctx := context.Background()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open test connection: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(ctx, "CREATE SCHEMA varroa"); err != nil {
		t.Fatalf("create schema varroa: %v", err)
	}
	mustExec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("exec %q: %v", query, err)
		}
	}

	const insertSkipped = `
		INSERT INTO varroa.agent_sessions
		  (id, kind, principal, cluster, provider, model, key_source, data_sharing, state, skip_reason, started_at)
		VALUES ($1, '%s', 'p', 'core', '', '', '%s', 'none', 'skipped', '%s', now())`
	const insertEvent = `
		INSERT INTO varroa.agent_session_events (session_id, seq, type, payload) VALUES ($1, %d, '%s', '{}')`
	const insertApproval = `
		INSERT INTO varroa.agent_approvals
		  (id, session_id, call_id, tool, arguments, target_kind, state, requested_at, expires_at)
		VALUES ($1, $2, 'c', 'open_pull_request', '{}', 'none', 'pending', now(), now())`

	migrateTo(t, db, 52)
	kept := uuid.New()
	mustExec(fmt.Sprintf(insertSkipped, "assistant", "chart", "budget_day"), kept)
	mustExec(fmt.Sprintf(insertEvent, 1, "done"), kept)
	mustExec(insertApproval, uuid.New(), kept)
	assertRejects(ctx, t, db, fmt.Sprintf(insertSkipped, "agent_task", "chart", "budget_day"),
		"the kind check accepts agent_task before the migration")

	migrateTo(t, db, 53)
	reasons := []string{"sandbox_unavailable", "concurrency", "runs_day", "fork", "not_permitted"}
	for _, reason := range reasons {
		mustExec(fmt.Sprintf(insertSkipped, "agent_task", "tenant", reason), uuid.New())
	}
	run := uuid.New()
	mustExec(fmt.Sprintf(insertSkipped, "agent_task", "tenant", "kill_switch"), run)
	mustExec(`UPDATE varroa.agent_sessions SET reported_at = now(), exit_code = 3 WHERE id = $1`, run)
	for i, typ := range []string{"task_status", "output", "result"} {
		mustExec(fmt.Sprintf(insertEvent, i+1, typ), run)
	}
	mustExec(insertApproval, uuid.New(), run)
	mustExec(`UPDATE varroa.agent_approvals SET claimed_at = now() WHERE session_id = $1`, run)
	assertRejects(ctx, t, db, fmt.Sprintf(insertSkipped, "agent_task", "tenant", "other"),
		"the skip reason check accepts an unknown reason")

	goosePackageMu.Lock()
	goose.SetTableName("varroa.goose_db_version")
	err = goose.DownTo(db, migrationsDir, 52)
	goosePackageMu.Unlock()
	if err != nil {
		t.Fatalf("reverse migration 00053: %v", err)
	}
	for _, table := range []string{"agent_sessions", "agent_session_events", "agent_approvals"} {
		assertInt(ctx, t, db, 1, "SELECT count(*) FROM varroa."+table, table+" rows after the down step")
	}
	assertInt(ctx, t, db, 0, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'varroa' AND column_name IN ('reported_at', 'exit_code', 'claimed_at')
		  AND table_name IN ('agent_sessions', 'agent_approvals')`, "new columns after the down step")
	assertRejects(ctx, t, db, fmt.Sprintf(insertSkipped, "assistant", "tenant", "budget_day"),
		"the key source check accepts tenant after the down step")
	assertRejects(ctx, t, db, fmt.Sprintf(insertSkipped, "assistant", "chart", "fork"),
		"the skip reason check accepts fork after the down step")
	assertRejects(ctx, t, db, fmt.Sprintf(insertEvent, 2, "output"),
		"the event type check accepts output after the down step")

	migrateTo(t, db, 53)
	mustExec(fmt.Sprintf(insertSkipped, "agent_task", "tenant", "fork"), uuid.New())
}
