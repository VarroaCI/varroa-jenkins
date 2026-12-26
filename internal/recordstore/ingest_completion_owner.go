package recordstore

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// completionFactKind reports whether kind carries a fact that only the
// COMPLETED event of a build sends: its tests, its quality reports, and its
// artifacts. The sender's part of run.log takes the same owner test
// (ownedRunLog). run.stage and run.changes of the same event take the
// running-fact owner test (runningFactKind).
func completionFactKind(kind string) bool {
	switch kind {
	case KindRunTests, KindRunQuality, KindRunArtifacts:
		return true
	}
	return false
}

// completionOwnerChecked reports whether the recorder tests the sender of
// a completion fact, or of a stored run-state file, of the run. It does so only for a cell run, which a
// claim grants under placement generation 1 or higher.
//
// A takeover or a resume moves only a cell run, so only a cell run can
// get the COMPLETED event of a stale cell. The gateway keeps that event's
// whole group when its owner read fails, so this test is the only owner
// check of such a group. A controller with no cell role runs one pod at a
// time. The replacement pod rule moves its run to the next pod
// (adoptReplacementPod). A completion fact moves no run and waits for no
// announce, so a test there would drop the facts of that pod.
func completionOwnerChecked(intent *intentRow) bool {
	return intent.placementGeneration != 0
}

// senderOwnsCompletion reports whether env's sender may write a
// completion fact, or a run-state file, onto the run that intent names. On a cell run it
// applies senderOwnsRun, the owner test of a running-build fact, in the
// caller's transaction. Every other run admits every sender.
func senderOwnsCompletion(ctx context.Context, tx pgx.Tx, intent *intentRow, env IngestEnvelope) (bool, error) {
	if !completionOwnerChecked(intent) {
		return true, nil
	}
	return senderOwnsRun(ctx, tx, intent, env)
}

// ownedRunLog answers the run.log envelope that the recorder may merge
// for env's sender. A sender that owns the run gets env unchanged. For a
// sender that does not own a cell run, the payload keeps only the facts
// that the gateway itself holds (gatewayLogFactsOnly). ok is false when
// nothing remains, and the caller then writes nothing.
//
// The gateway sends its own markers with the instance that the controller
// last registered on its replica, and that instance can differ from the
// owner. Such a marker holds only gateway facts, so it merges unchanged.
func ownedRunLog(ctx context.Context, tx pgx.Tx, intent *intentRow, env IngestEnvelope) (IngestEnvelope, bool, error) {
	owns, err := senderOwnsCompletion(ctx, tx, intent, env)
	if err != nil {
		return IngestEnvelope{}, false, err
	}
	if owns {
		return env, true, nil
	}
	facts, ok, err := gatewayLogFactsOnly(env.Payload)
	if err != nil || !ok {
		return IngestEnvelope{}, false, err
	}
	env.Payload = facts
	return env, true, nil
}

// gatewayLogFactsOnly reduces a run.log payload to the keys that only the
// gateway writes. It is an allowlist, so a key that the plugin's summary
// adds later is dropped.
//
//   - finalized true. The gateway sets it from its durable final index
//     entry.
//   - incomplete true, with incomplete_reason when the reason ranks below
//     logReasonPluginRank. A plugin token comes from the sender's own
//     summary, so the function drops it with its flag. The gateway sends
//     a late-chunk marker with no reason.
//   - writer_heartbeat_unix_ms, the gateway's writer heartbeat.
//
// The function drops chunk_count, dropped_bytes, finalized false, and
// incomplete false. The merge removes a stored generic reason for
// incomplete false, so a sender that does not own the run must not send
// it. ok is false when no key remains.
func gatewayLogFactsOnly(raw json.RawMessage) (json.RawMessage, bool, error) {
	var in struct {
		Finalized       *bool           `json:"finalized"`
		Incomplete      *bool           `json:"incomplete"`
		Reason          string          `json:"incomplete_reason"`
		WriterHeartbeat json.RawMessage `json:"writer_heartbeat_unix_ms"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, false, fmt.Errorf("%w: decode run.log payload: %v", ErrMalformedEnvelope, err)
		}
	}
	out := map[string]any{}
	if in.Finalized != nil && *in.Finalized {
		out["finalized"] = true
	}
	if in.Incomplete != nil && *in.Incomplete && logReasonRank(in.Reason) < logReasonPluginRank {
		out["incomplete"] = true
		if in.Reason != "" {
			out["incomplete_reason"] = in.Reason
		}
	}
	if len(in.WriterHeartbeat) > 0 && string(in.WriterHeartbeat) != "null" {
		out["writer_heartbeat_unix_ms"] = in.WriterHeartbeat
	}
	if len(out) == 0 {
		return nil, false, nil
	}
	facts, err := json.Marshal(out)
	if err != nil {
		return nil, false, fmt.Errorf("encode run.log gateway facts: %w", err)
	}
	return facts, true, nil
}
