package recordstore

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// storedProvenance holds the six columns of one run. An empty column reads as
// an empty string.
type storedProvenance struct {
	class, branch, decision, repository, ref, commit string
}

func readProvenance(t *testing.T, db *sql.DB, runID uuid.UUID) storedProvenance {
	t.Helper()
	var p storedProvenance
	if err := db.QueryRow(`
		SELECT COALESCE(build_class, ''), COALESCE(source_branch, ''), COALESCE(revision_decision, ''),
		       COALESCE(trusted_repository, ''), COALESCE(trusted_ref, ''), COALESCE(trusted_commit, '')
		  FROM varroa.runs WHERE run_id = $1`, runID,
	).Scan(&p.class, &p.branch, &p.decision, &p.repository, &p.ref, &p.commit); err != nil {
		t.Fatalf("read the provenance columns: %v", err)
	}
	return p
}

// trustedPayload is the record of a branch build with a trusted revision.
func trustedPayload() RunProvenancePayload {
	return RunProvenancePayload{
		BuildClass: buildClassNotChangeRequest, SourceBranch: "main", RevisionDecision: revisionDecisionTrusted,
		TrustedRepository: "https://git.example.com/acme/app", TrustedRef: "refs/heads/main", TrustedCommit: "aaa111",
	}
}

// trustedColumns is what the six columns hold after trustedPayload.
var trustedColumns = storedProvenance{
	"not_change_request", "main", "trusted", "https://git.example.com/acme/app", "refs/heads/main", "aaa111",
}

// provenanceEnvelope builds one run.provenance envelope of sender.
func provenanceEnvelope(t *testing.T, runID uuid.UUID, intentKey, sender string, payload RunProvenancePayload) IngestEnvelope {
	t.Helper()
	env := newTestEnvelope(t, runID, intentKey, KindRunProvenance, payload)
	env.CellInstance = sender
	return env
}

