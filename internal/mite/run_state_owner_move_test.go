package mite

import (
	"context"
	"testing"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/recordstore/blob"
)

// newMovedRunHandler returns a gateway replica that serves the cells
// cell1 and cell2, and a run that cell1 owns. move gives the run to cell2,
// as a resume and its owner move signal do.
func newMovedRunHandler(t *testing.T) (h *BusHandler, runID string, move func()) {
	t.Helper()
	sender := &recordingSender{}
	owner := newFakeOwnerRequester()
	runID = newTestRunID()
	owner.setAnswer(runID, ownerLookupResponse{Found: true, Cluster: "core", Namespace: "ns1", Cell: "cell1", Instance: "inst1"})
	h = newRunStateTestHandler(t, owner, sender)
	h.buildWorkers["ns1/cell2"] = &registeredBuildWorker{token: 0, worker: &buildEventWorker{send: sender.send}}
	h.RecordCellInstance("cell2", "ns1", "inst2")
	return h, runID, func() {
		owner.setAnswer(runID, ownerLookupResponse{Found: true, Cluster: "core", Namespace: "ns1", Cell: "cell2", Instance: "inst2"})
		h.ownerCache.invalidate(runID)
	}
}

// TestOnRunStateChunk_AnOlderResumeTargetIsStored proves that the epoch
// fence of the lost cell does not hold for the cell that took the run
// over. The gateway keeps the lost cell's entry when a new stream of that
// cell supersedes the old one, because a superseded stream drops nothing.
// The target's Jenkins process can be older than the lost one.
func TestOnRunStateChunk_AnOlderResumeTargetIsStored(t *testing.T) {
	const relpath = "jobs/t/builds/1/program.dat"
	h, runID, move := newMovedRunHandler(t)

	// The lost cell stores one file and leaves one partial push.
	lost := oneChunk(runID, relpath, 40, []byte("lost"))
	lost.PusherEpoch = 200
	h.OnRunStateChunk("cell1", "ns1", lost)
	partial := oneChunk(runID, "jobs/t/builds/1/build.xml", 40, []byte("half"))
	partial.PusherEpoch, partial.Total, partial.ObjectSize = 200, 2, 8
	h.OnRunStateChunk("cell1", "ns1", partial)

	move()
	target := oneChunk(runID, relpath, 1, []byte("target"))
	target.PusherEpoch = 100
	h.OnRunStateChunk("cell2", "ns1", target)

	r, err := h.logStore.NewRangeReader(context.Background(), blob.RunStateKey(runID, 100, 1, relpath), 0, -1)
	if err != nil {
		t.Fatalf("the push of the resume target is not stored: %v", err)
	}
	_ = r.Close()
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	if e := h.stateRuns[runID]; e.name != "cell2" || e.newestEpoch != 100 {
		t.Fatalf("entry = %s at epoch %d, want the entry of the resume target", e.name, e.newestEpoch)
	}
	if h.stateTotalPendingBytes != 0 {
		t.Fatalf("pending bytes = %d, want the partial push of the lost cell refunded", h.stateTotalPendingBytes)
	}
}

// TestOnRunStateChunk_AMoveKeepsTheStoredSizes proves that the resume
// target inherits the byte count of the lost cell's files. The recorder
// still counts them, and its own cap deletes the whole stored state.
func TestOnRunStateChunk_AMoveKeepsTheStoredSizes(t *testing.T) {
	const program = "jobs/t/builds/1/program.dat"
	h, runID, move := newMovedRunHandler(t)
	h.OnRunStateChunk("cell1", "ns1", oneChunk(runID, program, 1, []byte("lost")))
	h.stateMu.Lock()
	e := h.stateRuns[runID]
	e.storedSizes[program], e.storedTotal = perRunStateMaxBytes-1, perRunStateMaxBytes-1
	h.stateMu.Unlock()
	move()

	buffer := func(relpath string, body string) runStateOutcome {
		chunk := oneChunk(runID, relpath, 1, []byte(body))
		chunk.CellInstance = "inst2"
		if decision, _ := h.checkOwner(context.Background(), "core", "ns1", "cell2", "inst2", runID); decision != ownerMatched {
			t.Fatalf("owner decision = %v, want a match for the resume target", decision)
		}
		_, outcome, _ := h.bufferRunStateChunk("ns1", "cell2", chunk)
		return outcome
	}
	if got := buffer("jobs/t/builds/1/workflow/9.xml", "new"); got.reason != stateReasonStateCap {
		t.Fatalf("outcome of a new file = %+v, want %s", got, stateReasonStateCap)
	}
	// A push of the same path replaces the lost cell's size.
	if got := buffer(program, "target"); !got.stored {
		t.Fatalf("outcome of a replaced file = %+v, want it stored", got)
	}
}

