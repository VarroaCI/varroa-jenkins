package mite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/nats-io/nats.go"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/recordstore/blob"
)

// gapRefusingPublisher refuses every publish of a gateway-gap mark while
// it is not allowed, as during a bus outage that spares the other
// publishes. Each other publish goes to the embedded fakePublisher.
type gapRefusingPublisher struct {
	*fakePublisher
	gateMu  sync.Mutex
	allowed bool
}

func newGapRefusingPublisher() *gapRefusingPublisher {
	return &gapRefusingPublisher{fakePublisher: &fakePublisher{}}
}

// PublishJetStream refuses the gap mark until allow runs.
func (g *gapRefusingPublisher) PublishJetStream(subject string, data []byte) (*nats.PubAck, error) {
	var env ingestEnvelope
	_ = json.Unmarshal(data, &env)
	g.gateMu.Lock()
	refuse := !g.allowed && env.Payload["incomplete_reason"] == logReasonGatewayGap
	g.gateMu.Unlock()
	if refuse {
		return nil, errors.New("publish refused")
	}
	return g.fakePublisher.PublishJetStream(subject, data)
}

// allow ends the refusal of the gap mark.
func (g *gapRefusingPublisher) allow() {
	g.gateMu.Lock()
	g.allowed = true
	g.gateMu.Unlock()
}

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
// final entry stores gap true. The gap publish carries the gap to the
// record, and a refused publish is owed, so the recorder's readers of the index must apply it to a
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

// TestTombstoneGapThatTheBusRefusesIsOwed pins the owed gap of a tombstone.
// The compare of a moved repeat marks the gap on a finished run, and the
// refused publish is owed with the finalized marker. The resend pass sends
// that marker once the bus takes the gap.
func TestTombstoneGapThatTheBusRefusesIsOwed(t *testing.T) {
	owner := newFakeOwnerRequester()
	runID := newTestRunID()
	owner.setAnswer(runID, ownerAnswer())
	sender := &recordingSender{}
	h, _, _ := newIdleSweepTestHandler(t, owner, sender, newTestLogStore(t))
	gp := newGapRefusingPublisher()
	h.publisher = gp
	storeFinalizedRun(t, h, sender, runID)

	moveOwnerToInst2(h, owner, runID)
	before := len(sender.logAcks())
	sendMovedRepeat(h, runID, "b0 ")
	waitForLogAcks(t, sender, before+1)
	waitForCompareIdle(t, h)

	assertRunGatewayGap(t, h, runID)
	if n := gatewayGapPublishes(gp.fakePublisher); n != 0 {
		t.Fatalf("gap publishes on the bus = %d, want 0 while refused", n)
	}
	if n := owedMarkerCount(h); n != 1 {
		t.Fatalf("owed markers = %d, want 1", n)
	}
	h.resendOwedMarkers(context.Background())
	if n := owedMarkerCount(h); n != 1 {
		t.Fatalf("owed markers after a refused resend = %d, want 1", n)
	}
	gp.allow()
	h.resendOwedMarkers(context.Background())
	if n := owedMarkerCount(h); n != 0 {
		t.Fatalf("owed markers after the resend = %d, want 0", n)
	}
	assertMarkerCarriesTheGap(t, lastFinalizedMarker(t, gp.fakePublisher, runID))
}