func TestProvenanceIsStored(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)

	t.Run("The new kind is stored", func(t *testing.T) {
		runID, key := seedOwnedRun(t, pool, runningOwnerInstance, cellRunGeneration)
		conn := startTestIngestConsumer(t, pool)
		acks := watchAcks(t, conn)
		publishBuildEvent(t, conn, provenanceEnvelope(t, runID, key, runningOwnerInstance, trustedPayload()))
		waitForRow(t, func() bool { return readProvenance(t, db, runID) == trustedColumns })
		waitForAllAcked(t, conn)
		wantAck(t, acks)
	})

	t.Run("A run of before the migration", func(t *testing.T) {
		old := emptyVarroaDB(t)
		migrateTo(t, old, 57)
		runID := insertPlainRun(t, old)
		migrateTo(t, old, 58)
		if got := readProvenance(t, old, runID); got != (storedProvenance{}) {
			t.Fatalf("columns = %+v, want six empty columns", got)
		}
	})

	t.Run("An absent text field stores no value", func(t *testing.T) {
		runID, key := seedOwnedRun(t, pool, runningOwnerInstance, cellRunGeneration)
		mustApply(t, g, provenanceEnvelope(t, runID, key, runningOwnerInstance,
			RunProvenancePayload{BuildClass: buildClassUnknown, RevisionDecision: revisionDecisionNone}))
		var empty int
		if err := db.QueryRow(`
			SELECT num_nulls(source_branch, trusted_repository, trusted_ref, trusted_commit)
			  FROM varroa.runs WHERE run_id = $1`, runID).Scan(&empty); err != nil {
			t.Fatalf("count the empty columns: %v", err)
		}
		if empty != 4 {
			t.Fatalf("empty columns = %d, want 4", empty)
		}
	})

	t.Run("A malformed record does not take the place of a good one", func(t *testing.T) {
		runID, key := seedOwnedRun(t, pool, runningOwnerInstance, cellRunGeneration)
		const secret = "do-not-log-this-text"
		long := strings.Repeat(secret, 200)
		edit := func(change func(*RunProvenancePayload)) RunProvenancePayload {
			payload := trustedPayload()
			change(&payload)
			return payload
		}
		none := func(change func(*RunProvenancePayload)) RunProvenancePayload {
			payload := RunProvenancePayload{BuildClass: buildClassFork, RevisionDecision: revisionDecisionNone}
			change(&payload)
			return payload
		}
		cases := map[string]struct {
			field   string
			payload any
		}{
			"no class":              {"build_class", none(func(p *RunProvenancePayload) { p.BuildClass = "" })},
			"unknown class":         {"build_class", none(func(p *RunProvenancePayload) { p.BuildClass = secret })},
			"no decision":           {"revision_decision", none(func(p *RunProvenancePayload) { p.RevisionDecision = "" })},
			"unknown decision":      {"revision_decision", none(func(p *RunProvenancePayload) { p.RevisionDecision = secret })},
			"trusted fork":          {"revision_decision", edit(func(p *RunProvenancePayload) { p.BuildClass = buildClassFork })},
			"trusted unknown":       {"revision_decision", edit(func(p *RunProvenancePayload) { p.BuildClass = buildClassUnknown })},
			"trusted, no repo":      {"trusted_repository", edit(func(p *RunProvenancePayload) { p.TrustedRepository = "" })},
			"trusted, no ref":       {"trusted_ref", edit(func(p *RunProvenancePayload) { p.TrustedRef = "" })},
			"trusted, no commit":    {"trusted_commit", edit(func(p *RunProvenancePayload) { p.TrustedCommit = "" })},
			"none with a repo":      {"trusted_repository", none(func(p *RunProvenancePayload) { p.TrustedRepository = secret })},
			"none with a ref":       {"trusted_ref", none(func(p *RunProvenancePayload) { p.TrustedRef = secret })},
			"none with a commit":    {"trusted_commit", none(func(p *RunProvenancePayload) { p.TrustedCommit = secret })},
			"long branch":           {"source_branch", edit(func(p *RunProvenancePayload) { p.SourceBranch = long })},
			"long repo":             {"trusted_repository", edit(func(p *RunProvenancePayload) { p.TrustedRepository = long })},
			"long ref":              {"trusted_ref", edit(func(p *RunProvenancePayload) { p.TrustedRef = long })},
			"long commit":           {"trusted_commit", edit(func(p *RunProvenancePayload) { p.TrustedCommit = long })},
			"a field with a number": {"payload", map[string]any{"build_class": 987654321}},
		}
		for name, tc := range cases {
			env := newTestEnvelope(t, runID, key, KindRunProvenance, tc.payload)
			env.CellInstance = runningOwnerInstance
			_, err := g.Apply(context.Background(), env)
			if !errors.Is(err, ErrMalformedEnvelope) {
				t.Errorf("%s: error = %v, want ErrMalformedEnvelope", name, err)
				continue
			}
			if !strings.Contains(err.Error(), tc.field) {
				t.Errorf("%s: error = %q, want the name %s", name, err, tc.field)
			}
			if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "987654321") {
				t.Errorf("%s: the error holds text of the payload: %.80q", name, err)
			}
			if p, ok := tc.payload.(RunProvenancePayload); ok && p.BuildClass != "" && strings.Contains(err.Error(), p.BuildClass) {
				t.Errorf("%s: the error holds the class of the payload: %.80q", name, err)
			}
		}
		if got := readProvenance(t, db, runID); got != (storedProvenance{}) {
			t.Fatalf("columns = %+v, want six empty columns", got)
		}
		mustApply(t, g, provenanceEnvelope(t, runID, key, runningOwnerInstance, trustedPayload()))
		if got := readProvenance(t, db, runID); got != trustedColumns {
			t.Fatalf("columns = %+v, want %+v", got, trustedColumns)
		}
	})
}

