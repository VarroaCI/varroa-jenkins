package recordstore

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
)

// readScriptMark reads the script mark of one run's intent.
func readScriptMark(t *testing.T, db *sql.DB, runID string) bool {
	t.Helper()
	var replaced bool
	if err := db.QueryRow(`SELECT script_replaced FROM varroa.run_intents WHERE run_id = $1`, runID).
		Scan(&replaced); err != nil {
		t.Fatalf("read script_replaced of run %s: %v", runID, err)
	}
	return replaced
}

// grantWithKey grants a claim whose key is prefix and the claim's own run
// identifier, as a replay key and a restart key end. It answers the run
// identifier.
func grantWithKey(t *testing.T, ledger *Ledger, prefix string) string {
	t.Helper()
	req := newTestClaimRequest(prefix, 1)
	req.IntentKey = prefix + req.RunID
	mustGrant(t, ledger, req)
	return req.RunID
}

// TestScriptMark asserts the script mark of a new intent for each scheme of
// the intent key, and for each kind of source of a restart.
func TestScriptMark(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	ledger := NewLedger(pool, nil)

	plainRun := func(t *testing.T) string { return grantWithKey(t, ledger, "manual:") }
	replayRun := func(t *testing.T) string {
		return grantWithKey(t, ledger, "replay:"+newTestUUIDv7String()+":")
	}
	unmarkedReplay := func(t *testing.T) string {
		runID := replayRun(t)
		if _, err := db.Exec(`UPDATE varroa.run_intents SET script_replaced = false WHERE run_id = $1`, runID); err != nil {
			t.Fatalf("clear the script mark: %v", err)
		}
		return runID
	}
	pageReplay := func(t *testing.T) string {
		req := newTestClaimRequest("api:"+newTestUUIDv7String(), 1)
		req.ScriptReplaced = true
		mustGrant(t, ledger, req)
		return req.RunID
	}

	tests := []struct {
		name string
		// prefix answers the intent key without its last segment, which is
		// the run identifier of the claim.
		prefix func(t *testing.T) string
		// fromPage is the fact that the claim of a replay in the Jenkins
		// page carries.
		fromPage bool
		want     bool
	}{
		{"an scm build", func(*testing.T) string { return "scm:acme/app:" }, false, false},
		{"a manual build", func(*testing.T) string { return "manual:" }, false, false},
		{"a cron build", func(*testing.T) string { return "cron:acme/app:" }, false, false},
		{"an upstream build", func(*testing.T) string { return "upstream:" + newTestUUIDv7String() + ":" }, false, false},
		{"an api build", func(*testing.T) string { return "api:" }, false, false},
		{"a retry", func(*testing.T) string { return "retry:" }, false, false},
		{"a replay", func(t *testing.T) string { return "replay:" + plainRun(t) + ":" }, false, true},
		{"a replay in the Jenkins page", func(*testing.T) string { return "api:" }, true, true},
		{"a replay in the Jenkins page of an scm build", func(*testing.T) string { return "scm:acme/app:" }, true, true},
		{"a restart of a normal build", func(t *testing.T) string { return "restart:" + plainRun(t) + ":" }, false, false},
		{"a restart of a replay", func(t *testing.T) string { return "restart:" + replayRun(t) + ":" }, false, true},
		{"a restart of a replay with no mark", func(t *testing.T) string { return "restart:" + unmarkedReplay(t) + ":" }, false, true},
		{"a restart of a replay in the Jenkins page", func(t *testing.T) string { return "restart:" + pageReplay(t) + ":" }, false, true},
		{"a restart of a restart of a replay", func(t *testing.T) string {
			return "restart:" + grantWithKey(t, ledger, "restart:"+replayRun(t)+":") + ":"
		}, false, true},
		{"a restart of a lost source", func(*testing.T) string { return "restart:" + newTestUUIDv7String() + ":" }, false, true},
		{"a restart of a source with no valid identifier", func(*testing.T) string { return "restart:src:" }, false, true},
	}

	covered := map[IntentScheme]bool{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prefix := tt.prefix(t)
			req := newTestClaimRequest(prefix, 1)
			req.IntentKey = prefix + req.RunID
			req.ScriptReplaced = tt.fromPage
			mustGrant(t, ledger, req)
			if got := readScriptMark(t, db, req.RunID); got != tt.want {
				t.Fatalf("script_replaced of %q = %v, want %v", req.IntentKey, got, tt.want)
			}
			scheme, _, _ := strings.Cut(req.IntentKey, ":")
			covered[IntentScheme(scheme)] = true
		})
	}
	for scheme := range intentKeyTailSegments {
		if !covered[scheme] {
			t.Errorf("no case covers the scheme %q", scheme)
		}
	}
}