// TestRecoveredFinalEntryGapThatTheBusRefusesIsOwed pins the owed gap of a
// recovered run. Recovery publishes the finalized marker with no gap. A
// moved writer then marks a gap that the refused bus does not take, and
// the gateway owes the marker with the gap.
func TestRecoveredFinalEntryGapThatTheBusRefusesIsOwed(t *testing.T) {
	owner := newFakeOwnerRequester()
	runID := newTestRunID()
	owner.setAnswer(runID, ownerAnswer())
	store := newTestLogStore(t)
	storeLogWithNoMarker(t, owner, store, runID, true)

	owner.setAnswer(runID, ownerLookupResponse{Found: true, Cluster: "core", Namespace: "ns1", Cell: "cell1", Instance: "inst2"})
	sender := &recordingSender{}
	h, _, _ := newIdleSweepTestHandler(t, owner, sender, store)
	gp := newGapRefusingPublisher()
	h.publisher = gp
	h.OnLogChunk("cell1", "ns1", &mitev1.LogChunk{
		RunId: runID, Seq: 0, Data: []byte("b0 "), CellInstance: "inst2", JobPath: "tenant-a/build",
	})
	if got := waitForLogAcks(t, sender, 1)[0]; got.Status != logAckStatusStored || got.AckSeq != 1 {
		t.Fatalf("chunk 0: expected STORED ack_seq=1, got %+v", got)
	}
	waitForCompareIdle(t, h)

	if got := lastFinalizedMarker(t, gp.fakePublisher, runID); len(got) != 1 {
		t.Fatalf("marker payload = %v, want only finalized true: recovery found no gap", got)
	}
	if got := gapEntries(t, store, runID); len(got) != 0 {
		t.Fatalf("entries with gap = %v, want none: the gap is above no entry", got)
	}
	if n := owedMarkerCount(h); n != 1 {
		t.Fatalf("owed markers = %d, want 1", n)
	}
	gp.allow()
	h.resendOwedMarkers(context.Background())
	if n := owedMarkerCount(h); n != 0 {
		t.Fatalf("owed markers after the resend = %d, want 0", n)
	}
	assertMarkerCarriesTheGap(t, lastFinalizedMarker(t, gp.fakePublisher, runID))
}

// TestGapBeforeTheFinalEntryOwesNoMarker pins that a refused gap marked
// before the final entry owes nothing. The later entries and the finalized
// marker carry the gap.
func TestGapBeforeTheFinalEntryOwesNoMarker(t *testing.T) {
	owner := newFakeOwnerRequester()
	runID := newTestRunID()
	owner.setAnswer(runID, ownerAnswer())
	sender := &recordingSender{}
	store := newTestLogStore(t)
	h, _, _ := newIdleSweepTestHandler(t, owner, sender, store)
	gp := newGapRefusingPublisher()
	h.publisher = gp
	storeMovedRunWithAGap(t, h, owner, sender, runID, false)

	if n := owedMarkerCount(h); n != 0 {
		t.Fatalf("owed markers = %d, want 0", n)
	}
	if got := gapEntries(t, store, runID); len(got) != 1 || !got[4] {
		t.Fatalf("entries with gap = %v, want entry 4 only", got)
	}
}

// TestPublishGatewayGapOwesOnlyAfterTheFinalEntry pins which gap marks owe
// the finalized marker. Only a refused publish with a durable final entry
// owes it.
func TestPublishGatewayGapOwesOnlyAfterTheFinalEntry(t *testing.T) {
	for _, tc := range []struct {
		name         string
		down         bool
		finalDurable bool
		owed         int
	}{
		{name: "up, final durable", finalDurable: true, owed: 0},
		{name: "down, final durable", down: true, finalDurable: true, owed: 1},
		{name: "down, no final entry", down: true, finalDurable: false, owed: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := newFakeOwnerRequester()
			runID := newTestRunID()
			owner.setAnswer(runID, ownerAnswer())
			h, _, _ := newIdleSweepTestHandler(t, owner, &recordingSender{}, newTestLogStore(t))
			pub := &fakePublisher{}
			if tc.down {
				pub = downPublisher()
			}
			h.publisher = pub

			h.publishGatewayGap("ns1", "cell1", runID, "tenant-a/build", tc.finalDurable)
			if n := owedMarkerCount(h); n != tc.owed {
				t.Fatalf("owed markers = %d, want %d", n, tc.owed)
			}
			if tc.owed == 1 {
				bringPublisherUp(pub)
				h.resendOwedMarkers(context.Background())
				if n := owedMarkerCount(h); n != 0 {
					t.Fatalf("owed markers after the resend = %d, want 0", n)
				}
				assertMarkerCarriesTheGap(t, lastFinalizedMarker(t, pub, runID))
			}
		})
	}
}