// TestProvenanceBounds pins the largest size of each field of a record.
func TestProvenanceBounds(t *testing.T) {
	payload := trustedPayload()
	for name, f := range map[string]struct {
		value *string
		limit int
	}{
		"source_branch":      {&payload.SourceBranch, 2048},
		"trusted_repository": {&payload.TrustedRepository, 2048},
		"trusted_ref":        {&payload.TrustedRef, 2048},
		"trusted_commit":     {&payload.TrustedCommit, 64},
	} {
		*f.value = strings.Repeat("a", f.limit)
		if err := validateProvenance(payload); err != nil {
			t.Errorf("%s of %d bytes: error = %v, want none", name, f.limit, err)
		}
		*f.value += "a"
		if err := validateProvenance(payload); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s of %d bytes: error = %v, want one that names it", name, f.limit+1, err)
		}
		*f.value = "a"
	}
}

func TestFirstProvenanceWins(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	fork := RunProvenancePayload{BuildClass: buildClassFork, SourceBranch: "topic", RevisionDecision: revisionDecisionNone}
	forkColumns := storedProvenance{class: "fork", branch: "topic", decision: "none"}

	t.Run("A second record changes nothing", func(t *testing.T) {
		runID, key := seedOwnedRun(t, pool, runningOwnerInstance, cellRunGeneration)
		mustApply(t, g, provenanceEnvelope(t, runID, key, runningOwnerInstance, fork))
		mustApply(t, g, provenanceEnvelope(t, runID, key, runningOwnerInstance, trustedPayload()))
		if got := readProvenance(t, db, runID); got != forkColumns {
			t.Fatalf("columns = %+v, want %+v", got, forkColumns)
		}
	})

	t.Run("The record arrives before the start", func(t *testing.T) {
		const key = "manual:provenance-first"
		runID := seedGrantedIntent(t, pool, key)
		mustApply(t, g, newTestEnvelope(t, runID, key, KindRunProvenance, trustedPayload()))
		var status string
		if err := db.QueryRow(`SELECT status FROM varroa.runs WHERE run_id = $1`, runID).Scan(&status); err != nil {
			t.Fatalf("read the placeholder row: %v", err)
		}
		if status != "QUEUED" {
			t.Fatalf("status = %q, want QUEUED", status)
		}
		buildNumber := int64(1)
		mustApply(t, g, newTestEnvelope(t, runID, key, KindRunStarted, RunStartedPayload{BuildNumber: &buildNumber}))
		if err := db.QueryRow(`SELECT status FROM varroa.runs WHERE run_id = $1`, runID).Scan(&status); err != nil {
			t.Fatalf("read the started row: %v", err)
		}
		if status != StatusRunning {
			t.Fatalf("status = %q, want %q", status, StatusRunning)
		}
		if got := readProvenance(t, db, runID); got != trustedColumns {
			t.Fatalf("columns = %+v, want %+v", got, trustedColumns)
		}
	})

	t.Run("Another cell cannot class a build", func(t *testing.T) {
		runID, key := seedOwnedRun(t, pool, runningOwnerInstance, cellRunGeneration)
		res, err := g.Apply(context.Background(), provenanceEnvelope(t, runID, key, runningStaleInstance, trustedPayload()))
		if err != nil {
			t.Fatalf("apply from another cell: %v", err)
		}
		if !res.ForeignSender {
			t.Fatal("ForeignSender = false, want true")
		}
		if got := readProvenance(t, db, runID); got != (storedProvenance{}) {
			t.Fatalf("columns = %+v, want six empty columns", got)
		}
	})

	t.Run("A sender that the intent does not name cannot class a build", func(t *testing.T) {
		runID, key := seedOwnedRun(t, pool, runningOwnerInstance, cellRunGeneration)
		ownerless, ownerlessKey := seedOwnedRun(t, pool, runningOwnerInstance, cellRunGeneration)
		if _, err := db.Exec(`UPDATE varroa.run_intents SET cell_instance = NULL WHERE run_id = $1`, ownerless); err != nil {
			t.Fatalf("clear the owner: %v", err)
		}
		foreign := func(change func(*IngestEnvelope)) IngestEnvelope {
			env := provenanceEnvelope(t, runID, key, runningOwnerInstance, trustedPayload())
			change(&env)
			return env
		}
		for name, env := range map[string]IngestEnvelope{
			"no instance":       foreign(func(e *IngestEnvelope) { e.CellInstance = "" }),
			"another cell":      foreign(func(e *IngestEnvelope) { e.Cell = "cell-b" }),
			"another namespace": foreign(func(e *IngestEnvelope) { e.Namespace = "other" }),
			"another cluster":   foreign(func(e *IngestEnvelope) { e.Cluster = "member-b" }),
			"a run of no owner": provenanceEnvelope(t, ownerless, ownerlessKey, runningOwnerInstance, trustedPayload()),
		} {
			res, err := g.Apply(context.Background(), env)
			if err != nil || !res.ForeignSender {
				t.Errorf("%s: ForeignSender = %v, error = %v, want true and no error", name, res.ForeignSender, err)
			}
		}
		for _, id := range []uuid.UUID{runID, ownerless} {
			if got := readProvenance(t, db, id); got != (storedProvenance{}) {
				t.Errorf("columns = %+v, want six empty columns", got)
			}
		}
	})
}

