package recordstore

import (
	"encoding/json"
	"reflect"
	"testing"
)

// TestFinalizedMarkerWithAStoredGapOfANonOwnerMergesOnACellRun asserts that
// the gateway's finalized marker with the gateway-gap mark merges whole on a
// cell run, also when the gateway stamps an instance that does not own the
// run. gateway-gap ranks below the plugin tokens, so gatewayLogFactsOnly
// keeps it. A later owner summary that reports a complete log keeps the
// loss.
func TestFinalizedMarkerWithAStoredGapOfANonOwnerMergesOnACellRun(t *testing.T) {
	t.Parallel()

	marker := map[string]any{"finalized": true, "incomplete": true, "incomplete_reason": logReasonGatewayGap}
	in, err := json.Marshal(marker)
	if err != nil {
		t.Fatalf("encode marker: %v", err)
	}
	raw, ok, err := gatewayLogFactsOnly(in)
	if err != nil || !ok {
		t.Fatalf("gatewayLogFactsOnly: ok=%v err=%v, want the marker's facts", ok, err)
	}
	facts := map[string]any{}
	if err := json.Unmarshal(raw, &facts); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	if !reflect.DeepEqual(facts, marker) {
		t.Fatalf("facts = %v, want the whole marker %v", facts, marker)
	}

	pool, db := setupLedgerPool(t)
	runID, intentKey := seedOwnedRun(t, pool, runningOwnerInstance, cellRunGeneration)
	gap := newTestEnvelope(t, runID, intentKey, KindRunLog, marker)
	gap.CellInstance = runningStaleInstance
	owner := newTestEnvelope(t, runID, intentKey, KindRunLog, ownerLogSummary())
	owner.CellInstance = runningOwnerInstance

	for i, res := range applyGroup(t, pool, []IngestEnvelope{gap, owner}) {
		if res.ForeignSender {
			t.Errorf("envelope %d: ForeignSender = true, want a merged fact", i)
		}
	}
	want := map[string]any{
		"chunk_count": float64(4), "dropped_bytes": float64(0),
		"incomplete": true, "incomplete_reason": logReasonGatewayGap, "finalized": true,
	}
	if got := readStoredLogSummary(t, db, runID); !reflect.DeepEqual(got, want) {
		t.Fatalf("log_summary = %v, want %v", got, want)
	}
}