// TestScriptMarkOfARetriedReplay asserts that a retry of a replayed run has
// no mark: the build reads the definition of the job again.
func TestScriptMarkOfARetriedReplay(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	ledger := NewLedger(pool, nil)

	source := grantWithKey(t, ledger, "replay:"+newTestUUIDv7String()+":")
	retry := newTestClaimRequest("retry:"+source, 1)
	mustGrant(t, ledger, retry)
	if readScriptMark(t, db, retry.RunID) {
		t.Fatal("a retry of a replay has the script mark")
	}
}

// TestScriptMarkStaysAfterARepeatClaim asserts that a repeat claim of one run
// and a move of its owner keep the mark of the insert.
func TestScriptMarkStaysAfterARepeatClaim(t *testing.T) {
	t.Parallel()

	for _, marked := range []bool{false, true} {
		name := "a plain build"
		if marked {
			name = "a replay in the Jenkins page"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pool, db := setupLedgerPool(t)
			ledger := NewLedger(pool, nil)

			req := newTestClaimRequest("api:"+newTestUUIDv7String(), 1)
			req.ScriptReplaced = marked
			mustGrant(t, ledger, req)

			repeat := req
			repeat.ScriptReplaced = !marked
			mustGrant(t, ledger, repeat)
			if got := readScriptMark(t, db, req.RunID); got != marked {
				t.Fatalf("script_replaced after a repeat = %v, want %v", got, marked)
			}

			moved := repeat
			moved.CellInstance = "pod-b"
			mustGrant(t, ledger, moved)
			if got := readScriptMark(t, db, req.RunID); got != marked {
				t.Fatalf("script_replaced after a move of the owner = %v, want %v", got, marked)
			}
		})
	}
}

// TestScriptMarkOfATakeover asserts the mark after a claim with another run
// identifier takes the row over. The mark of the new claim applies, and it
// never removes a present mark.
func TestScriptMarkOfATakeover(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	ledger := NewLedger(pool, nil)

	for _, tt := range []struct {
		name              string
		stored, new, want bool
	}{
		{"a replay takes over a plain build", false, true, true},
		{"a plain claim takes over a replay", true, false, true},
		{"a plain build takes over a plain build", false, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stored := newTestClaimRequest("scm:acme/app:"+newTestUUIDv7String(), 1)
			stored.ScriptReplaced = tt.stored
			mustGrant(t, ledger, stored)

			taker := newTestClaimRequest(stored.IntentKey, 2)
			taker.ScriptReplaced = tt.new
			if resp := mustGrant(t, ledger, taker); resp.RunID != taker.RunID {
				t.Fatalf("granted run = %s, want the new run %s", resp.RunID, taker.RunID)
			}
			if got := readScriptMark(t, db, taker.RunID); got != tt.want {
				t.Fatalf("script_replaced after the takeover = %v, want %v", got, tt.want)
			}
		})
	}
}

// scriptMarkMigrationDB opens a database at the version before migration
// 00057.
func scriptMarkMigrationDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgx", emptyTestDB(t))
	if err != nil {
		t.Fatalf("open test connection: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(context.Background(), "CREATE SCHEMA varroa"); err != nil {
		t.Fatalf("create schema varroa: %v", err)
	}
	migrateTo(t, db, 56)
	return db
}

