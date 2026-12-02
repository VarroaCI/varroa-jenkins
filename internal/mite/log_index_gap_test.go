package mite

import (
	"context"
	"fmt"
	"testing"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/recordstore/blob"
)

// sendInst2FinalChunk sends the empty final chunk seq of runID from the
// moved writer ns1/cell1/inst2 and waits for its ack.
func sendInst2FinalChunk(t *testing.T, h *BusHandler, sender *recordingSender, runID string, seq int64) {
	t.Helper()
	before := len(sender.logAcks())
	h.OnLogChunk("cell1", "ns1", &mitev1.LogChunk{
		RunId: runID, Seq: seq, Final: true, CellInstance: "inst2", JobPath: "tenant-a/build",
	})
	if got := waitForLogAcks(t, sender, before+1)[before]; got.Status != logAckStatusStored || got.AckSeq != seq {
		t.Fatalf("final chunk %d: expected STORED ack_seq=%d, got %+v", seq, seq, got)
	}
}

// storeMovedRunWithAGap indexes chunks 0 to 3 of runID from inst1, moves
// the run to inst2, and sends inst2's chunk 2, which lands on a part of
// inst1 and marks the gap. It then stores inst2's chunk 4. final also
// stores inst2's empty final chunk 5.
func storeMovedRunWithAGap(t *testing.T, h *BusHandler, owner *fakeOwnerRequester, sender *recordingSender, runID string, final bool) {
	t.Helper()
	storeIndexedRunFromOneWriter(t, h, sender, runID, 3)
	owner.setAnswer(runID, ownerLookupResponse{Found: true, Cluster: "core", Namespace: "ns1", Cell: "cell1", Instance: "inst2"})
	h.ownerCache.invalidate(runID)
	sendAndExpectStored(t, h, sender, runID, 2, 3)
	sendAndExpectStored(t, h, sender, runID, 4, 4)
	if final {
		sendInst2FinalChunk(t, h, sender, runID, 5)
	}
}

// gapEntries answers the sequences of the stored index entries of runID
// that carry gap true.
func gapEntries(t *testing.T, store blob.Store, runID string) map[int64]bool {
	t.Helper()
	entries, _, _, err := readLogIndex(context.Background(), store, blob.LogIndexKey(runID))
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	out := map[int64]bool{}
	for seq, e := range entries {
		if e.Gap {
			out[seq] = true
		}
	}
	return out
}

// lastFinalizedMarker answers the payload of the last run.log envelope of
// runID that sets finalized true.
func lastFinalizedMarker(t *testing.T, pub *fakePublisher, runID string) map[string]interface{} {
	t.Helper()
	for i := pub.publishedCount() - 1; i >= 0; i-- {
		env := pub.envelopeAt(i)
		if env.Kind != kindRunLog || env.RunID != runID {
			continue
		}
		if v, _ := env.Payload["finalized"].(bool); v {
			return env.Payload
		}
	}
	t.Fatalf("no finalized marker of %s was published", runID)
	return nil
}

// assertMarkerCarriesTheGap asserts that the marker sets finalized true
// and incomplete true with the reason gateway-gap.
func assertMarkerCarriesTheGap(t *testing.T, payload map[string]interface{}) {
	t.Helper()
	incomplete, _ := payload["incomplete"].(bool)
	reason, _ := payload["incomplete_reason"].(string)
	if !incomplete || reason != logReasonGatewayGap || len(payload) != 3 {
		t.Fatalf("marker payload = %v, want finalized true and incomplete true with %q", payload, logReasonGatewayGap)
	}
}

// TestOnLogChunkMovedBuildStoresTheGapInItsIndexEntries pins the stored
// gap. A moved build's chunk on a part of the old writer loses its lines
// and leaves no hole. Each index entry that the gateway writes after the
// mark carries gap true, the final entry too, and the finalized marker
// carries the gap. The entries before the mark carry none.
func TestOnLogChunkMovedBuildStoresTheGapInItsIndexEntries(t *testing.T) {
	sender := &recordingSender{}
	owner := newFakeOwnerRequester()
	runID := newTestRunID()
	owner.setAnswer(runID, ownerAnswer())
	pub := &fakePublisher{}
	h := newLogTestHandler(t, owner, sender)
	h.publisher = pub

	storeMovedRunWithAGap(t, h, owner, sender, runID, true)

	if got := gapEntries(t, h.logStore, runID); len(got) != 2 || !got[4] || !got[5] {
		t.Fatalf("entries with gap = %v, want 4 and 5 only", got)
	}
	assertMarkerCarriesTheGap(t, lastFinalizedMarker(t, pub, runID))
}