func TestCheckoutKeepsProvenance(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)

	t.Run("A checkout step does not change the trusted revision", func(t *testing.T) {
		runID, key := seedOwnedRun(t, pool, runningOwnerInstance, cellRunGeneration)
		mustApply(t, g, provenanceEnvelope(t, runID, key, runningOwnerInstance, trustedPayload()))
		source := newTestEnvelope(t, runID, key, KindRunSource, RunSourcePayload{
			Seq: 2, Branch: strPtr("other"), SCMRevision: strPtr("bbb222"),
		})
		source.CellInstance = runningOwnerInstance
		mustApply(t, g, source)

		var revision string
		if err := db.QueryRow(`SELECT scm_revision FROM varroa.runs WHERE run_id = $1`, runID).Scan(&revision); err != nil {
			t.Fatalf("read scm_revision: %v", err)
		}
		if revision != "bbb222" {
			t.Fatalf("scm_revision = %q, want bbb222", revision)
		}
		if got := readProvenance(t, db, runID); got != trustedColumns {
			t.Fatalf("columns = %+v, want %+v", got, trustedColumns)
		}
	})
}

func TestProvenanceNotifiesNothing(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	runID, key := seedOwnedRun(t, pool, runningOwnerInstance, cellRunGeneration)
	g := NewIngester(pool, nil, nil)
	notifier, sent, _ := newCaptureNotifier(t)
	defer notifier.Close()
	g.SetRunNotifier(notifier)

	t.Run("A provenance write publishes nothing", func(t *testing.T) {
		mustApply(t, g, provenanceEnvelope(t, runID, key, runningOwnerInstance, trustedPayload()))
		if got := readProvenance(t, db, runID); got != trustedColumns {
			t.Fatalf("columns = %+v, want %+v", got, trustedColumns)
		}
		if got := sent.count(); got != 0 {
			t.Fatalf("published %d notifications, want 0", got)
		}
	})
}

