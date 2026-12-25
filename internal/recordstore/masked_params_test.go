package recordstore

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestRerunRefusal(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, params, want string
	}{
		{"no column", ``, ""},
		{"null column", `null`, ""},
		{"no parameter", `{}`, ""},
		{"plain values", `{"BRANCH":"main","TOKEN":""}`, ""},
		{"masked value", `{"BRANCH":"main","TOKEN":"<masked>"}`, RerunRefusalMaskedParameter},
		{"masked text inside a value", `{"NOTE":"the value is <masked> here"}`, ""},
		{"masked name", `{"<masked>":"main"}`, ""},
		{"cut value", `{"BRANCH":"main","CONFIG":"` + strings.Repeat("x", CutParamLength) + `"}`, RerunRefusalCutParameter},
		{"long whole value", `{"CONFIG":"` + strings.Repeat("x", CutParamLength+1) + `"}`, ""},
		{"masked value beside a cut one", `{"CONFIG":"` + strings.Repeat("x", CutParamLength) + `","TOKEN":"<masked>"}`, RerunRefusalMaskedParameter},
		{"unreadable column", `{"TOKEN":`, ""},
	} {
		if got := RerunRefusal(json.RawMessage(tc.params)); got != tc.want {
			t.Errorf("%s: RerunRefusal = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestSweepInterruptedRuns_MaskedParameterGetsNoRetry asserts the sweep
// marks two lost runs of a tenant with the automatic policy, retries the
// run with plain values, and publishes no retry for the run with a masked
// value. The skip is counted with its reason.
func TestSweepInterruptedRuns_MaskedParameterGetsNoRetry(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	past := time.Now().Add(-17 * time.Minute)
	seed := func(params string) string {
		runID := seedRunningRun(t, pool, newTestClaimRequest("manual:"+newTestUUIDv7String(), cellRunGeneration))
		if _, err := db.Exec(`UPDATE varroa.runs SET heartbeat_received_at = $1, params = $2::jsonb WHERE run_id = $3`,
			past, params, runID); err != nil {
			t.Fatalf("seed run: %v", err)
		}
		return runID.String()
	}
	masked := seed(`{"BRANCH":"main","TOKEN":"<masked>"}`)
	plain := seed(`{"BRANCH":"main"}`)
	seedTenantPlacementLiveness(t, db, "i0", true, nil, nil,
		[]TenantSyncDeadInstance{{Instance: "pod-a", LastSeenAt: past}})
	if _, err := db.Exec(`
		UPDATE varroa.tenant_placements SET policy = '{"interruptedRetry":"automatic"}'::jsonb
		WHERE cluster = $1 AND tenant = $2
	`, testCluster, testTenant); err != nil {
		t.Fatalf("set automatic retry policy: %v", err)
	}

	setPlacementMembers(t, db, testTenant, []member{activeMember("cell-a2", 0, "i0")}, map[string]int32{})

	mp, reader := newTestMeterProvider(t)
	metrics, err := NewInterruptedMetrics(mp)
	if err != nil {
		t.Fatalf("new interrupted metrics: %v", err)
	}
	conn, cleanup := newSweepTestBus(t)
	defer cleanup()
	freshenSweepConsumer(t, conn)
	wait := collectBackstopActions(t, conn)

	marked, err := SweepInterruptedRuns(context.Background(), pool, conn, nil, nil, metrics, nil, nil,
		nil, DefaultSweepMaxPending, time.Now(), testGrace, "", nil)
	if err != nil {
		t.Fatalf("SweepInterruptedRuns: %v", err)
	}
	if marked != 2 {
		t.Fatalf("marked = %d, want 2", marked)
	}

	retry := wait(1)[0]
	if retry.Kind != LedgerActionRetryRun || retry.IntentKey != "retry:"+plain {
		t.Fatalf("action = %s %s, want retry_run of %s and none of %s", retry.Kind, retry.IntentKey, plain, masked)
	}
	if n := sumCounterByAttr(t, reader, "recorder_retry_skipped_total", "reason", RerunRefusalMaskedParameter); n != 1 {
		t.Fatalf("recorder_retry_skipped_total{reason=masked-parameter} = %d, want 1", n)
	}
}