// TestRestartRecoveryRestoresAStoredGatewayGap pins the gap across a
// gateway restart. A restarted gateway reads the gap from the index. Its
// next entries carry it, its finalized marker carries it, and it reports
// the run gateway-gap. The first gateway has no publisher, so no envelope
// of it reaches the bus.
func TestRestartRecoveryRestoresAStoredGatewayGap(t *testing.T) {
	for _, tc := range []struct {
		name string
		// final is true when the first gateway stored the final chunk.
		final bool
	}{
		{name: "the restart comes before the final chunk", final: false},
		{name: "the mite sends the final chunk again after the restart", final: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := newFakeOwnerRequester()
			runID := newTestRunID()
			owner.setAnswer(runID, ownerAnswer())
			store := newTestLogStore(t)
			firstSender := &recordingSender{}
			first := newLogTestHandlerOnStore(t, owner, firstSender, store)
			storeMovedRunWithAGap(t, first, owner, firstSender, runID, tc.final)

			sender := &recordingSender{}
			restarted := newLogTestHandlerOnStore(t, owner, sender, store)
			pub := &fakePublisher{}
			restarted.publisher = pub
			sendInst2FinalChunk(t, restarted, sender, runID, 5)

			if got := gapEntries(t, store, runID); len(got) != 2 || !got[4] || !got[5] {
				t.Fatalf("entries with gap = %v, want 4 and 5 only", got)
			}
			assertMarkerCarriesTheGap(t, lastFinalizedMarker(t, pub, runID))
			assertRunGatewayGap(t, restarted, runID)
		})
	}
}

// TestMovedWriterAboveAFinishedLogStoresAGapAfterTheMarker pins the order
// that lets a stored gap follow a finalized summary. A gateway with no
// state for a finished log publishes the finalized marker at recovery,
// before it adopts the moved writer. The moved writer's chunk 0 then lands
// on a part of the old writer and marks the gap, and its chunk above the
// final entry stores gap true. Only the one gap publish carries the gap to
// the record, so the recorder's readers of the index must apply it to a
// finalized summary too. The store holds the part write of chunk 0 until
// chunk 2 is queued, so the state is not evicted between the two chunks.
func TestMovedWriterAboveAFinishedLogStoresAGapAfterTheMarker(t *testing.T) {
	owner := newFakeOwnerRequester()
	runID := newTestRunID()
	owner.setAnswer(runID, ownerAnswer())
	store := newTestLogStore(t)
	storeLogWithNoMarker(t, owner, store, runID, true)

	owner.setAnswer(runID, ownerLookupResponse{Found: true, Cluster: "core", Namespace: "ns1", Cell: "cell1", Instance: "inst2"})
	sender := &recordingSender{}
	gate := newGatedLogPartStore(store, runID, 0)
	h := newLogTestHandlerOnStore(t, owner, sender, gate)
	pub := &fakePublisher{}
	h.publisher = pub
	for _, seq := range []int64{0, 2} {
		h.OnLogChunk("cell1", "ns1", &mitev1.LogChunk{
			RunId: runID, Seq: seq, Data: []byte(fmt.Sprintf("b%d ", seq)), CellInstance: "inst2",
		})
		if seq == 0 {
			waitForGate(t, gate)
		}
	}
	close(gate.release)
	acks := waitForLogAcks(t, sender, 2)
	for i, want := range []int64{1, 2} {
		if acks[i].Status != logAckStatusStored || acks[i].AckSeq != want {
			t.Fatalf("ack %d = %+v, want STORED ack_seq=%d", i, acks[i], want)
		}
	}

	if got := lastFinalizedMarker(t, pub, runID); len(got) != 1 {
		t.Fatalf("marker payload = %v, want only finalized true: recovery found no gap yet", got)
	}
	assertRunGatewayGap(t, h, runID)
	if got := gapEntries(t, store, runID); len(got) != 1 || !got[2] {
		t.Fatalf("entries with gap = %v, want entry 2 above the final entry", got)
	}
}