// TestProvenanceHasOneWriter reads the source files of the package. Only
// applyRunProvenance may name one of the six columns in an assignment or in the
// column list of an insert into runs, so no later event can change the first
// record.
func TestProvenanceHasOneWriter(t *testing.T) {
	t.Parallel()

	const columns = `\b(build_class|source_branch|revision_decision|trusted_repository|trusted_ref|trusted_commit)\b`
	column := regexp.MustCompile(columns)
	assignment := regexp.MustCompile(columns + `\s*=`)
	insertRun := regexp.MustCompile(`INSERT INTO varroa\.runs\s*\(([^)]*)\)`)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("list source files: %v", err)
	}
	found, inserts := 0, 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		matches := assignment.FindAllString(string(src), -1)
		for _, insert := range insertRun.FindAllStringSubmatch(string(src), -1) {
			inserts += len(column.FindAllString(insert[1], -1))
			if name != "ingest_provenance.go" && column.MatchString(insert[1]) {
				t.Errorf("%s inserts a run with a provenance column: only applyRunProvenance may write one", name)
			}
		}
		if name == "ingest_provenance.go" {
			found = len(matches)
			continue
		}
		if len(matches) > 0 {
			t.Errorf("%s assigns %q: only applyRunProvenance may write a provenance column", name, matches)
		}
	}
	if found != 6 || inserts != 6 {
		t.Fatalf("ingest_provenance.go holds %d assignments and %d insert columns, want 6 and 6", found, inserts)
	}
}

// provenanceRun is one run of a chain that a test seeds.
type provenanceRun struct {
	class          string // empty for a run with no record
	replayOf       *uuid.UUID
	restartOf      *uuid.UUID
	scriptReplaced bool
}

// seedProvenanceRun seeds one started run. Each run of a class that allows it
// stores the decision "trusted", so a test sees that only the rule removes the
// revision.
func seedProvenanceRun(t *testing.T, pool *pgxpool.Pool, db *sql.DB, r provenanceRun) uuid.UUID {
	t.Helper()
	runID, key := seedOwnedRun(t, pool, runningOwnerInstance, cellRunGeneration)
	if r.class != "" {
		payload := trustedPayload()
		payload.BuildClass = r.class
		if r.class == buildClassFork || r.class == buildClassUnknown {
			payload = RunProvenancePayload{BuildClass: r.class, RevisionDecision: revisionDecisionNone}
		}
		mustApply(t, NewIngester(pool, nil, nil), provenanceEnvelope(t, runID, key, runningOwnerInstance, payload))
	}
	linkSources(t, db, runID, r.replayOf, r.restartOf)
	if _, err := db.Exec(`UPDATE varroa.run_intents SET script_replaced = $2 WHERE run_id = $1`, runID, r.scriptReplaced); err != nil {
		t.Fatalf("mark the intent: %v", err)
	}
	return runID
}

// linkSources names the source runs of runID.
func linkSources(t *testing.T, db *sql.DB, runID uuid.UUID, replayOf, restartOf *uuid.UUID) {
	t.Helper()
	if _, err := db.Exec(`UPDATE varroa.runs SET replay_of = $2, restart_of = $3 WHERE run_id = $1`,
		runID, replayOf, restartOf); err != nil {
		t.Fatalf("link the source runs: %v", err)
	}
}

// readEffectiveProvenance loads the intent of runID and answers its effective
// provenance, as an admission does.
func readEffectiveProvenance(t *testing.T, pool *pgxpool.Pool, runID uuid.UUID) (Provenance, error) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	intent, err := loadIntent(ctx, tx, runID)
	if err != nil {
		t.Fatalf("loadIntent: %v", err)
	}
	return effectiveProvenance(ctx, tx, intent)
}

