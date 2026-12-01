package recordstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// completionFacts is what one run holds of the facts of a COMPLETED event:
// its one stage, its change list, its test counter, suites, and cases, its
// coverage and warnings reports, its artifact paths, and its result. Each
// list joins the stored names in order. Each field is empty when no write
// stored it.
type completionFacts struct {
	stage      string
	changes    string
	testsTotal int
	suites     string
	cases      string
	coverage   string
	warnings   string
	artifacts  string
	result     string
}

// readCompletionFacts reads the completion facts of runID.
func readCompletionFacts(t *testing.T, db *sql.DB, runID uuid.UUID) completionFacts {
	t.Helper()
	var f completionFacts
	if err := db.QueryRow(`
		SELECT COALESCE((SELECT name FROM varroa.run_stages WHERE run_id = $1 AND stage_id = $2), ''),
		       COALESCE((SELECT changes::text FROM varroa.runs WHERE run_id = $1), ''),
		       COALESCE((SELECT tests_total FROM varroa.runs WHERE run_id = $1), 0),
		       COALESCE((SELECT string_agg(suite, ',' ORDER BY suite) FROM varroa.run_tests WHERE run_id = $1), ''),
		       COALESCE((SELECT string_agg(name, ',' ORDER BY name) FROM varroa.run_test_cases WHERE run_id = $1), ''),
		       COALESCE((SELECT string_agg(name, ',' ORDER BY name) FROM varroa.run_coverage WHERE run_id = $1), ''),
		       COALESCE((SELECT string_agg(name, ',' ORDER BY name) FROM varroa.run_warnings WHERE run_id = $1), ''),
		       COALESCE((SELECT string_agg(path, ',' ORDER BY path) FROM varroa.run_artifacts WHERE run_id = $1), ''),
		       COALESCE((SELECT result FROM varroa.runs WHERE run_id = $1), '')
	`, runID, runningFactsStageID).Scan(&f.stage, &f.changes, &f.testsTotal, &f.suites, &f.cases,
		&f.coverage, &f.warnings, &f.artifacts, &f.result); err != nil {
		t.Fatalf("read completion facts: %v", err)
	}
	return f
}

// completionGroup builds the envelope group that the gateway publishes
// for one COMPLETED event of runID from sender, in the gateway's order.
// Every name carries tag, the test counter is total, and the run.log
// payload is logSummary.
func completionGroup(t *testing.T, runID uuid.UUID, intentKey, sender, tag string, total int, result string, logSummary map[string]any) []IngestEnvelope {
	t.Helper()
	changes, err := json.Marshal([]map[string]string{{"commit_id": tag}})
	if err != nil {
		t.Fatalf("marshal changes: %v", err)
	}
	envs := []IngestEnvelope{
		newTestEnvelope(t, runID, intentKey, KindRunStage, RunStagePayload{
			StageID: runningFactsStageID, Name: tag, NodeType: "stage", Status: "SUCCESS",
		}),
		newTestEnvelope(t, runID, intentKey, KindRunChanges, RunChangesPayload{Changes: changes}),
		newTestEnvelope(t, runID, intentKey, KindRunTests, RunTestsPayload{
			Total: total, Failed: 1,
			Suites: []RunTestSuitePayload{{Suite: tag, Total: total, Failed: 1}},
			Cases:  []RunTestCasePayload{{Suite: tag, ClassName: "C", Name: tag, Status: "FAILED"}},
		}),
		newTestEnvelope(t, runID, intentKey, KindRunQuality, RunQualityPayload{
			Coverage: []RunCoveragePayload{{ID: "jacoco", Name: tag}},
			Warnings: []RunWarningsPayload{{ID: "spotbugs", Name: tag, Total: total}},
		}),
		newTestEnvelope(t, runID, intentKey, KindRunArtifacts, RunArtifactsPayload{
			Path: tag + ".txt", SizeBytes: 1, BlobKey: "artifacts/" + tag + ".txt",
		}),
		newTestEnvelope(t, runID, intentKey, KindRunLog, logSummary),
		newTestEnvelope(t, runID, intentKey, KindRunCompleted, RunCompletedPayload{Result: &result}),
	}
	for i := range envs {
		envs[i].CellInstance = sender
	}
	return envs
}

// applyGroup applies each envelope of envs in order and answers the
// result of each write. Every write must answer no error, so the consumer
// acknowledges each message.
func applyGroup(t *testing.T, pool *pgxpool.Pool, envs []IngestEnvelope) []ApplyResult {
	t.Helper()
	g := NewIngester(pool, nil, nil)
	results := make([]ApplyResult, 0, len(envs))
	for _, env := range envs {
		res, err := g.Apply(context.Background(), env)
		if err != nil {
			t.Fatalf("apply %s from %q: %v", env.Kind, env.CellInstance, err)
		}
		results = append(results, res)
	}
	return results
}