// TestIndexEntryOfAnotherReplicaWithTheOtherGapIsTheSameEntry pins the
// rule for two gateway replicas of one writer. Both can write the same
// index entry, and only the replica that marked the gap knows it. A slot
// that holds the same entry with the other gap value is the chunk's own
// entry: the chunk is stored, the run stays open, and a stored gap joins
// the run's mark.
func TestIndexEntryOfAnotherReplicaWithTheOtherGapIsTheSameEntry(t *testing.T) {
	for _, tc := range []struct {
		name string
		// localGap marks this replica's run gateway-gap before chunk 1.
		localGap bool
	}{
		{name: "the other replica stored the gap", localGap: false},
		{name: "this replica holds the gap", localGap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender := &recordingSender{}
			owner := newFakeOwnerRequester()
			runID := newTestRunID()
			owner.setAnswer(runID, ownerAnswer())
			h := newLogTestHandler(t, owner, sender)
			sendInst1Chunk(h, runID, 0, "a0 ", false)
			waitForLogAcks(t, sender, 1)
			if tc.localGap {
				st, ok := h.lookupRunState(runID)
				if !ok {
					t.Fatal("expected the run state after chunk 0")
				}
				st.mu.Lock()
				st.incomplete, st.incompleteReason = true, logReasonGatewayGap
				st.mu.Unlock()
			}

			// The other replica stored chunk 1 and its entry, with the
			// other gap value.
			const writer = "ns1/cell1/inst1"
			logOpts := blob.ObjectOptions{ObjectClass: "log", ContentType: "text/plain; charset=utf-8",
				CreatedAt: runCreatedAtFromUUIDv7(runID), Writer: writer}
			if err := h.logStore.Append(context.Background(), blob.LogKey(runID), 1, []byte("a1 "), logOpts); err != nil {
				t.Fatalf("append the other replica's part: %v", err)
			}
			appendIndexEntry(t, h.logStore, runID, LogIndexEntry{Seq: 1, Offset: 3, Len: 3, Writer: writer, Gap: !tc.localGap})

			sendInst1Chunk(h, runID, 1, "a1 ", false)
			if got := waitForLogAcks(t, sender, 2)[1]; got.Status != logAckStatusStored || got.AckSeq != 1 {
				t.Fatalf("chunk 1: expected STORED ack_seq=1, got %+v", got)
			}
			assertRunGatewayGap(t, h, runID)
			if h.runRejectedForever(runID) {
				t.Fatal("the run was abandoned on the other replica's entry")
			}

			sendInst1Chunk(h, runID, 2, "a2 ", false)
			if got := waitForLogAcks(t, sender, 3)[2]; got.Status != logAckStatusStored || got.AckSeq != 2 {
				t.Fatalf("chunk 2: expected STORED ack_seq=2, got %+v", got)
			}
			if got := gapEntries(t, h.logStore, runID); !got[2] {
				t.Fatalf("entries with gap = %v, want 2 among them", got)
			}
		})
	}
}

// TestOwedFinalizedMarkerKeepsTheGap pins the gap of an owed marker. A
// marker owed with the gap is sent again with it, and a later owe of the
// same run never drops it.
func TestOwedFinalizedMarkerKeepsTheGap(t *testing.T) {
	h, _, pub := newIdleSweepTestHandler(t, newFakeOwnerRequester(), &recordingSender{}, newTestLogStore(t))

	gapRun, plainRun := newTestRunID(), newTestRunID()
	h.oweFinalizedMarker("ns1", "cell1", gapRun, "tenant-a/build", false)
	h.oweFinalizedMarker("ns1", "cell1", gapRun, "tenant-a/build", true)
	h.oweFinalizedMarker("ns1", "cell1", gapRun, "tenant-a/build", false)
	h.oweFinalizedMarker("ns1", "cell1", plainRun, "tenant-a/build", false)
	h.resendOwedMarkers(context.Background())

	assertMarkerCarriesTheGap(t, lastFinalizedMarker(t, pub, gapRun))
	if got := lastFinalizedMarker(t, pub, plainRun); len(got) != 1 {
		t.Fatalf("marker payload = %v, want only finalized true", got)
	}
}
