package recordstore

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

// TestAgentPullRequestsMigrationDown applies migration 00054, writes one run
// with each new skip reason and one with an old reason, reverses the migration,
// and checks which rows remain. The down step removes the runs with a new skip
// reason with their events, and it keeps the run with the old reason.
func TestAgentPullRequestsMigrationDown(t *testing.T) {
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
		VALUES ($1, 'agent_task', 'p', 'core', '', '', 'tenant', 'none', 'skipped', '%s', now())`
	const insertEvent = `
		INSERT INTO varroa.agent_session_events (session_id, seq, type, payload) VALUES ($1, 1, 'done', '{}')`

	migrateTo(t, db, 54)
	reasons := []string{"not_own_pull_request", "pull_request_closed", "pull_request_busy", "follow_up_limit"}
	for _, reason := range reasons {
		run := uuid.New()
		mustExec(fmt.Sprintf(insertSkipped, reason), run)
		mustExec(insertEvent, run)
	}
	kept := uuid.New()
	mustExec(fmt.Sprintf(insertSkipped, "not_permitted"), kept)

	goosePackageMu.Lock()
	goose.SetTableName("varroa.goose_db_version")
	err = goose.DownTo(db, migrationsDir, 53)
	goosePackageMu.Unlock()
	if err != nil {
		t.Fatalf("reverse migration 00054: %v", err)
	}
	assertInt(ctx, t, db, 1, "SELECT count(*) FROM varroa.agent_sessions", "agent_sessions rows after the down step")
	assertInt(ctx, t, db, 0, "SELECT count(*) FROM varroa.agent_session_events", "agent_session_events rows after the down step")
	assertInt(ctx, t, db, 0, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'varroa' AND table_name = 'agent_sessions' AND column_name = 'pull_request'`,
		"pull_request column after the down step")
	assertRejects(ctx, t, db, fmt.Sprintf(insertSkipped, "follow_up_limit"),
		"the skip reason check accepts follow_up_limit after the down step")
}