func TestEffectiveProvenance(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	seed := func(t *testing.T, r provenanceRun) uuid.UUID {
		t.Helper()
		return seedProvenanceRun(t, pool, db, r)
	}
	// check asserts the class, the absence of a trusted revision, and a cause
	// that names each value of causeHas.
	check := func(t *testing.T, runID uuid.UUID, wantClass string, causeHas ...string) {
		t.Helper()
		got, err := readEffectiveProvenance(t, pool, runID)
		if err != nil {
			t.Fatalf("effectiveProvenance: %v", err)
		}
		if got.Class != wantClass {
			t.Errorf("class = %q, want %q", got.Class, wantClass)
		}
		if got.Trusted != nil {
			t.Errorf("trusted = %+v, want none", got.Trusted)
		}
		if len(causeHas) == 0 && got.Cause != "" {
			t.Errorf("cause = %q, want none", got.Cause)
		}
		for _, part := range causeHas {
			if !strings.Contains(got.Cause, part) {
				t.Errorf("cause = %q, want it to hold %q", got.Cause, part)
			}
		}
	}

	t.Run("A run that read its script from its job", func(t *testing.T) {
		for _, class := range []string{buildClassFork, buildClassUnknown, buildClassChangeRequest, buildClassNotChangeRequest} {
			got, err := readEffectiveProvenance(t, pool, seed(t, provenanceRun{class: class}))
			if err != nil {
				t.Fatalf("effectiveProvenance: %v", err)
			}
			if got.Class != class || got.Cause != "" {
				t.Errorf("provenance = %+v, want the class %q and no cause", got, class)
			}
			want := Revision{Repository: "https://git.example.com/acme/app", Ref: "refs/heads/main", Commit: "aaa111"}
			if class == buildClassFork || class == buildClassUnknown {
				if got.Trusted != nil {
					t.Errorf("%s: trusted = %+v, want none", class, got.Trusted)
				}
			} else if got.Trusted == nil || *got.Trusted != want {
				t.Errorf("%s: trusted = %+v, want %+v", class, got.Trusted, want)
			}
		}
	})

	t.Run("A run with no record is not ready", func(t *testing.T) {
		source := seed(t, provenanceRun{class: buildClassFork})
		for _, r := range []provenanceRun{{}, {scriptReplaced: true}, {replayOf: &source}} {
			if _, err := readEffectiveProvenance(t, pool, seed(t, r)); !errors.Is(err, errProvenanceMissing) {
				t.Errorf("run %+v: error = %v, want errProvenanceMissing", r, err)
			}
		}
		if _, err := readEffectiveProvenance(t, pool, seedGrantedIntent(t, pool, "manual:no-row")); !errors.Is(err, errProvenanceMissing) {
			t.Errorf("a run with no row: error = %v, want errProvenanceMissing", err)
		}
	})

	t.Run("A replay after a change of the job", func(t *testing.T) {
		source := seed(t, provenanceRun{class: buildClassFork})
		check(t, seed(t, provenanceRun{class: buildClassNotChangeRequest, replayOf: &source, scriptReplaced: true}), buildClassFork)
	})

	t.Run("A source run gives no better class", func(t *testing.T) {
		source := seed(t, provenanceRun{class: buildClassNotChangeRequest})
		check(t, seed(t, provenanceRun{class: buildClassChangeRequest, replayOf: &source}), buildClassChangeRequest)
	})

	t.Run("A replay whose source run is gone", func(t *testing.T) {
		source := seed(t, provenanceRun{class: buildClassNotChangeRequest})
		// Each own class gives unknown, also fork, and the cause names the source.
		replays := make([]uuid.UUID, 0, 5)
		for _, class := range []string{buildClassFork, buildClassUnknown, buildClassChangeRequest, buildClassNotChangeRequest} {
			replays = append(replays, seed(t, provenanceRun{class: class, replayOf: &source, scriptReplaced: true}))
		}
		replays = append(replays, seed(t, provenanceRun{class: buildClassUnknown, replayOf: &replays[0]}))
		for _, table := range []string{"runs", "run_intents"} {
			if _, err := db.Exec(`DELETE FROM varroa.`+table+` WHERE run_id = $1`, source); err != nil {
				t.Fatalf("delete the source from %s: %v", table, err)
			}
			for _, replay := range replays {
				check(t, replay, buildClassUnknown, source.String(), "gone")
			}
		}
	})

	t.Run("A replay of a restart keeps the fork of the first run", func(t *testing.T) {
		a := seed(t, provenanceRun{class: buildClassFork})
		b := seed(t, provenanceRun{class: buildClassNotChangeRequest, restartOf: &a, scriptReplaced: true})
		c := seed(t, provenanceRun{class: buildClassNotChangeRequest, replayOf: &b, scriptReplaced: true})
		check(t, b, buildClassFork)
		check(t, c, buildClassFork)
	})

	t.Run("A source run with no provenance record", func(t *testing.T) {
		source := seed(t, provenanceRun{})
		for _, class := range []string{buildClassFork, buildClassNotChangeRequest} {
			check(t, seed(t, provenanceRun{class: class, replayOf: &source, scriptReplaced: true}),
				buildClassUnknown, source.String(), "no provenance record")
		}
	})

	t.Run("A replay with the same script has no trusted revision", func(t *testing.T) {
		source := seed(t, provenanceRun{class: buildClassNotChangeRequest})
		check(t, seed(t, provenanceRun{class: buildClassNotChangeRequest, replayOf: &source}), buildClassNotChangeRequest)
		check(t, seed(t, provenanceRun{class: buildClassNotChangeRequest, restartOf: &source}), buildClassNotChangeRequest)
	})

	t.Run("A restart from the Jenkins page", func(t *testing.T) {
		restart := seed(t, provenanceRun{class: buildClassNotChangeRequest, scriptReplaced: true})
		check(t, restart, buildClassUnknown, restart.String(), "script")
		check(t, seed(t, provenanceRun{class: buildClassNotChangeRequest, replayOf: &restart, scriptReplaced: true}),
			buildClassUnknown, restart.String(), "script")
		fork := seed(t, provenanceRun{class: buildClassFork, scriptReplaced: true})
		check(t, fork, buildClassUnknown, fork.String(), "script")
	})

	t.Run("A later start does not remove the source that the key names", func(t *testing.T) {
		fork := seed(t, provenanceRun{class: buildClassFork})
		other := seed(t, provenanceRun{class: buildClassNotChangeRequest})
		g := NewIngester(pool, nil, nil)
		for _, scheme := range []string{"replay", "restart"} {
			key := scheme + ":" + fork.String() + ":" + newTestUUIDv7String()
			runID := seedGrantedIntent(t, pool, key)
			mustApply(t, g, newTestEnvelope(t, runID, key, KindRunProvenance, trustedPayload()))
			for _, source := range []uuid.UUID{fork, other} {
				payload := RunStartedPayload{ReplayOf: strPtr(source.String())}
				if scheme == "restart" {
					payload = RunStartedPayload{RestartOf: strPtr(source.String())}
				}
				mustApply(t, g, newTestEnvelope(t, runID, key, KindRunStarted, payload))
				check(t, runID, buildClassFork)
			}
		}
	})

	t.Run("A start of another cell writes no source", func(t *testing.T) {
		fork := seed(t, provenanceRun{class: buildClassFork})
		clean := seed(t, provenanceRun{class: buildClassNotChangeRequest})
		replay := seed(t, provenanceRun{class: buildClassNotChangeRequest, replayOf: &fork, scriptReplaced: true})
		marked := seed(t, provenanceRun{class: buildClassNotChangeRequest, scriptReplaced: true})
		g := NewIngester(pool, nil, nil)
		for _, instance := range []string{"", "another-pod"} {
			for _, runID := range []uuid.UUID{replay, marked} {
				var key string
				if err := db.QueryRow(`SELECT intent_key FROM varroa.run_intents WHERE run_id = $1`, runID).Scan(&key); err != nil {
					t.Fatalf("read the key: %v", err)
				}
				env := newTestEnvelope(t, runID, key, KindRunStarted, RunStartedPayload{
					ReplayOf: strPtr(clean.String()), RestartOf: strPtr(clean.String()),
				})
				env.CellInstance = instance
				mustApply(t, g, env)
			}
			check(t, replay, buildClassFork)
			check(t, marked, buildClassUnknown, marked.String(), "script")
		}
	})

	t.Run("A start for a run with no owner writes no source", func(t *testing.T) {
		clean := seed(t, provenanceRun{class: buildClassNotChangeRequest})
		const key = "manual:provenance-no-owner"
		runID := seedGrantedIntent(t, pool, key)
		if _, err := db.Exec(`UPDATE varroa.run_intents SET cell_instance = NULL WHERE run_id = $1`, runID); err != nil {
			t.Fatalf("clear the owner: %v", err)
		}
		mustApply(t, NewIngester(pool, nil, nil), newTestEnvelope(t, runID, key, KindRunStarted, RunStartedPayload{
			ReplayOf: strPtr(clean.String()), RestartOf: strPtr(clean.String()),
		}))
		var status string
		var linked bool
		if err := db.QueryRow(`
			SELECT status, replay_of IS NOT NULL OR restart_of IS NOT NULL
			FROM varroa.runs WHERE run_id = $1`, runID).Scan(&status, &linked); err != nil {
			t.Fatalf("read the run: %v", err)
		}
		if status != StatusRunning || linked {
			t.Fatalf("status = %s, linked = %v, want RUNNING and no link", status, linked)
		}
	})

	t.Run("A key that names no valid source", func(t *testing.T) {
		// The source exists and has no script mark, so the claim of a restart
		// that the Go parser reads gives no mark either.
		id := seed(t, provenanceRun{class: buildClassNotChangeRequest}).String()
		for _, source := range []string{"urn:uuid:" + id, "{" + id + "}", strings.ReplaceAll(id, "-", ""), "no-run"} {
			for _, scheme := range []string{"replay:", "restart:"} {
				key := scheme + source + ":" + newTestUUIDv7String()
				runID := seedGrantedIntent(t, pool, key)
				mustApply(t, NewIngester(pool, nil, nil), newTestEnvelope(t, runID, key, KindRunProvenance, trustedPayload()))
				check(t, runID, buildClassUnknown, runID.String(), "no valid source")
			}
		}
	})

	t.Run("A retry reads its script from the job", func(t *testing.T) {
		fork := seed(t, provenanceRun{class: buildClassFork})
		key := "retry:" + fork.String()
		runID := seedGrantedIntent(t, pool, key)
		mustApply(t, NewIngester(pool, nil, nil), newTestEnvelope(t, runID, key, KindRunProvenance, trustedPayload()))
		got, err := readEffectiveProvenance(t, pool, runID)
		if err != nil || got.Class != buildClassNotChangeRequest || got.Trusted == nil {
			t.Fatalf("provenance = %+v, error = %v, want the own class and the trusted revision", got, err)
		}
	})

	t.Run("The lower of two source runs wins", func(t *testing.T) {
		replayed := seed(t, provenanceRun{class: buildClassNotChangeRequest})
		restarted := seed(t, provenanceRun{class: buildClassChangeRequest})
		check(t, seed(t, provenanceRun{class: buildClassNotChangeRequest, replayOf: &replayed, restartOf: &restarted}),
			buildClassChangeRequest)
	})

	t.Run("A loop in the data ends", func(t *testing.T) {
		a := seed(t, provenanceRun{class: buildClassChangeRequest})
		b := seed(t, provenanceRun{class: buildClassNotChangeRequest, replayOf: &a})
		linkSources(t, db, a, nil, &b)
		check(t, a, buildClassChangeRequest)
		check(t, b, buildClassChangeRequest)
		linkSources(t, db, a, &a, &a)
		check(t, a, buildClassChangeRequest)
	})
}

// TestMarkedRunIsNotTrusted proves that a stored decision "trusted" gives no
// revision to a run with a replaced script, and that the stored record stays.
func TestMarkedRunIsNotTrusted(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	runID := seedProvenanceRun(t, pool, db, provenanceRun{class: buildClassNotChangeRequest, scriptReplaced: true})
	got, err := readEffectiveProvenance(t, pool, runID)
	if err != nil {
		t.Fatalf("effectiveProvenance: %v", err)
	}
	if got.Trusted != nil {
		t.Fatalf("trusted = %+v, want none", got.Trusted)
	}
	if stored := readProvenance(t, db, runID); stored != trustedColumns {
		t.Fatalf("columns = %+v, want %+v", stored, trustedColumns)
	}
}