// ownerCompletionFacts is what the owner's completionGroup with the tag
// "owner" and the result SUCCESS stores.
func ownerCompletionFacts() completionFacts {
	return completionFacts{
		stage: "owner", changes: `[{"commit_id": "owner"}]`, testsTotal: 3, suites: "owner", cases: "owner",
		coverage: "owner", warnings: "owner", artifacts: "owner.txt", result: "SUCCESS",
	}
}

// ownerLogSummary is the run.log payload of the owner's completion.
func ownerLogSummary() map[string]any {
	return map[string]any{"chunk_count": 4, "dropped_bytes": 0, "incomplete": false, "finalized": false}
}

// TestCompletionFactsOfAStaleCellInALedgerOutageAreDropped is the recorder
// half of a stale cell's COMPLETED event in a ledger outage. A takeover
// moved a cell run from meshDeadInstance to meshResumeTarget. The stale
// cell still finished its own copy of the build. The gateway's owner read
// failed, so the gateway forwarded the stale cell's whole group
// (TestOnBuildEventCompletedFromAStaleCellInALedgerOutageKeepsTheWholeGroup
// in internal/mite). The recorder must keep every fact of the owner's
// completion in both orders of arrival. It stores the stale completion as
// a foreign completion, and of the stale run.log it merges only the
// gateway's own facts.
func TestCompletionFactsOfAStaleCellInALedgerOutageAreDropped(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		staleFirst  bool
		staleLog    map[string]any
		wantForeign bool
		wantLog     map[string]any
	}{
		{
			name: "after the owner's group, with a gateway fact",
			staleLog: map[string]any{
				"chunk_count": 9, "dropped_bytes": 3, "incomplete": true, "incomplete_reason": "plugin-drop", "finalized": true,
			},
			wantLog: map[string]any{
				"chunk_count": float64(4), "dropped_bytes": float64(0), "incomplete": false, "finalized": true,
			},
		},
		{
			name:       "before the owner's group, with no gateway fact",
			staleFirst: true,
			staleLog: map[string]any{
				"chunk_count": 9, "dropped_bytes": 3, "incomplete": true, "incomplete_reason": "jenkins-restart", "finalized": false,
			},
			wantForeign: true,
			wantLog: map[string]any{
				"chunk_count": float64(4), "dropped_bytes": float64(0), "incomplete": false, "finalized": false,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pool, db := setupLedgerPool(t)
			runID, intentKey := seedMovedCellRun(t, pool, db)

			owner := completionGroup(t, runID, intentKey, meshResumeTarget, "owner", 3, "SUCCESS", ownerLogSummary())
			stale := completionGroup(t, runID, intentKey, meshDeadInstance, "stale", 7, "FAILURE", tc.staleLog)
			var staleResults []ApplyResult
			if tc.staleFirst {
				staleResults = applyGroup(t, pool, stale)
				applyGroup(t, pool, owner)
			} else {
				applyGroup(t, pool, owner)
				staleResults = applyGroup(t, pool, stale)
			}

			for i, res := range staleResults {
				env := stale[i]
				wantForeign := env.Kind != KindRunCompleted && (env.Kind != KindRunLog || tc.wantForeign)
				if res.ForeignSender != wantForeign {
					t.Errorf("stale %s: ForeignSender = %v, want %v", env.Kind, res.ForeignSender, wantForeign)
				}
				if res.ForeignSender {
					if _, ok := notificationFor(env, res); ok {
						t.Errorf("stale %s earns a notification, want none", env.Kind)
					}
				}
				if res.CompletedOwner {
					t.Errorf("stale %s: CompletedOwner = true, want a foreign completion", env.Kind)
				}
			}
			if got, want := readCompletionFacts(t, db, runID), ownerCompletionFacts(); got != want {
				t.Fatalf("completion facts = %+v, want the owner's %+v", got, want)
			}
			if got := readStoredLogSummary(t, db, runID); !reflect.DeepEqual(got, tc.wantLog) {
				t.Fatalf("log_summary = %v, want %v", got, tc.wantLog)
			}
		})
	}
}

// TestGatewayLogMarkersOfANonOwnerMergeOnACellRun asserts that a gateway
// marker stamped with an instance that does not own a cell run still
// merges. The gateway stamps its own markers with the instance that the
// controller last registered on its replica. Each marker holds only
// gateway facts.
func TestGatewayLogMarkersOfANonOwnerMergeOnACellRun(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	runID, intentKey := seedOwnedRun(t, pool, runningOwnerInstance, cellRunGeneration)
	owner := newTestEnvelope(t, runID, intentKey, KindRunLog, ownerLogSummary())
	owner.CellInstance = runningOwnerInstance
	payloads := []map[string]any{
		{"writer_heartbeat_unix_ms": 1700000000000},
		incompleteWith("gateway-gap"),
		{"finalized": true},
	}
	markers := make([]IngestEnvelope, 0, len(payloads)+1)
	markers = append(markers, owner)
	for _, payload := range payloads {
		env := newTestEnvelope(t, runID, intentKey, KindRunLog, payload)
		env.CellInstance = runningStaleInstance
		markers = append(markers, env)
	}

	for i, res := range applyGroup(t, pool, markers) {
		if res.ForeignSender {
			t.Errorf("marker %d: ForeignSender = true, want a merged gateway fact", i)
		}
	}
	want := map[string]any{
		"chunk_count": float64(4), "dropped_bytes": float64(0), "writer_heartbeat_unix_ms": float64(1700000000000),
		"incomplete": true, "incomplete_reason": "gateway-gap", "finalized": true,
	}
	if got := readStoredLogSummary(t, db, runID); !reflect.DeepEqual(got, want) {
		t.Fatalf("log_summary = %v, want %v", got, want)
	}
}