// TestOnRunStateChunk_AnOvertakenChunkKeepsTheOwnersBuffer proves that a
// chunk whose owner check a move overtook does not drop the partial push
// of the present owner. The direct call is the handler of the lost cell
// that passed checkOwner before the move and buffers after it.
func TestOnRunStateChunk_AnOvertakenChunkKeepsTheOwnersBuffer(t *testing.T) {
	const relpath = "jobs/t/builds/1/program.dat"
	h, runID, move := newMovedRunHandler(t)
	late := oneChunk(runID, relpath, 40, []byte("lost"))
	late.PusherEpoch, late.CellInstance = 200, "inst1"
	h.OnRunStateChunk("cell1", "ns1", late)
	move()

	// The target sends the first of two chunks.
	part := func(seq int64) *mitev1.RunStateChunk {
		c := oneChunk(runID, relpath, 1, []byte("half"))
		c.Seq, c.Total, c.ObjectSize = seq, 2, 8
		return c
	}
	h.OnRunStateChunk("cell2", "ns1", part(0))
	h.stateMu.Lock()
	pending := h.stateTotalPendingBytes
	h.stateMu.Unlock()

	check := func(when string) {
		t.Helper()
		e, outcome, complete := h.bufferRunStateChunk("ns1", "cell1", late)
		if e != nil || complete != nil || outcome.status != stateAckStatusBusy {
			t.Fatalf("%s: outcome = %+v, want BUSY and no entry", when, outcome)
		}
		h.stateMu.Lock()
		defer h.stateMu.Unlock()
		if h.stateTotalPendingBytes != pending || h.stateRuns[runID].name != "cell2" {
			t.Fatalf("%s: the late chunk changed the state of the present owner", when)
		}
	}
	check("the cache names the target")
	h.ownerCache.invalidate(runID)
	check("the cache names no owner")

	h.OnRunStateChunk("cell2", "ns1", part(1))
	r, err := h.logStore.NewRangeReader(context.Background(), blob.RunStateKey(runID, oneChunkEpoch, 1, relpath), 0, -1)
	if err != nil {
		t.Fatalf("the two-chunk push of the target is not stored: %v", err)
	}
	_ = r.Close()
}

// TestOnRunStateChunk_AReplacementPodKeepsTheEpochFence proves that the
// next pod of one controller keeps the entry. A late chunk of the replaced
// pod is below the fence, so it drops no buffer of the next pod, also when
// the ledger still names the replaced pod.
func TestOnRunStateChunk_AReplacementPodKeepsTheEpochFence(t *testing.T) {
	const relpath = "jobs/t/builds/1/program.dat"
	h, runID, _ := newMovedRunHandler(t)
	next := oneChunk(runID, relpath, 1, []byte("half"))
	next.PusherEpoch, next.CellInstance, next.Total, next.ObjectSize = 200, "inst1-next", 2, 8
	first, outcome, _ := h.bufferRunStateChunk("ns1", "cell1", next)
	if outcome.status != stateAckStatusStored {
		t.Fatalf("outcome = %+v, want the chunk buffered", outcome)
	}

	h.OnRunStateChunk("cell1", "ns1", oneChunk(runID, relpath, 9, []byte("late")))
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	if e := h.stateRuns[runID]; e != first || e.newestEpoch != 200 || len(e.buffers) != 1 {
		t.Fatalf("entry = %+v, want the next pod's entry and buffer unchanged", e)
	}
}