// insertIntentWithoutMark inserts an intent as a recorder replica of an
// earlier version does: the insert names no script_replaced. It answers the
// run identifier.
func insertIntentWithoutMark(ctx context.Context, t *testing.T, db *sql.DB, key string) string {
	t.Helper()
	runID := newTestUUIDv7String()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO varroa.run_intents (intent_key, run_id, created_at, cluster, namespace, tenant, job_path, state)
		VALUES ($1, $2, $3, 'core', 'ci', 'acme', 'acme/app', 'CONSUMED')
	`, key, runID, time.Now().UTC()); err != nil {
		t.Fatalf("insert %q: %v", key, err)
	}
	return runID
}

// TestScriptMarkMigration applies migration 00057 on a table with rows. The
// up step marks each replay and each restart, and no other row.
func TestScriptMarkMigration(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := scriptMarkMigrationDB(t)
	insert := func(key string) string {
		t.Helper()
		return insertIntentWithoutMark(ctx, t, db, key)
	}

	source := newTestUUIDv7String()
	want := map[string]bool{
		insert("replay:" + source + ":" + newTestUUIDv7String()):  true,
		insert("restart:" + source + ":" + newTestUUIDv7String()): true,
		insert("manual:" + newTestUUIDv7String()):                 false,
		insert("retry:" + source):                                 false,
	}
	migrateTo(t, db, 57)
	for runID, marked := range want {
		if got := readScriptMark(t, db, runID); got != marked {
			t.Errorf("script_replaced of run %s = %v, want %v", runID, got, marked)
		}
	}
	if readScriptMark(t, db, insert("api:"+newTestUUIDv7String())) {
		t.Error("an insert that names no script_replaced sets the mark")
	}

	goosePackageMu.Lock()
	goose.SetTableName("varroa.goose_db_version")
	err := goose.DownTo(db, migrationsDir, 56)
	goosePackageMu.Unlock()
	if err != nil {
		t.Fatalf("reverse migration 00057: %v", err)
	}
	assertInt(ctx, t, db, 0, `SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'varroa' AND table_name = 'run_intents' AND column_name = 'script_replaced'`,
		"script_replaced columns after the down step")
	assertInt(ctx, t, db, 5, "SELECT count(*) FROM varroa.run_intents", "intents after the down step")
}

// TestScriptMarkMigrationRunsAgain covers a recorder that stops after the
// ALTER TABLE of migration 00057 and before its UPDATE. The column is there,
// the version is not, and the next start runs the file again.
func TestScriptMarkMigrationRunsAgain(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := scriptMarkMigrationDB(t)
	replay := insertIntentWithoutMark(ctx, t, db, "replay:"+newTestUUIDv7String()+":"+newTestUUIDv7String())
	if _, err := db.ExecContext(ctx,
		"ALTER TABLE varroa.run_intents ADD COLUMN script_replaced boolean NOT NULL DEFAULT false"); err != nil {
		t.Fatalf("add the column of the stopped run: %v", err)
	}

	migrateTo(t, db, 57)
	if !readScriptMark(t, db, replay) {
		t.Error("the second run of the migration leaves a replay with no mark")
	}
}

// TestScriptMarkMigrationLetsClaimsWrite stops migration 00057 inside its
// UPDATE and inserts an intent. The insert waits for no lock, because the
// lock of the ALTER TABLE ended before the UPDATE started.
func TestScriptMarkMigrationLetsClaimsWrite(t *testing.T) {
	t.Parallel()

	const gate = 3030
	ctx := context.Background()
	db := scriptMarkMigrationDB(t)
	replay := insertIntentWithoutMark(ctx, t, db, "replay:"+newTestUUIDv7String()+":"+newTestUUIDv7String())
	if _, err := db.ExecContext(ctx, `
		CREATE FUNCTION varroa.wait_at_gate() RETURNS trigger LANGUAGE plpgsql AS
			'BEGIN PERFORM pg_advisory_xact_lock(3030); RETURN NEW; END';
		CREATE TRIGGER wait_at_gate BEFORE UPDATE ON varroa.run_intents
			FOR EACH ROW EXECUTE FUNCTION varroa.wait_at_gate();
	`); err != nil {
		t.Fatalf("create the gate: %v", err)
	}
	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin the gate transaction: %v", err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", gate); err != nil {
		t.Fatalf("close the gate: %v", err)
	}

	migrated := make(chan error, 1)
	go func() {
		goosePackageMu.Lock()
		defer goosePackageMu.Unlock()
		goose.SetTableName("varroa.goose_db_version")
		migrated <- goose.UpToContext(ctx, db, migrationsDir, 57)
	}()
	for waiting := 0; waiting == 0; time.Sleep(10 * time.Millisecond) {
		select {
		case err := <-migrated:
			t.Fatalf("the migration ended before its UPDATE reached the gate: %v", err)
		default:
		}
		if err := db.QueryRowContext(ctx, `
			SELECT count(*) FROM pg_locks
			WHERE locktype = 'advisory' AND objid = $1 AND NOT granted
			  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		`, gate).Scan(&waiting); err != nil {
			t.Fatalf("wait for the UPDATE of the migration: %v", err)
		}
	}

	// Only the insert has a deadline. The setup and the migration can wait a
	// long time for goosePackageMu, which the other migration tests hold.
	insertCtx, stop := context.WithTimeout(ctx, time.Minute)
	defer stop()
	claimed := insertIntentWithoutMark(insertCtx, t, db, "api:"+newTestUUIDv7String())

	if err := holder.Rollback(); err != nil {
		t.Fatalf("open the gate: %v", err)
	}
	if err := <-migrated; err != nil {
		t.Fatalf("apply migration 00057: %v", err)
	}
	if !readScriptMark(t, db, replay) {
		t.Error("the migration leaves a replay with no mark")
	}
	if readScriptMark(t, db, claimed) {
		t.Error("an intent of an earlier replica has the mark")
	}
}