// TestCompletionFactsOfAnotherPodOnARunWithNoCellRoleMerge asserts that a
// run of a controller with no cell role takes the completion facts of
// each pod of the controller. A takeover or a resume never moves such a
// run. Its replacement pod can send its facts before the operator
// announces it, and the replacement pod rule decides that pod
// (adoptReplacementPod).
func TestCompletionFactsOfAnotherPodOnARunWithNoCellRoleMerge(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	runID, intentKey := seedOwnedRun(t, pool, runningOwnerInstance, 0)
	group := completionGroup(t, runID, intentKey, runningStaleInstance, "other", 5, "SUCCESS", map[string]any{
		"chunk_count": 6, "dropped_bytes": 0, "incomplete": false, "finalized": false,
	})
	var facts []IngestEnvelope
	for _, env := range group {
		if completionFactKind(env.Kind) || env.Kind == KindRunLog {
			facts = append(facts, env)
		}
	}

	for i, res := range applyGroup(t, pool, facts) {
		if res.ForeignSender {
			t.Errorf("%s: ForeignSender = true, want a merged fact", facts[i].Kind)
		}
	}
	got := readCompletionFacts(t, db, runID)
	if got.testsTotal != 5 || got.suites != "other" || got.cases != "other" ||
		got.coverage != "other" || got.warnings != "other" || got.artifacts != "other.txt" {
		t.Fatalf("completion facts = %+v, want the other pod's tests, reports, and artifact", got)
	}
	if summary := readStoredLogSummary(t, db, runID); summary["chunk_count"] != float64(6) {
		t.Fatalf("log_summary = %v, want the other pod's chunk count", summary)
	}
}

// TestGatewayLogFactsOnly pins the allowlist of the run.log keys that a
// sender which does not own a cell run may still send.
func TestGatewayLogFactsOnly(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		payload string
		want    map[string]any
	}{
		{
			name:    "a sender's summary keeps the gateway's finalized fact",
			payload: `{"chunk_count":9,"dropped_bytes":3,"incomplete":true,"incomplete_reason":"plugin-drop","finalized":true}`,
			want:    map[string]any{"finalized": true},
		},
		{
			name:    "a sender's complete summary keeps nothing",
			payload: `{"chunk_count":9,"dropped_bytes":0,"incomplete":false,"finalized":false}`,
		},
		{
			name:    "a plugin reason drops its flag",
			payload: `{"incomplete":true,"incomplete_reason":"jenkins-restart"}`,
		},
		{
			name:    "a gateway reason stays",
			payload: `{"incomplete":true,"incomplete_reason":"gateway-gap"}`,
			want:    map[string]any{"incomplete": true, "incomplete_reason": "gateway-gap"},
		},
		{
			name:    "a generic reason stays",
			payload: `{"incomplete":true,"incomplete_reason":"finalize-deadline"}`,
			want:    map[string]any{"incomplete": true, "incomplete_reason": "finalize-deadline"},
		},
		{
			name:    "a late-chunk marker with no reason stays",
			payload: `{"incomplete":true}`,
			want:    map[string]any{"incomplete": true},
		},
		{
			name:    "a writer heartbeat stays",
			payload: `{"writer_heartbeat_unix_ms":1700000000000}`,
			want:    map[string]any{"writer_heartbeat_unix_ms": float64(1700000000000)},
		},
		{
			name:    "an unknown key is dropped",
			payload: `{"future_key":1}`,
		},
		{name: "an empty payload keeps nothing", payload: ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, ok, err := gatewayLogFactsOnly(json.RawMessage(tc.payload))
			if err != nil {
				t.Fatalf("gatewayLogFactsOnly: %v", err)
			}
			if ok != (tc.want != nil) {
				t.Fatalf("ok = %v, want %v (payload %s)", ok, tc.want != nil, raw)
			}
			if !ok {
				return
			}
			got := map[string]any{}
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("decode %s: %v", raw, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("facts = %v, want %v", got, tc.want)
			}
		})
	}

	if _, _, err := gatewayLogFactsOnly(json.RawMessage(`[1]`)); !errors.Is(err, ErrMalformedEnvelope) {
		t.Fatalf("malformed payload: err = %v, want ErrMalformedEnvelope", err)
	}
}
