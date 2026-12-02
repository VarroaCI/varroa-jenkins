package mite

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/recordstore/blob"
)

// Bounds, backoffs, and the writer heartbeat interval (design.md D4).
const (
	perRunPendingMaxChunks = 2000
	perRunPendingMaxBytes  = 64 * 1024 * 1024 // 64 MiB

	defaultLogPendingMaxBytes = 2147483648 // 2 GiB, VARROA_GATEWAY_LOG_PENDING_BYTES

	// logBusyPauseMS is the BUSY pause for the per-run bound and for an
	// owner lookup that failed.
	logBusyPauseMS = 1000

	// logNotReadyPauseMS is the BUSY pause for a chunk of a pod that the
	// operator has not announced yet. Each check of such a chunk reads the
	// ledger, so the pause paces those reads. The mite sends the refused
	// chunk again after the pause.
	logNotReadyPauseMS = 5000

	// The gateway-budget BUSY pause is the time the measured drain rate
	// needs to free the refused chunk's bytes, within this floor and
	// cap. A pause longer than that time leaves the drain idle while
	// every refused chunk waits, so a small budget caps the stored
	// throughput at one budget per pause.
	gatewayBudgetPauseFloor = 100 * time.Millisecond
	gatewayBudgetPauseCap   = 8000 * time.Millisecond

	// logDrainWindow is the shortest span one drain-rate sample covers.
	// A gap between two freed chunks longer than this starts a new
	// window, so idle time never lowers the measured rate.
	logDrainWindow = 250 * time.Millisecond

	// logDrainStallAfter is how long the drain may free no bytes before
	// the gateway-budget pause counts as stalled and grows toward its cap.
	logDrainStallAfter = time.Second

	logAppendBackoffFloor = 250 * time.Millisecond
	logAppendBackoffCap   = 2000 * time.Millisecond

	logHeartbeatInterval = 30 * time.Second

	defaultLogFinalizeWait = 60 * time.Second // VARROA_RECORDSTORE_LOG_FINALIZE_WAIT

	// logFinalizedPublishWait bounds the retry of a failed finalized
	// publish before the final STORED ack. The bus connection waits up to
	// 5 s for a JetStream ack, so the bound holds two such waits, or a
	// few fast failures with the append backoff. The final chunk holds
	// its bytes in the pending budget until its ack, so a longer wait lets
	// the runs that end in an outage fill the budget. A marker that is
	// still not out after this wait is owed (oweFinalizedMarker).
	logFinalizedPublishWait = 10 * time.Second

	// logOwnerRecheckAfter is how long a chunk may wait after its
	// admission before a write of it needs a fresh owner read. It stays
	// below the record store's default confirmed-gone grace (30s), so a
	// chunk admitted before its cell died is checked again before a mesh
	// takeover can hand the run to another cell.
	logOwnerRecheckAfter = 15 * time.Second
)

// LogAck status and reason tokens (design.md D3/D4).
const (
	logAckStatusStored   = "STORED"
	logAckStatusBusy     = "BUSY"
	logAckStatusRejected = "REJECTED"

	logReasonEmptyRunID       = "empty-run-id"
	logReasonForeignRun       = "foreign-run"
	logReasonFinalizeDeadline = "finalize-deadline"
	logReasonRunPendingFull   = "run-pending-full"
	logReasonGatewayBudgetFul = "gateway-budget-full"
	logReasonOwnerLookupFail  = "owner-lookup-failed"
	logReasonGatewayGap       = "gateway-gap"

	// logReasonOwnerNotReady is the BUSY reason for a chunk of a pod that
	// the operator has not announced yet (ownerNotReady).
	logReasonOwnerNotReady = "owner-not-ready"
)

// runLogState is the gateway's per-run blob-writer state: the append
// pipeline's write progress, its pending queue, and the run's
// incompleteness and finalization knowledge. One instance lives for as
// long as the run has pending or unacknowledged work. evictRunState then
// replaces it with a logRunTombstone: after the final entry is durable
// and acknowledged, or after abandonRun ends the run. The idle sweep
// (log_idle_sweep.go) drops a state whose run ended, or moved to another
// writer, without this gateway's knowledge.
type runLogState struct {
	// ns and name name the run's current writer. The call that creates
	// this state sets them, and adoptWriter moves them to each writer it
	// adopts, the first one too. abandonRun answers and publishes for
	// that writer.
	ns, name string

	// writer is the "ns/name/cell_instance" of the cell whose chunks
	// this state last appended. A chunk from another writer means the
	// run moved to another cell: the parts the old writer left above a
	// hole belong to a log the new writer does not continue.
	writer string

	// jobPath is the run's job path. The first call that creates this
	// state records it, and no call changes it after, so a reader needs
	// no lock. publishRunLogBestEffort stamps it on each best-effort
	// envelope and resolves the run's tenant from it. The ordered event
	// group resolves the tenant the same way, through CellTenantResolver.
	jobPath string

	mu          sync.Mutex
	established bool // restart recovery has run for this run
	queue       []queuedLogChunk
	queueBytes  int64
	draining    bool

	// lastDequeue is when the drain goroutine last took a chunk off
	// queue. The writer heartbeat compares it with the oldest queued
	// chunk to find a drain that makes no progress.
	lastDequeue time.Time
	// lastStallWarn is when warnStalledDrainLocked last warned for
	// this run. It bounds the warning to one per heartbeat interval.
	lastStallWarn time.Time

	// lastActivity is when this state was created, or when a chunk last
	// entered or left its queue, on h.logClock. activitySeq counts the
	// same events. The idle sweep reads the owner only for a state that
	// shows no activity for logIdleSweepAfter. It drops the state only
	// when activitySeq still holds the value that the sweep read before
	// its owner read, so a chunk that arrives during that read keeps the
	// state.
	lastActivity time.Time
	activitySeq  uint64
	// lastSwept is when the idle sweep last read the owner for this
	// state. The sweep reads the states with the oldest value first.
	lastSwept time.Time

	offset int64 // running byte count appended to logs/<run_id>

	// ackSeq is the highest sequence with no hole below it: what
	// LogAck{STORED} reports (design.md D4). -1 = nothing durable yet.
	// pendingEntries holds the full index entry for a sequence whose log
	// bytes are already durable but whose position in the readable
	// object is not yet known, because the hole below it is still open.
	// C1's range reader concatenates parts in ascending sequence order
	// and stops at the first missing one, so an index entry's offset is
	// only ever correct once every lower sequence is durable too. The
	// entry's Offset field is left unset while it sits here; a later
	// chunk that fills the hole computes it and writes the entry, in
	// sequence order, for as much of pendingEntries as has become
	// contiguous.
	ackSeq         int64
	pendingEntries map[int64]LogIndexEntry

	// adoptedThrough is the ackSeq at the moment the current writer was
	// adopted from another writer, or -1 when it never was. A part at or
	// below it can hold the old writer's bytes, so a chunk of the current
	// writer at or below it is checked against the stored part.
	adoptedThrough int64

	// pendingData holds the raw console bytes for a sequence whose log
	// part is durable but whose index entry has not yet flushed. It
	// mirrors pendingEntries and clears with it. flushContiguousLogIndex
	// reads a sequence's bytes from here at the moment its index entry
	// becomes durable, to publish the live-tail relay message for it.
	pendingData map[int64][]byte

	incomplete       bool
	incompleteReason string

	finalDurable    bool // the logindex 'final' entry is durable
	rejectedForever bool // the finalize deadline passed

	terminal   bool
	deadlineAt time.Time

	// ownerReadTerminal is true when ownerRecheck set the terminal mark
	// from a ledger answer, and no COMPLETED event or chunk of this
	// gateway set it first. Another gateway replica can then hold the
	// writer's stream and finish the log. abandonRun therefore records no
	// incompleteness and publishes no run.log envelope for such a run. A
	// later COMPLETED event of the owner, or a later chunk of the terminal
	// run, clears it, because this replica then holds the writer's stream
	// (markRunTerminalFrom).
	ownerReadTerminal bool

	// chunkQueued is true once a chunk entered the queue. A COMPLETED event
	// can create the state on a replica that the writer's chunks never
	// reached, because the stream moved after the last chunk. Such a state
	// holds no fact about the stored log, so abandonRun ends it quietly, as
	// it ends a mark from an owner read. A chunk answered BUSY or REJECTED
	// never entered the queue, so it does not set the flag.
	chunkQueued bool

	// evicted is true once evictRunState dropped this state from
	// h.logRuns. A goroutine that still holds the state starts no
	// heartbeat and sets no deadline on it.
	evicted bool

	// deadlineTimer is the timer markRunTerminal schedules for a deadline
	// in the future. evictRunState stops it.
	deadlineTimer *time.Timer

	heartbeatCancel context.CancelFunc

	// appendCtx ends at the run's finalize deadline, once one is known:
	// markRunTerminal schedules appendCancel to fire at deadlineAt. Every
	// Store.Append call for this run carries appendCtx, so a call already
	// blocked when the deadline is set still unblocks at that moment
	// (design.md D4: "The heartbeat and the retry both end at that
	// deadline"). Before a deadline is known, it never fires.
	appendCtx    context.Context
	appendCancel context.CancelFunc
}

// queuedLogChunk is one admitted chunk and the controller that sent it.
// The drain goroutine answers each chunk to its own sender, because a
// run that moves to another cell can hold chunks of two cells in one
// queue.
type queuedLogChunk struct {
	chunk    *mitev1.LogChunk
	ns, name string
	admitted time.Time
}

// hasHeartbeatWorkLocked reports whether the run still holds pending or
// unacknowledged work, the condition that keeps the writer heartbeat
// running (design.md D4). Caller must hold st.mu.
func (st *runLogState) hasHeartbeatWorkLocked() bool {
	return len(st.queue) > 0 || (!st.finalDurable && !st.rejectedForever)
}

// gatewayGapLocked reports whether the run is marked gateway-gap. Each
// index entry that the run flushes while it holds the mark carries gap
// true. The caller must hold st.mu.
func (st *runLogState) gatewayGapLocked() bool {
	return st.incomplete && st.incompleteReason == logReasonGatewayGap
}

// SetLogStore wires the blob store the log writer appends to, the
// gateway-wide pending-bytes budget, the finalize-wait duration the
// writer heartbeat and the abandon deadline both read, and the run-owner
// cache's bound. Called once from cmd/gateway/main.go when the record
// store is enabled; a nil store (the default) makes OnLogChunk a no-op.
//
// It must run once, before the gateway serves. Every stream read loop,
// every drain, and the idle sweep read these fields with no lock, so a
// second call would race all of them. A second call therefore panics.
// The idle sweep that the first call starts sets logSweepStop, which
// marks the first call.
func (h *BusHandler) SetLogStore(store blob.Store, pendingMaxBytes int64, finalizeWait time.Duration, ownerCacheSize int) {
	if h.logSweepStop != nil {
		panic("mite: SetLogStore called a second time")
	}
	h.logStore = store
	if pendingMaxBytes <= 0 {
		pendingMaxBytes = defaultLogPendingMaxBytes
	}
	h.logPendingMaxBytes = pendingMaxBytes
	if finalizeWait <= 0 {
		finalizeWait = defaultLogFinalizeWait
	}
	h.logFinalizeWait = finalizeWait
	h.ownerCache = newOwnerCache(ownerCacheSize)
	h.startLogIdleSweep(logIdleSweepInterval)
}

// logClock returns the time on the log writer's clock: h.logNow when a
// test set it, and time.Now otherwise.
func (h *BusHandler) logClock() time.Time {
	if h.logNow != nil {
		return h.logNow()
	}
	return time.Now()
}

// currentSender returns the send function of the controller's current
// connection, or nil when none is connected. OnLogChunk carries no
// Sender of its own (D4's literal signature), so the log writer looks up
// the same per-connection sender the build-event worker holds.
func (h *BusHandler) currentSender(ns, name string) Sender {
	h.buildMu.Lock()
	defer h.buildMu.Unlock()
	rw, ok := h.buildWorkers[ns+"/"+name]
	if !ok {
		return nil
	}
	return rw.worker.send
}

// sendLogAck sends one OperatorMessage.log_ack to the controller's
// current connection. It is a no-op when no connection is current: the
// mite already retains the chunk and will re-send after it reconnects.
func (h *BusHandler) sendLogAck(ns, name, runID string, ackSeq int64, status, reason string, pauseMS int) {
	send := h.currentSender(ns, name)
	if send == nil {
		return
	}
	msg := &mitev1.OperatorMessage{
		Message: &mitev1.OperatorMessage_LogAck{LogAck: &mitev1.LogAck{
			RunId: runID, AckSeq: ackSeq, Status: status, Reason: reason, PauseMs: pauseMS,
		}},
	}
	if err := send(msg); err != nil {
		h.log().Error("send log ack failed", "controller", ns+"/"+name, "run_id", runID, "status", status, "error", err)
	}
}

// lookupRunState returns the run's state, or ok false when no call has
// created it or evictRunState dropped it. It never creates a state.
func (h *BusHandler) lookupRunState(runID string) (*runLogState, bool) {
	h.logMu.Lock()
	defer h.logMu.Unlock()
	st, ok := h.logRuns[runID]
	return st, ok
}

// getOrCreateRunState returns the run's state, creating it on first
// touch. The first call records ns, name, and jobPath. markRunTerminalFrom
// calls it only after an owner read admits the sender: for a chunk of a
// terminal run, and for ownerRecheck. A refused sender therefore never
// creates the state. A COMPLETED event uses runStateForCompletion.
//
// It returns nil when the run has a tombstone. A new state for a
// finished run would open its log again, and the tombstone already
// answers each later chunk.
func (h *BusHandler) getOrCreateRunState(runID, ns, name, jobPath string) *runLogState {
	h.logMu.Lock()
	defer h.logMu.Unlock()
	if st, ok := h.logRuns[runID]; ok {
		return st
	}
	if _, ok := h.tombstonesLocked().get(runID, time.Now()); ok {
		return nil
	}
	return h.newRunStateLocked(runID, ns, name, jobPath)
}

// runStateForCompletion is getOrCreateRunState for the owner's COMPLETED
// event. It creates a state only while deadline is ahead. late is true
// when the run has no state and no tombstone and the deadline passed, so
// the call created nothing. The deadline check and the creation share one
// h.logMu section, so a chunk or an eviction cannot change the run between
// them.
func (h *BusHandler) runStateForCompletion(runID, ns, name, jobPath string, deadline time.Time) (st *runLogState, late bool) {
	h.logMu.Lock()
	defer h.logMu.Unlock()
	if st, ok := h.logRuns[runID]; ok {
		return st, false
	}
	now := time.Now()
	if _, ok := h.tombstonesLocked().get(runID, now); ok {
		return nil, false
	}
	if !now.Before(deadline) {
		return nil, true
	}
	return h.newRunStateLocked(runID, ns, name, jobPath), false
}

// newRunStateLocked creates and stores the state of a run that has
// neither a state nor a tombstone. The caller must hold h.logMu.
func (h *BusHandler) newRunStateLocked(runID, ns, name, jobPath string) *runLogState {
	if h.logRuns == nil {
		h.logRuns = make(map[string]*runLogState)
	}
	appendCtx, appendCancel := context.WithCancel(context.Background())
	st := &runLogState{
		ns: ns, name: name, jobPath: jobPath, ackSeq: -1, adoptedThrough: -1,
		appendCtx: appendCtx, appendCancel: appendCancel, lastActivity: h.logClock(),
	}
	h.logRuns[runID] = st
	return st
}

// runFinalizeWait returns the configured finalize-wait duration, or the
// default when the log writer was never wired (SetLogStore not called).
func (h *BusHandler) runFinalizeWait() time.Duration {
	if h.logFinalizeWait <= 0 {
		return defaultLogFinalizeWait
	}
	return h.logFinalizeWait
}

// OnLogChunk implements StreamHandler for a console-log chunk a mite
// forwards. It checks run ownership, applies the per-run and
// gateway-wide pending bounds, and hands an admitted chunk to the run's
// append pipeline. It never writes on this call: the pipeline's drain
// goroutine owns every blob-store call, so a slow store never stalls the
// CommandStream read loop.
func (h *BusHandler) OnLogChunk(name, ns string, chunk *mitev1.LogChunk) {
	if h.logStore == nil {
		return
	}
	ctx := context.Background()

	if chunk.RunId == "" {
		h.metrics.logChunksRejected.Add(ctx, 1)
		h.log().Warn("dropping log chunk with empty run_id", "controller", ns+"/"+name)
		h.sendLogAck(ns, name, "", 0, logAckStatusRejected, logReasonEmptyRunID, 0)
		return
	}

	// A run past its finalize deadline rejects each chunk before the
	// owner lookup. This check reads the state or the tombstone and never
	// creates either.
	//
	// The refusal publishes no run.log. A loud end already published its
	// reason once. A quiet end holds no fact about the stored log: the
	// chunk can repeat a part that another replica stored in a finished
	// log, and the recorder keeps an incomplete mark over finalized true.
	// The recorder's finalizeStaleLogs reads the stored index and marks a
	// short log of a quiet end.
	if h.runRejectedForever(chunk.RunId) {
		h.sendLogAck(ns, name, chunk.RunId, chunk.Seq, logAckStatusRejected, logReasonFinalizeDeadline, 0)
		return
	}

	decision, tuple := h.checkOwner(ctx, h.cluster, ns, name, chunk.CellInstance, chunk.RunId)
	switch decision {
	case ownerForeign:
		h.metrics.logChunksRejected.Add(ctx, 1)
		h.sendLogAck(ns, name, chunk.RunId, chunk.Seq, logAckStatusRejected, logReasonForeignRun, 0)
		return
	case ownerUnknown:
		h.answerBusy(ns, name, chunk, logReasonOwnerLookupFail, logBusyPauseMS)
		return
	case ownerNotReady:
		h.answerBusy(ns, name, chunk, logReasonOwnerNotReady, logNotReadyPauseMS)
		return
	}

	if tuple.status != "" && isTerminalRunStatus(tuple.status) && tuple.anchorUnixMs > 0 {
		anchor := time.UnixMilli(tuple.anchorUnixMs)
		// A run past its deadline, with no state and no tombstone, gets
		// the release that a restarted gateway gives. The gateway creates
		// nothing for it. A new state could only abandon the run at once,
		// and its incomplete marker could claim a loss that the stored log
		// does not have. A short log still gets its marker: no envelope
		// set finalized true for it, so the recorder's finalizeStaleLogs
		// sweep marks it incomplete with not-finalized.
		if !time.Now().Before(anchor.Add(h.runFinalizeWait())) && !h.hasRunLogRecord(chunk.RunId) {
			h.sendLogAck(ns, name, chunk.RunId, chunk.Seq, logAckStatusRejected, logReasonFinalizeDeadline, 0)
			return
		}
		h.markRunTerminal(ns, name, chunk.RunId, chunk.JobPath, anchor)
	}

	h.enqueueLogChunk(ns, name, chunk)
}

// enqueueLogChunk queues an admitted chunk on its run's append pipeline.
// The caller has admitted the sender through checkOwner. Only such a
// sender creates the run state, and the first creator sets the writer and
// the job path that each best-effort envelope carries.
//
// One critical section (h.logMu outermost, then st.mu) holds the state
// lookup, the tombstone answer, and the rejectedForever check. The same
// section holds the per-run bound, the gateway-wide budget, and the
// enqueue that spends them. Two concurrent chunks can therefore never
// both pass a check that only one slot remains for. This section also
// sees an abandon or an eviction that lands after the earlier checks in
// OnLogChunk. No chunk therefore enters the queue of a run that
// abandonRun already cleared.
//
// A state that this call creates holds nothing until its chunk enters
// the queue. A BUSY answer therefore drops that state again, so a mite
// that never sends the chunk again leaves no state behind.
func (h *BusHandler) enqueueLogChunk(ns, name string, chunk *mitev1.LogChunk) {
	size := int64(len(chunk.Data))

	h.logMu.Lock()
	st := h.logRuns[chunk.RunId]
	created := false
	if st == nil {
		if t, ok := h.tombstonesLocked().get(chunk.RunId, time.Now()); ok {
			ans := h.answerFromTombstoneLocked(chunk.RunId, ns, name, chunk, t)
			h.logMu.Unlock()
			h.sendFinishedRunAnswer(ns, name, chunk, ans)
			return
		}
		st = h.newRunStateLocked(chunk.RunId, ns, name, chunk.JobPath)
		created = true
	}
	st.mu.Lock()
	if st.rejectedForever {
		st.mu.Unlock()
		h.logMu.Unlock()
		h.sendLogAck(ns, name, chunk.RunId, chunk.Seq, logAckStatusRejected, logReasonFinalizeDeadline, 0)
		return
	}
	overRun := len(st.queue)+1 > perRunPendingMaxChunks || st.queueBytes+size > perRunPendingMaxBytes
	overBudget := h.logTotalPendingBytes+size > h.logPendingMaxBytesOrDefault()
	if overBudget {
		if h.logBudgetCrossedAt.IsZero() {
			h.logBudgetCrossedAt = time.Now()
		}
	} else {
		h.logBudgetCrossedAt = time.Time{}
	}

	if overRun || overBudget {
		h.warnStalledDrainLocked(chunk.RunId, st, time.Now())
		pauseMS := logBusyPauseMS
		reason := logReasonRunPendingFull
		if !overRun {
			pauseMS = h.gatewayBudgetPauseMSLocked(time.Now(), h.logTotalPendingBytes+size-h.logPendingMaxBytesOrDefault())
			reason = logReasonGatewayBudgetFul
		}
		var dropCancel context.CancelFunc
		if created {
			delete(h.logRuns, chunk.RunId)
			st.evicted = true
			dropCancel = st.appendCancel
		}
		st.mu.Unlock()
		h.logMu.Unlock()
		if dropCancel != nil {
			dropCancel()
		}
		h.answerBusy(ns, name, chunk, reason, pauseMS)
		return
	}

	st.queue = append(st.queue, queuedLogChunk{chunk: chunk, ns: ns, name: name, admitted: time.Now()})
	st.chunkQueued = true
	st.queueBytes += size
	st.lastActivity = h.logClock()
	st.activitySeq++
	draining := st.draining
	st.draining = true
	h.logTotalPendingBytes += size
	st.mu.Unlock()
	h.logMu.Unlock()

	if !draining {
		go h.drainRun(st.appendCtx, chunk.RunId, st)
	}
}

// logPendingMaxBytesOrDefault returns the configured gateway-wide budget,
// or the default when the log writer was never wired.
func (h *BusHandler) logPendingMaxBytesOrDefault() int64 {
	if h.logPendingMaxBytes <= 0 {
		return defaultLogPendingMaxBytes
	}
	return h.logPendingMaxBytes
}

// answerBusy answers BUSY for one refused chunk and counts it by reason.
func (h *BusHandler) answerBusy(ns, name string, chunk *mitev1.LogChunk, reason string, pauseMS int) {
	h.metrics.logChunksBusy.Add(context.Background(), 1, metric.WithAttributes(attribute.String("reason", reason)))
	h.log().Debug("log chunk busy", "run_id", chunk.RunId, "controller", ns+"/"+name,
		"seq", chunk.Seq, "reason", reason, "pause_ms", pauseMS)
	h.sendLogAck(ns, name, chunk.RunId, chunk.Seq, logAckStatusBusy, reason, pauseMS)
}

// logDrainMeter measures the bytes the drain goroutines free per
// second, across every run. Caller must hold h.logMu for every method.
type logDrainMeter struct {
	windowStart time.Time
	windowBytes int64
	rate        float64 // bytes per second; 0 until one window completes
	lastFreed   time.Time
}

// freed records n bytes that a drain goroutine released at now.
func (m *logDrainMeter) freed(now time.Time, n int64) {
	if m.windowStart.IsZero() || now.Sub(m.lastFreed) > logDrainWindow {
		m.windowStart = now
		m.windowBytes = 0
	}
	m.windowBytes += n
	m.lastFreed = now
	age := now.Sub(m.windowStart)
	if age < logDrainWindow {
		return
	}
	sample := float64(m.windowBytes) / age.Seconds()
	if m.rate == 0 {
		m.rate = sample
	} else {
		m.rate = (m.rate + sample) / 2
	}
	m.windowStart = now
	m.windowBytes = 0
}

// gatewayBudgetPauseMSLocked computes the BUSY pause_ms for the
// gateway-wide budget. need is how many bytes the drain must free
// before the refused chunk fits. While the drain makes progress, the
// pause is the time the measured rate needs to free need. While it
// makes no progress, the pause grows from the floor by the time it has
// stalled. The result carries up to 20% jitter, within floor and cap,
// so refused runs do not all re-send at one moment. Caller must hold
// h.logMu.
func (h *BusHandler) gatewayBudgetPauseMSLocked(now time.Time, need int64) int {
	m := &h.logDrain
	var d time.Duration
	if !m.lastFreed.IsZero() && now.Sub(m.lastFreed) < logDrainStallAfter {
		if m.rate > 0 && need > 0 {
			d = time.Duration(float64(need) / m.rate * float64(time.Second))
		}
	} else {
		stallStart := m.lastFreed
		if h.logBudgetCrossedAt.After(stallStart) {
			stallStart = h.logBudgetCrossedAt
		}
		d = gatewayBudgetPauseFloor + now.Sub(stallStart)
	}
	d = clampBudgetPause(d)
	if spread := int64(d) / 5; spread > 0 {
		d += time.Duration(rand.Int63n(2*spread+1) - spread)
	}
	return int(clampBudgetPause(d) / time.Millisecond)
}

// clampBudgetPause bounds d to the gateway-budget pause floor and cap.
func clampBudgetPause(d time.Duration) time.Duration {
	if d < gatewayBudgetPauseFloor {
		return gatewayBudgetPauseFloor
	}
	if d > gatewayBudgetPauseCap {
		return gatewayBudgetPauseCap
	}
	return d
}

// isTerminalRunStatus reports whether status is one of the record
// store's terminal run statuses. The literal values mirror
// internal/recordstore.StatusCompleted and StatusDuplicate; the gateway
// takes no dependency on that package for two string constants.
func isTerminalRunStatus(status string) bool {
	return status == "COMPLETED" || status == "DUPLICATE"
}

// markRunTerminal records that runID's status is terminal as of anchor,
// schedules appendCtx to end at the resulting deadline, and starts the
// writer heartbeat while the run still holds pending or unacknowledged
// work. The first anchor observed wins: a later call for the same run
// changes nothing.
//
// The heartbeat starts before the deadline is scheduled, never after: an
// anchor already past its deadline resolves inline below, through
// runDeadlineFired, which can abandon the run and cancel the heartbeat in
// the same call. Starting the heartbeat first means that cancellation
// always finds one to stop, instead of racing a later, unconditional
// start into overwriting an abandoned run's cleared state.
//
// A run with a tombstone is finished, so the call changes nothing. The
// state can also be evicted after the lookup: the call then sets no
// deadline on it. It answers true only when this call set the mark.
//
// A chunk of a terminal run calls it, and the owner's COMPLETED event
// calls markCompletionTerminal. Both reach this replica on the writer's
// stream, so a mark that an owner read set earlier stops being quiet.
func (h *BusHandler) markRunTerminal(ns, name, runID, jobPath string, anchor time.Time) bool {
	return h.markRunTerminalFrom(ns, name, runID, jobPath, anchor, false)
}

// markCompletionTerminal is markRunTerminal for the owner's COMPLETED
// event. It answers true when the run is past its deadline with no state
// and no tombstone, so the call created nothing and set no mark.
//
// Such a run gets the answer that the chunk path gives it. Another replica
// can hold the writer's stream and finish the log. A new state would hold
// no chunk and could only end at once. The run.log envelope of the event
// still carries finalized false, so the recorder's finalizeStaleLogs sweep
// marks a short log not-finalized.
//
// The deadline is anchor plus the finalize wait, the same deadline that a
// new state gets. An anchor far in the past therefore counts as late. An
// anchor in the future keeps the deadline ahead, and the state waits for
// it.
func (h *BusHandler) markCompletionTerminal(ns, name, runID, jobPath string, anchor time.Time) bool {
	st, late := h.runStateForCompletion(runID, ns, name, jobPath, anchor.Add(h.runFinalizeWait()))
	h.markStateTerminal(ns, name, runID, st, anchor, false)
	return late
}

// markRunTerminalFrom is markRunTerminal with the source of the mark.
// ownerRead is true only for ownerRecheck. A mark that it sets is quiet
// (runLogState.ownerReadTerminal), and it never makes an existing mark
// quiet. A call with ownerRead false clears the quiet flag of an
// existing mark. The flag changes in the same critical section as the
// mark, so a COMPLETED event that races the owner read never leaves a
// stale flag.
func (h *BusHandler) markRunTerminalFrom(ns, name, runID, jobPath string, anchor time.Time, ownerRead bool) bool {
	return h.markStateTerminal(ns, name, runID, h.getOrCreateRunState(runID, ns, name, jobPath), anchor, ownerRead)
}

// markStateTerminal sets the terminal mark on st, the state that the
// caller looked up for runID. A nil st changes nothing.
func (h *BusHandler) markStateTerminal(ns, name, runID string, st *runLogState, anchor time.Time, ownerRead bool) bool {
	if st == nil {
		return false
	}
	st.mu.Lock()
	if st.evicted {
		st.mu.Unlock()
		return false
	}
	if st.terminal {
		if !ownerRead {
			st.ownerReadTerminal = false
		}
		st.mu.Unlock()
		return false
	}
	st.terminal = true
	st.ownerReadTerminal = ownerRead
	st.deadlineAt = anchor.Add(h.runFinalizeWait())
	if st.rejectedForever {
		// abandonRun ended the run before this mark, and the state kept
		// the rejection. The run needs no heartbeat and no deadline, so a
		// tombstone takes the state's place from now on.
		st.mu.Unlock()
		h.evictRunState(runID, st)
		return true
	}
	deadline := st.deadlineAt
	cancel := st.appendCancel
	st.mu.Unlock()

	h.startHeartbeat(ns, name, runID, st)

	if cancel != nil {
		if d := time.Until(deadline); d <= 0 {
			h.runDeadlineFired(runID, st, cancel)
		} else {
			timer := time.AfterFunc(d, func() { h.runDeadlineFired(runID, st, cancel) })
			st.mu.Lock()
			evicted := st.evicted
			if !evicted {
				st.deadlineTimer = timer
			}
			st.mu.Unlock()
			if evicted {
				timer.Stop()
			}
		}
	}
	return true
}

// runDeadlineFired runs once the run's finalize deadline is due: inline
// from markRunTerminal when the anchor already put the deadline in the
// past, or from the timer markRunTerminal schedules otherwise. It cancels
// appendCtx, which unblocks any append or retry already in flight
// (design.md D4, "The heartbeat and the retry both end at that
// deadline"), and abandons the run directly when no drain goroutine is
// running for it.
//
// A running drain goroutine reaches the same deadline on its own next
// store call and abandons the run itself
// (drainRun -> appendChunk -> appendAbandon); calling abandonRun here
// too would race that goroutine's queue mutation, so this path defers to
// it. The gap this call closes is the run that goes idle with a pending
// entry or an open hole and never gets another chunk: nothing else would
// ever call abandonRun for it, so the heartbeat would run forever and the
// stranded sequence would never be released or reported.
func (h *BusHandler) runDeadlineFired(runID string, st *runLogState, cancel context.CancelFunc) {
	if cancel != nil {
		cancel()
	}

	st.mu.Lock()
	idle := !st.draining
	needsAbandon := !st.rejectedForever && (len(st.pendingEntries) > 0 || !st.finalDurable)
	st.mu.Unlock()

	if idle && needsAbandon {
		h.abandonRun(runID, st)
	}
}

// startHeartbeat starts the writer-heartbeat goroutine for a run, unless
// one is already running or the state is evicted.
func (h *BusHandler) startHeartbeat(ns, name, runID string, st *runLogState) {
	st.mu.Lock()
	if st.heartbeatCancel != nil || st.evicted {
		st.mu.Unlock()
		return
	}
	hbCtx, cancel := context.WithCancel(context.Background())
	st.heartbeatCancel = cancel
	st.mu.Unlock()
	go h.runHeartbeat(hbCtx, ns, name, runID, st)
}

// runHeartbeat publishes run.log every 30 seconds with
// writer_heartbeat_unix_ms while the run holds pending or unacknowledged
// work, and stops itself once no such work remains.
func (h *BusHandler) runHeartbeat(ctx context.Context, ns, name, runID string, st *runLogState) {
	ticker := time.NewTicker(logHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		st.mu.Lock()
		hasWork := st.hasHeartbeatWorkLocked()
		h.warnStalledDrainLocked(runID, st, time.Now())
		st.mu.Unlock()
		if !hasWork {
			st.mu.Lock()
			st.heartbeatCancel = nil
			st.mu.Unlock()
			return
		}
		h.publishRunLogBestEffort(ns, name, runID, st.jobPath, map[string]interface{}{
			"writer_heartbeat_unix_ms": time.Now().UnixMilli(),
		})
	}
}

// warnStalledDrainLocked logs a warning when the run holds queued chunks
// and no chunk has left the queue for one heartbeat interval: the drain
// goroutine is gone, or it is blocked. Either holds the queued bytes
// against the gateway-wide budget. The writer heartbeat calls it for a
// terminal run, and a BUSY refusal calls it for a live run, so it warns
// at most once per heartbeat interval. Caller must hold st.mu.
func (h *BusHandler) warnStalledDrainLocked(runID string, st *runLogState, now time.Time) {
	if len(st.queue) == 0 {
		return
	}
	since := st.queue[0].admitted
	if st.lastDequeue.After(since) {
		since = st.lastDequeue
	}
	if now.Sub(since) < logHeartbeatInterval || now.Sub(st.lastStallWarn) < logHeartbeatInterval {
		return
	}
	st.lastStallWarn = now
	h.log().Warn("log run drain made no progress", "run_id", runID,
		"queued", len(st.queue), "queued_bytes", st.queueBytes, "draining", st.draining,
		"ack_seq", st.ackSeq, "stalled_for", now.Sub(since).Round(time.Second))
}

// publishRunLogBestEffort publishes one run.log envelope with a single
// attempt: a failure is logged and never retried here. The 30-second
// heartbeat cadence, and the recorder's own finalize sweep, are the
// backstops for a lost publish — the sweep marks a stalled run
// not-finalized rather than leaving it unmarked forever. It answers false
// only when the publish failed, so publishFinalized can send it again.
//
// The envelope carries the run's job path and the tenant that the
// ordered event group resolves through CellTenantResolver. The recorder
// writes the run row from the intent, but it copies both envelope fields
// into the live run notification. The BFF keys its stream on that tenant.
// It drops a notification with an empty job path. Without the job path,
// an open build page misses each finalized and incomplete change.
func (h *BusHandler) publishRunLogBestEffort(ns, name, runID, jobPath string, payload map[string]interface{}) bool {
	if h.publisher == nil {
		return true
	}
	tenant, _ := h.resolver().ResolveJobTenant(h.cluster, ns, name, jobPath)
	if tenant == "" {
		tenant = ns + "/" + name
	}
	env := ingestEnvelope{
		SchemaVersion: 1,
		Kind:          kindRunLog,
		RunID:         runID,
		Cluster:       h.cluster,
		Namespace:     ns,
		Cell:          name,
		CellInstance:  h.lookupCellInstance(ns, name),
		Tenant:        tenant,
		JobPath:       jobPath,
		OccurredAt:    time.Now().UTC(),
		Payload:       payload,
	}
	data, err := json.Marshal(env)
	if err != nil {
		h.log().Error("marshal run.log envelope failed", "run_id", runID, "error", err)
		return true
	}
	subject := bus.BuildSubject(h.cluster, ns, name)
	if _, err := h.publisher.PublishJetStream(subject, data); err != nil {
		h.log().Warn("run.log publish failed", "run_id", runID, "error", err)
		return false
	}
	return true
}

// finalizedMarker answers the payload of the finalized marker. gap is
// true when the run holds the gateway-gap mark that its final index
// entry stores. The marker then also carries incomplete true with that
// reason, so the gap gets the retry and the resend of the marker.
func finalizedMarker(gap bool) map[string]interface{} {
	p := map[string]interface{}{"finalized": true}
	if gap {
		p["incomplete"] = true
		p["incomplete_reason"] = logReasonGatewayGap
	}
	return p
}

// publishFinalized publishes the run.log envelope that sets finalized
// true, and the gap mark when gap is true (finalizedMarker). A failed
// publish is sent again with the append backoff until it succeeds, ctx
// ends, Close runs, or finalizedPublishWait passes. It answers whether
// the marker went out. The recorder's merge never lowers a stored
// finalized true and keeps a stored gateway-gap, so a repeat of the
// marker changes nothing.
func (h *BusHandler) publishFinalized(ctx context.Context, ns, name, runID, jobPath string, gap bool) bool {
	ctx, cancel := context.WithTimeout(ctx, h.finalizedPublishWait())
	defer cancel()
	delay := logAppendBackoffFloor
	for !h.publishRunLogBestEffort(ns, name, runID, jobPath, finalizedMarker(gap)) {
		select {
		case <-ctx.Done():
			h.log().Warn("run.log publish of the finalized marker failed, the retry ended", "run_id", runID, "error", ctx.Err())
			return false
		case <-h.logStop:
			h.log().Warn("run.log publish of the finalized marker failed, the gateway stops", "run_id", runID)
			return false
		case <-time.After(jitteredDelay(delay)):
		}
		if delay *= 2; delay > logAppendBackoffCap {
			delay = logAppendBackoffCap
		}
	}
	return true
}

// finalizedPublishWait returns how long publishFinalized retries: the
// test override, else logFinalizedPublishWait, but never longer than the
// finalize wait.
func (h *BusHandler) finalizedPublishWait() time.Duration {
	if h.logMarkerWait > 0 {
		return h.logMarkerWait
	}
	if w := h.runFinalizeWait(); w < logFinalizedPublishWait {
		return w
	}
	return logFinalizedPublishWait
}

// finalizedBeforeAck publishes the finalized marker before the drain
// acknowledges its chunk. A marker that does not go out is owed
// (oweFinalizedMarker), and the ack still goes out, so a bus outage never
// holds the chunk in the pending budget past finalizedPublishWait. It
// answers false only when Close ran first. The caller then sends no ack:
// the mite keeps the chunk and sends it again to the next gateway, whose
// restart recovery publishes the marker. gap is the run's gateway-gap
// mark (finalizedMarker).
func (h *BusHandler) finalizedBeforeAck(ctx context.Context, ns, name, runID, jobPath string, gap bool) bool {
	if h.publishFinalized(ctx, ns, name, runID, jobPath, gap) {
		return true
	}
	if h.logStopping() {
		return false
	}
	h.oweFinalizedMarker(ns, name, runID, jobPath, gap)
	return true
}

// runGatewayGap reports whether st holds the gateway-gap mark.
func runGatewayGap(st *runLogState) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.gatewayGapLocked()
}

// runIncompleteness returns the gateway's own incompleteness knowledge
// for runID: set on a rejected chunk and on a sequence gap. It reads the
// run's tombstone when the state is gone.
func (h *BusHandler) runIncompleteness(runID string) (bool, string) {
	h.logMu.Lock()
	st, ok := h.logRuns[runID]
	if !ok {
		t, found := h.tombstonesLocked().get(runID, time.Now())
		h.logMu.Unlock()
		if !found || !t.incomplete {
			return false, ""
		}
		return true, t.incompleteReason
	}
	h.logMu.Unlock()
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.incomplete, st.incompleteReason
}

// runFinalized reports whether the gateway has durably written the
// logindex 'final' entry for runID. It reads the run's tombstone when
// the state is gone.
func (h *BusHandler) runFinalized(runID string) bool {
	h.logMu.Lock()
	st, ok := h.logRuns[runID]
	if !ok {
		t, found := h.tombstonesLocked().get(runID, time.Now())
		h.logMu.Unlock()
		return found && t.finalDurable
	}
	h.logMu.Unlock()
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.finalDurable
}

// deadlinePassed reports whether st's finalize deadline is set and has
// already passed.
func deadlinePassed(st *runLogState) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.terminal && !st.deadlineAt.IsZero() && time.Now().After(st.deadlineAt)
}

// appendOutcome is what appendChunk resolved to.
type appendOutcome int

const (
	appendDone appendOutcome = iota
	// appendAbandon means the run cannot continue: the finalize
	// deadline passed, or the index holds a conflicting entry. The
	// caller abandons the run.
	appendAbandon
	// appendRefused means a fresh owner read found that the chunk's
	// sender no longer owns the run. The caller refuses the chunk and
	// leaves the run open for its owner.
	appendRefused
)

// writeResult is what retryWrite resolved to.
type writeResult int

const (
	writeDone writeResult = iota
	// writeDeadline means the finalize deadline ended the retry, or the
	// store can never take the write. The caller abandons the run.
	writeDeadline
	// writeConflict means the store holds different bytes at the
	// sequence. A retry of the same bytes can never succeed.
	writeConflict
	// writeRefused means a fresh owner read found that the chunk's
	// sender no longer owns the run.
	writeRefused
)

// drainRun is the run's single append-pipeline goroutine: one append in
// flight per run, chunks processed strictly in queue order. It exits
// once the queue empties, and restarts (from OnLogChunk) on the next
// arrival. A run whose final entry is durable, with nothing pending,
// then gives its state up to evictRunState: the final chunk's STORED ack
// already went out inside appendChunk.
func (h *BusHandler) drainRun(ctx context.Context, runID string, st *runLogState) {
	for {
		st.mu.Lock()
		if len(st.queue) == 0 {
			st.draining = false
			finished := st.finishedLocked()
			st.mu.Unlock()
			if finished {
				h.evictRunState(runID, st)
			}
			return
		}
		item := st.queue[0]
		st.mu.Unlock()

		if h.appendChunk(ctx, runID, item.ns, item.name, st, item.chunk, item.admitted) == appendAbandon {
			h.abandonRun(runID, st)
			return
		}

		size := int64(len(item.chunk.Data))
		st.mu.Lock()
		if st.rejectedForever {
			// runDeadlineFired's idle path ran abandonRun concurrently,
			// between this chunk's successful append and this dequeue:
			// it already cleared st.queue and charged its bytes back.
			// Nothing is left here to dequeue or charge again.
			st.mu.Unlock()
			return
		}
		now := time.Now()
		// The backing array outlives the slice head, so the slot is
		// cleared before the slice moves past it. Otherwise the array
		// keeps the dequeued chunk and its bytes alive.
		st.queue[0] = queuedLogChunk{}
		st.queue = st.queue[1:]
		st.queueBytes -= size
		st.lastDequeue = now
		st.lastActivity = h.logClock()
		st.activitySeq++
		st.mu.Unlock()
		h.logMu.Lock()
		h.logTotalPendingBytes -= size
		h.logDrain.freed(now, size)
		h.logMu.Unlock()
	}
}

// appendChunk durably appends one chunk's log part, then holds its
// index entry pending until it can carry a truthful offset, acknowledges
// the chunk, and flushes whatever prefix of pendingEntries the chunk
// makes contiguous. It recovers the run's state from the store on first
// touch.
//
// A failed recovery is retried with the append backoff, and the owner
// recheck runs before each retry, so a recovery that keeps failing also
// ends at the deadline of a run that the ledger names terminal.
func (h *BusHandler) appendChunk(ctx context.Context, runID, ns, name string, st *runLogState, chunk *mitev1.LogChunk, admitted time.Time) appendOutcome {
	st.mu.Lock()
	established := st.established
	wasFinal := st.finalDurable
	st.mu.Unlock()
	recheck := h.ownerRecheck(ctx, runID, ns, name, st, chunk, admitted)
	if !established {
		delay := logAppendBackoffFloor
		for {
			err := h.recoverRunState(ctx, runID, st)
			if err == nil {
				break
			}
			if errors.Is(err, blob.ErrOverwriteUnsupported) {
				h.log().Error("the blob store cannot send a conditional overwrite, abandoning the run's log", "run_id", runID, "error", err)
				return appendAbandon
			}
			h.log().Warn("log run recovery failed, retrying", "run_id", runID, "error", err)
			if deadlinePassed(st) {
				return appendAbandon
			}
			switch recheck() {
			case writeDone:
			case writeRefused:
				h.refuseStaleWriterChunk(ns, name, runID, chunk)
				return appendDone
			default:
				return appendAbandon
			}
			select {
			case <-ctx.Done():
				return appendAbandon
			case <-time.After(jitteredDelay(delay)):
			}
			if delay *= 2; delay > logAppendBackoffCap {
				delay = logAppendBackoffCap
			}
		}
		st.mu.Lock()
		st.established = true
		recoveredFinal := !wasFinal && st.finalDurable
		st.mu.Unlock()
		// The gateway that wrote the final entry can stop before its
		// marker reaches the bus. The marker states only what the store
		// holds, so it goes out before this chunk's ack. Recovery read
		// the gap mark from the index too.
		if recoveredFinal && !h.finalizedBeforeAck(ctx, ns, name, runID, st.jobPath, runGatewayGap(st)) {
			return appendDone
		}
	}

	if proceed, outcome := h.adoptWriter(ctx, runID, ns, name, st, chunk, recheck); !proceed {
		return outcome
	}

	st.mu.Lock()
	ackSeq := st.ackSeq
	_, pending := st.pendingEntries[chunk.Seq]
	alreadyDurable := chunk.Seq <= ackSeq || pending
	fillsHole := chunk.Seq == ackSeq+1
	wasFinalDurable := st.finalDurable
	overlapsOldWriter := alreadyDurable && chunk.Seq <= st.adoptedThrough
	st.mu.Unlock()

	if alreadyDurable {
		// Already durable: a redelivery after a lost acknowledgement, or
		// a repeat of a chunk this run already wrote out of order.
		// Nothing to append, but the mite still needs the release.
		if overlapsOldWriter {
			if outcome, ok := h.checkOldWriterPart(ctx, runID, ns, name, st, chunk, admitted); !ok {
				return outcome
			}
		}
		h.ackStored(ns, name, runID, st)
		return appendDone
	}

	createdAt := runCreatedAtFromUUIDv7(runID)
	logOpts := blob.ObjectOptions{ObjectClass: "log", ContentType: "text/plain; charset=utf-8", CreatedAt: createdAt, Writer: logWriterKey(ns, name, chunk)}
	logKey := blob.LogKey(runID)
	switch h.retryWrite(ctx, runID, st, logKey, chunk.Seq, recheck, func(c context.Context) error {
		return h.logStore.Append(c, logKey, chunk.Seq, chunk.Data, logOpts)
	}) {
	case writeDeadline:
		return appendAbandon
	case writeRefused:
		h.refuseStaleWriterChunk(ns, name, runID, chunk)
		return appendDone
	case writeConflict:
		if proceed, outcome := h.replaceStalePart(ctx, runID, ns, name, st, chunk, logOpts, recheck); !proceed {
			return outcome
		}
	}

	// The log bytes are durable at their own sequence regardless of
	// arrival order — Store.Append is keyed by (key, seq) and does not
	// care what order it is called in. The index entry is different: it
	// carries an offset into the range-read view of logs/<run_id>, which
	// only exists once every lower sequence is durable too. So the entry
	// waits here until flushContiguousLogIndex below can give it a
	// truthful offset.
	entry := LogIndexEntry{
		Seq: chunk.Seq, NodeID: chunk.NodeId, StageID: chunk.StageId, TsMs: chunk.FirstLineUnixMs,
		Len: int64(len(chunk.Data)), Dropped: chunk.DroppedBytes, Final: chunk.Final,
		Writer: logWriterKey(ns, name, chunk),
	}
	st.mu.Lock()
	if st.pendingEntries == nil {
		st.pendingEntries = make(map[int64]LogIndexEntry)
	}
	st.pendingEntries[chunk.Seq] = entry
	if st.pendingData == nil {
		st.pendingData = make(map[int64][]byte)
	}
	st.pendingData[chunk.Seq] = chunk.Data
	st.mu.Unlock()

	var finalWritten bool
	if fillsHole {
		fw, outcome := h.flushContiguousLogIndex(ctx, ns, name, chunk.CellInstance, runID, st, createdAt, recheck)
		switch outcome {
		case appendAbandon:
			return appendAbandon
		case appendRefused:
			h.refuseStaleWriterChunk(ns, name, runID, chunk)
			return appendDone
		}
		finalWritten = fw
	}

	if finalWritten {
		// The marker goes out before the STORED ack. A gateway that stops
		// before the marker leaves the final chunk with the mite, and
		// restart recovery of its next send publishes the marker. The
		// final entry carries the run's gap mark, and so does the marker.
		markerOut := h.finalizedBeforeAck(ctx, ns, name, runID, st.jobPath, runGatewayGap(st))
		// The build has ended: clear any live tail lease. No control
		// message is pushed — there is nothing left to tail.
		h.clearTailLeaseOnFinal(chunk.RunId)
		if !markerOut {
			return appendDone
		}
	}

	h.ackStored(ns, name, runID, st)

	if wasFinalDurable {
		// This run was already finalized; a late chunk still landed.
		// C1's merge keeps a stored finalized true, so this only ever
		// widens incomplete, never narrows finalized.
		h.publishRunLogBestEffort(ns, name, runID, st.jobPath, map[string]interface{}{"incomplete": true})
	}
	return appendDone
}

// checkOldWriterPart handles a chunk of the current writer at or below
// adoptedThrough. The part at that sequence can hold the old writer's
// bytes, or the current writer's own bytes that restart recovery indexed
// with no writer. Append with the same bytes succeeds and changes
// nothing, so the chunk is a plain repeat. A conflict means the part
// holds the old writer's bytes: the chunk's lines are lost, and the run
// is marked gateway-gap. A sender that no longer owns the run is refused
// and marks nothing. ok is false when the finalize deadline passed.
func (h *BusHandler) checkOldWriterPart(ctx context.Context, runID, ns, name string, st *runLogState, chunk *mitev1.LogChunk, admitted time.Time) (appendOutcome, bool) {
	opts := blob.ObjectOptions{ObjectClass: "log", ContentType: "text/plain; charset=utf-8", CreatedAt: runCreatedAtFromUUIDv7(runID), Writer: logWriterKey(ns, name, chunk)}
	key := blob.LogKey(runID)
	recheck := h.ownerRecheck(ctx, runID, ns, name, st, chunk, admitted)
	switch h.retryWrite(ctx, runID, st, key, chunk.Seq, recheck, func(c context.Context) error {
		return h.logStore.Append(c, key, chunk.Seq, chunk.Data, opts)
	}) {
	case writeDone:
		return appendDone, true
	case writeRefused:
		h.refuseStaleWriterChunk(ns, name, runID, chunk)
		return appendDone, false
	case writeConflict:
	default:
		return appendAbandon, false
	}

	st.mu.Lock()
	newGap := !st.incomplete || st.incompleteReason != logReasonGatewayGap
	st.incomplete = true
	st.incompleteReason = logReasonGatewayGap
	final := st.finalDurable
	st.mu.Unlock()
	if newGap {
		h.log().Warn("moved writer sent a chunk on a part of the old writer, its lines are lost",
			"run_id", runID, "seq", chunk.Seq)
		h.publishGatewayGap(ns, name, runID, st.jobPath, final)
	}
	return appendDone, true
}

// flushContiguousLogIndex writes the index entry for every sequence
// pendingEntries now covers contiguously above ackSeq, one at a time in
// ascending order, computing each entry's offset from the running total
// this loop itself advances. It stops at the first sequence not yet in
// pendingEntries, leaving it pending until a later chunk fills the
// remaining hole. finalWritten reports whether any entry this call wrote
// carried Final true.
//
// Each entry it writes is durable at that point — both its log part
// (appended when the chunk arrived) and its index entry (just appended
// here). Only then does it publish the run's live-tail relay message for
// that sequence, from st.pendingData, so a viewer that misses the
// message and re-reads the blob store never sees less than it saw live
// (log-live-tail, "the relay never leads the blob"). An out-of-order
// chunk's own entry, and its relay message, both wait here until the
// hole below it closes.
//
// recheck is the owner recheck of the chunk that fills the hole. Each
// retry of an index write takes it, so a store fault that starts after
// the part write still ends when the ledger names the run terminal or
// names another owner.
//
// Each entry carries gap true while the run holds the gateway-gap mark,
// so the index stores the loss that a moved writer leaves with no hole.
func (h *BusHandler) flushContiguousLogIndex(ctx context.Context, ns, name, instance, runID string, st *runLogState, createdAt time.Time, recheck func() writeResult) (finalWritten bool, outcome appendOutcome) {
	for {
		st.mu.Lock()
		next := st.ackSeq + 1
		e, ok := st.pendingEntries[next]
		if ok {
			e.Offset = st.offset
			e.Gap = st.gatewayGapLocked()
		}
		st.mu.Unlock()
		if !ok {
			return finalWritten, appendDone
		}

		res := h.writeIndexEntry(ctx, runID, ns, name, instance, st, e, indexOptions(createdAt, e.Writer), recheck)
		if res == writeConflict {
			// The slot holds another writer's entry. A sender that no
			// longer owns the run lost the slot to the writer that does:
			// it is refused and marks nothing.
			res = h.ownerStillMatches(ctx, runID, ns, name, instance, st)
			if res == writeDone {
				res = writeConflict
			}
		}
		switch res {
		case writeDone:
		case writeRefused:
			st.mu.Lock()
			st.pendingEntries = nil
			st.pendingData = nil
			st.established = false
			st.mu.Unlock()
			return finalWritten, appendRefused
		case writeConflict:
			// The index only ever grows in sequence order, so a
			// conflicting entry at the next sequence leaves no offset
			// this writer can trust. The run ends as a gap.
			h.log().Error("log index entry conflicts with a stored entry", "run_id", runID, "seq", e.Seq)
			st.mu.Lock()
			st.incomplete = true
			st.incompleteReason = logReasonGatewayGap
			st.mu.Unlock()
			return finalWritten, appendAbandon
		default:
			return finalWritten, appendAbandon
		}

		st.mu.Lock()
		st.offset += e.Len
		st.ackSeq = e.Seq
		delete(st.pendingEntries, e.Seq)
		data := st.pendingData[e.Seq]
		delete(st.pendingData, e.Seq)
		if e.Final {
			st.finalDurable = true
			finalWritten = true
		}
		st.mu.Unlock()

		h.publishLiveLogChunk(ns, name, runID, e, data)
	}
}

// ackStored sends LogAck{STORED, ack_seq: st.ackSeq}: the cumulative
// release point, naming the highest sequence stored with no hole below
// it (design.md D4).
func (h *BusHandler) ackStored(ns, name, runID string, st *runLogState) {
	st.mu.Lock()
	ackSeq := st.ackSeq
	st.mu.Unlock()
	if ackSeq < 0 {
		return
	}
	h.sendLogAck(ns, name, runID, ackSeq, logAckStatusStored, "", 0)
}

// indexOptions answers the write options of one index part. The part
// carries the writer of its entry, so a reader can read a reservation's
// writer from the part's stamp.
func indexOptions(createdAt time.Time, writer string) blob.ObjectOptions {
	return blob.ObjectOptions{ObjectClass: "log", ContentType: "application/x-ndjson", CreatedAt: createdAt, Writer: writer}
}

// reservationLine answers the index line that reserves seq for writer.
// Readers skip it. Its bytes name the writer, so two writers' reservations
// of one slot never carry the same digest or the same ETag.
func reservationLine(seq int64, writer string) []byte {
	line, _ := json.Marshal(LogIndexEntry{Seq: seq, Writer: writer, Reserved: true})
	return append(line, '\n')
}

// isReservationOf reports whether stamp is the stamp of writer's
// reservation of seq.
func isReservationOf(stamp blob.Stamp, seq int64, writer string) bool {
	return stamp.Writer == writer && stamp.Digest == blob.Digest(reservationLine(seq, writer))
}

// indexEntryLines answers the index line of e, and the line of the same
// entry with the other gap value.
func indexEntryLines(e LogIndexEntry) (line, other []byte, err error) {
	if line, err = json.Marshal(e); err != nil {
		return nil, nil, err
	}
	e.Gap = !e.Gap
	if other, err = json.Marshal(e); err != nil {
		return nil, nil, err
	}
	return append(line, '\n'), append(other, '\n'), nil
}

// writeIndexEntry writes the index line of e at e.Seq. When the slot holds
// a reservation, the line replaces it through a conditional Overwrite: at
// once for the line's own writer, and after an owner read for another
// writer's reservation, which a writer that lost the run can leave above
// the owner's entries. writeConflict means the slot holds an index entry,
// and writeRefused means the sender no longer owns the run. Every retry
// takes recheck.
//
// Two gateway replicas of one writer can write the same entry, and only
// the replica that marked the gap knows it. A slot that holds the same
// entry with the other gap value is this entry: the write is done, and
// st takes a stored gap (keepStoredGap). Such a slot must not count as a
// conflict, because a conflict abandons the run.
func (h *BusHandler) writeIndexEntry(ctx context.Context, runID, ns, name, instance string, st *runLogState, e LogIndexEntry, opts blob.ObjectOptions, recheck func() writeResult) writeResult {
	line, other, err := indexEntryLines(e)
	if err != nil {
		h.log().Error("marshal log index entry failed", "run_id", runID, "seq", e.Seq, "error", err)
		return writeDeadline
	}
	seq := e.Seq
	key := blob.LogIndexKey(runID)
	r := h.retryWrite(ctx, runID, st, key, seq, onRetry(recheck), func(c context.Context) error {
		return h.logStore.Append(c, key, seq, line, opts)
	})
	if r != writeConflict {
		return r
	}
	stamp, found, res := h.readPartStamp(ctx, runID, st, key, seq, recheck)
	if res != writeDone {
		return res
	}
	if keepStoredGap(st, stamp, found, other, opts.Writer, !e.Gap) {
		return writeDone
	}
	if !found || stamp.Digest != blob.Digest(reservationLine(seq, stamp.Writer)) {
		return writeConflict
	}
	if stamp.Writer != opts.Writer {
		if r := h.ownerStillMatches(ctx, runID, ns, name, instance, st); r != writeDone {
			return r
		}
	}
	r = h.retryWrite(ctx, runID, st, key, seq, onRetry(recheck), func(c context.Context) error {
		err := h.logStore.Overwrite(c, key, seq, line, stamp, opts)
		if errors.Is(err, blob.ErrChunkConflict) {
			// A retry after a write that committed with a lost answer
			// finds the line itself: Append of the same bytes succeeds.
			return h.logStore.Append(c, key, seq, line, opts)
		}
		return err
	})
	if r != writeConflict {
		return r
	}
	// Another replica of the writer can replace the same reservation
	// first, with the other gap value.
	stamp, found, res = h.readPartStamp(ctx, runID, st, key, seq, recheck)
	if res != writeDone {
		return res
	}
	if keepStoredGap(st, stamp, found, other, opts.Writer, !e.Gap) {
		return writeDone
	}
	return writeConflict
}

// keepStoredGap reports whether the part that stamp describes holds other,
// the caller's index line with the other gap value, from the caller's own
// writer. otherGap is the gap value of other. When it is true, st takes
// the gateway-gap mark, because the index now stores it.
func keepStoredGap(st *runLogState, stamp blob.Stamp, found bool, other []byte, writer string, otherGap bool) bool {
	if !found || stamp.Writer != writer || stamp.Digest != blob.Digest(other) {
		return false
	}
	if otherGap {
		st.mu.Lock()
		st.incomplete = true
		st.incompleteReason = logReasonGatewayGap
		st.mu.Unlock()
	}
	return true
}

// reserveIndexSlot reserves index slot ackSeq+1 for writer, before
// writer empties or replaces any log part. The caller has confirmed
// writer as the run's owner in a fresh ledger read.
//
// A gateway replica of the writer that lost the run can still hold an
// index append in flight. Append is write-once, so whichever of the two
// commits first keeps the slot. When the reservation commits first, the
// late entry conflicts and is refused, and no later entry of that writer
// can follow it. When the late entry commits first, it names a log part
// that nobody emptied yet, so the index stays true: the run state is
// read again from the store, and the next slot is reserved. A
// reservation of another writer is taken over by a conditional
// Overwrite, after an owner read that follows the read of that
// reservation: a writer that took the run later reserved after the
// ledger named it, so that owner read refuses a caller that lost the run.
// An index entry is never replaced, so the index never names a part
// whose bytes belong to another writer.
//
// res is writeRefused when the caller no longer owns the run, and
// writeDeadline when the finalize deadline passed first. Every retry
// takes recheck.
func (h *BusHandler) reserveIndexSlot(ctx context.Context, runID, ns, name, instance string, st *runLogState, writer string, recheck func() writeResult) writeResult {
	key := blob.LogIndexKey(runID)
	opts := indexOptions(runCreatedAtFromUUIDv7(runID), writer)
	for {
		st.mu.Lock()
		slot := st.ackSeq + 1
		st.mu.Unlock()
		line := reservationLine(slot, writer)
		switch r := h.retryWrite(ctx, runID, st, key, slot, onRetry(recheck), func(c context.Context) error {
			return h.logStore.Append(c, key, slot, line, opts)
		}); r {
		case writeDone:
			return writeDone
		case writeConflict:
		default:
			return r
		}

		stamp, found, res := h.readPartStamp(ctx, runID, st, key, slot, recheck)
		if res != writeDone {
			return res
		}
		if found && stamp.Digest == blob.Digest(reservationLine(slot, stamp.Writer)) {
			if r := h.ownerStillMatches(ctx, runID, ns, name, instance, st); r != writeDone {
				return r
			}
			switch r := h.retryWrite(ctx, runID, st, key, slot, onRetry(recheck), func(c context.Context) error {
				return h.logStore.Overwrite(c, key, slot, line, stamp, opts)
			}); r {
			case writeDone:
				return writeDone
			case writeConflict:
				continue
			default:
				return r
			}
		}
		// Another writer's entry holds the slot. That writer can own the
		// run now, so read the owner again. Then read the index again,
		// and reserve the slot above it.
		if r := h.ownerStillMatches(ctx, runID, ns, name, instance, st); r != writeDone {
			return r
		}
		for {
			err := h.recoverRunState(ctx, runID, st)
			if err == nil {
				break
			}
			if errors.Is(err, blob.ErrOverwriteUnsupported) {
				return writeDeadline
			}
			h.log().Warn("log run recovery failed, retrying", "run_id", runID, "error", err)
			if deadlinePassed(st) {
				return writeDeadline
			}
			if recheck != nil {
				if r := recheck(); r != writeDone {
					return r
				}
			}
			select {
			case <-ctx.Done():
				return writeDeadline
			case <-time.After(logAppendBackoffFloor):
			}
		}
	}
}

// ownerStillMatches reads the run's owner again and answers writeDone
// when the sender still owns it, writeRefused when it does not, and
// writeDeadline when the finalize deadline passed first. A caller reads
// the stamp of a part first and then calls it, before a conditional
// Overwrite with that stamp: a writer that took the run later changed the
// part only after the ledger named it, so either this read refuses the
// caller or the stamp is still current.
func (h *BusHandler) ownerStillMatches(ctx context.Context, runID, ns, name, instance string, st *runLogState) writeResult {
	decision, _, ok := h.confirmOwner(ctx, runID, ns, name, instance, st)
	if !ok {
		return writeDeadline
	}
	if decision != ownerMatched {
		return writeRefused
	}
	return writeDone
}

// retryWrite retries write with a 250ms-to-2000ms jittered backoff until
// it succeeds or the run's finalize deadline passes. It never
// substitutes different bytes at seq: every retry sends the exact same
// data, so an ambiguous timeout after a durable write resolves on the
// next attempt. ErrChunkConflict therefore means that another writer
// stored the part, and a retry can never succeed: it returns
// writeConflict at once.
//
// ctx is st.appendCtx: it ends at the run's finalize deadline (design.md
// D4, "The heartbeat and the retry both end at that deadline"), so a
// call already blocked inside the store when the deadline arrives still
// returns instead of holding the pending queue open forever.
//
// recheck, when not nil, runs before each attempt. Any answer other
// than writeDone ends the retry with that answer.
func (h *BusHandler) retryWrite(ctx context.Context, runID string, st *runLogState, key string, seq int64, recheck func() writeResult, write func(context.Context) error) writeResult {
	delay := logAppendBackoffFloor
	for {
		if deadlinePassed(st) {
			return writeDeadline
		}
		if recheck != nil {
			if r := recheck(); r != writeDone {
				return r
			}
		}
		err := write(ctx)
		if err == nil {
			return writeDone
		}
		if errors.Is(err, blob.ErrChunkConflict) {
			return writeConflict
		}
		if errors.Is(err, blob.ErrOverwriteUnsupported) {
			// The store can never fence this write, so the run cannot
			// continue past a move.
			h.log().Error("the blob store cannot send a conditional overwrite, abandoning the run's log", "run_id", runID, "error", err)
			return writeDeadline
		}
		if ctx.Err() != nil {
			// The deadline ended appendCtx while this call was in
			// flight: the write is abandoned, not retried.
			return writeDeadline
		}
		h.metrics.logAppendRetries.Add(ctx, 1)
		h.log().Warn("log append retry", "run_id", runID, "key", key, "seq", seq, "error", err)
		if deadlinePassed(st) {
			return writeDeadline
		}
		select {
		case <-ctx.Done():
			return writeDeadline
		case <-time.After(jitteredDelay(delay)):
		}
		delay *= 2
		if delay > logAppendBackoffCap {
			delay = logAppendBackoffCap
		}
	}
}

// onRetry wraps recheck so that it runs before each retry of a write, but
// not before the first attempt. The store fences the first attempt of an
// index write, a reservation, or a blank pass, so that attempt needs no
// owner read. The read only ends a retry that a store fault keeps going.
func onRetry(recheck func() writeResult) func() writeResult {
	if recheck == nil {
		return nil
	}
	first := true
	return func() writeResult {
		if first {
			first = false
			return writeDone
		}
		return recheck()
	}
}

// adoptWriter records the chunk's sender as the run's writer. It reports
// false, with the outcome to return, when the chunk must not be
// appended.
//
// A chunk from a writer other than the current one means the run moved
// to another cell. A stale owner-cache match can still admit the old
// writer's chunk after the move, so the new writer must own the run in a
// fresh ledger read. The old writer's pending parts are then dropped:
// they sit above a hole that the old writer can no longer fill, and the
// new writer continues the log at that hole. The new writer's own chunks
// at those sequences replace the dropped parts through replaceStalePart.
// Each store retry of the reservation and the blank pass takes recheck.
func (h *BusHandler) adoptWriter(ctx context.Context, runID, ns, name string, st *runLogState, chunk *mitev1.LogChunk, recheck func() writeResult) (bool, appendOutcome) {
	writer := logWriterKey(ns, name, chunk)
	st.mu.Lock()
	if st.writer == "" || st.writer == writer {
		st.writer = writer
		st.ns, st.name = ns, name
		st.mu.Unlock()
		return true, appendDone
	}
	st.mu.Unlock()

	decision, _, ok := h.confirmOwner(ctx, runID, ns, name, chunk.CellInstance, st)
	if !ok {
		return false, appendAbandon
	}
	if decision != ownerMatched {
		h.refuseStaleWriterChunk(ns, name, runID, chunk)
		return false, appendDone
	}

	switch h.reserveIndexSlot(ctx, runID, ns, name, chunk.CellInstance, st, writer, recheck) {
	case writeDone:
	case writeRefused:
		h.refuseStaleWriterChunk(ns, name, runID, chunk)
		return false, appendDone
	default:
		return false, appendAbandon
	}
	blanked, res := h.blankPartsAboveAckSeq(ctx, runID, ns, name, st, chunk, writer, recheck)
	switch res {
	case writeDone:
	case writeRefused:
		h.refuseStaleWriterChunk(ns, name, runID, chunk)
		return false, appendDone
	default:
		return false, appendAbandon
	}

	st.mu.Lock()
	dropped := len(st.pendingEntries)
	st.pendingEntries = nil
	st.pendingData = nil
	st.writer = writer
	st.adoptedThrough = st.ackSeq
	st.ns, st.name = ns, name
	final := st.finalDurable
	if dropped > 0 || blanked > 0 {
		st.incomplete = true
		st.incompleteReason = logReasonGatewayGap
	}
	st.mu.Unlock()

	if dropped > 0 || blanked > 0 {
		h.log().Warn("run moved to another cell, dropping the old cell's log parts above a hole",
			"run_id", runID, "writer", writer, "dropped", dropped, "blanked", blanked)
		h.publishGatewayGap(ns, name, runID, st.jobPath, final)
	}
	return true, appendDone
}

// logWriterKey names the writer of a chunk: the sender's namespace and
// cell, and the cell instance the mite stamped.
func logWriterKey(ns, name string, chunk *mitev1.LogChunk) string {
	return ns + "/" + name + "/" + chunk.CellInstance
}

// blankPartsAboveAckSeq replaces every stored log part above ackSeq with
// an empty part of writer, before writer appends anything. It skips a
// part that is already empty, and a part that writer itself stored
// before a gateway restart. No index entry names such a part, because
// restart recovery already indexed every part it accepts. Once the new
// writer fills the hole below an old part, the range reader would read
// the old part's bytes after the new writer's. Restart recovery could
// then index them as a recovered entry and drop the new writer's chunk
// at that sequence. An empty part adds no bytes, and recovery stops at
// it. The new writer's own chunk at that sequence then conflicts with
// the empty part and replaces it through replaceStalePart.
//
// When no part is stored at ackSeq+1, it also reserves that sequence
// with an empty part. The old writer's store call can still be in
// flight on another gateway replica, and the listing cannot see a part
// that commits after it. Append is write-once in the store, so such a
// late part never replaces the reservation. Until writer's first index
// entry is durable, restart recovery stops at the reservation. After
// that, it stops at the late part, whose writer differs.
//
// The caller reserves index slot ackSeq+1 first (reserveIndexSlot), so
// no late index entry of the old writer can name a part this pass
// empties.
//
// blanked counts the parts that held old bytes, not the reservation. res
// is writeRefused when the run moved again and chunk's sender no longer
// owns it, and writeDeadline when the finalize deadline passed first.
// Every retry takes recheck.
func (h *BusHandler) blankPartsAboveAckSeq(ctx context.Context, runID, ns, name string, st *runLogState, chunk *mitev1.LogChunk, writer string, recheck func() writeResult) (blanked int, res writeResult) {
	st.mu.Lock()
	from := st.ackSeq + 1
	st.mu.Unlock()

	key := blob.LogKey(runID)
	parts, res := h.listLogParts(ctx, runID, st, key, from, recheck)
	if res != writeDone {
		return 0, res
	}

	opts := blob.ObjectOptions{ObjectClass: "log", ContentType: "text/plain; charset=utf-8", CreatedAt: runCreatedAtFromUUIDv7(runID), Writer: writer}
	for _, part := range parts {
		if part.Size == 0 {
			continue
		}
		n, res := h.blankPart(ctx, runID, ns, name, st, chunk, key, part.Seq, opts, recheck)
		if res != writeDone {
			return blanked, res
		}
		blanked += n
	}
	if len(parts) > 0 && parts[0].Seq == from {
		return blanked, writeDone
	}

	switch r := h.retryWrite(ctx, runID, st, key, from, onRetry(recheck), func(c context.Context) error {
		return h.logStore.Append(c, key, from, []byte{}, opts)
	}); r {
	case writeDone:
		return blanked, writeDone
	case writeConflict:
		// A part committed after the listing. Another gateway replica
		// that serves the same writer can store that writer's own chunk
		// there, and that part is not old. Only another writer's part
		// holds old bytes, and it is emptied like a listed part.
		n, res := h.blankPart(ctx, runID, ns, name, st, chunk, key, from, opts, recheck)
		return blanked + n, res
	default:
		return blanked, r
	}
}

// blankPart empties the log part at seq when it holds bytes of another
// writer than opts.Writer. An empty part, an absent part, or a part of
// opts.Writer needs nothing: another replica that serves the same writer
// acted first. Otherwise it reads the owner again after the stamp read
// (ownerStillMatches), and the Overwrite carries that stamp. A writer that
// took the run after this call's adoption wrote its parts only after the
// ledger named it, so either the owner read refuses this call or the
// Overwrite conflicts. blanked is 1 when this call emptied bytes. Every
// retry takes recheck.
func (h *BusHandler) blankPart(ctx context.Context, runID, ns, name string, st *runLogState, chunk *mitev1.LogChunk, key string, seq int64, opts blob.ObjectOptions, recheck func() writeResult) (blanked int, res writeResult) {
	empty := blob.Digest(nil)
	for {
		stamp, found, res := h.readPartStamp(ctx, runID, st, key, seq, recheck)
		if res != writeDone {
			return 0, res
		}
		if !found || stamp.Digest == empty || stamp.Writer == opts.Writer {
			return 0, writeDone
		}
		if r := h.ownerStillMatches(ctx, runID, ns, name, chunk.CellInstance, st); r != writeDone {
			return 0, r
		}
		switch r := h.retryWrite(ctx, runID, st, key, seq, onRetry(recheck), func(c context.Context) error {
			return h.logStore.Overwrite(c, key, seq, []byte{}, stamp, opts)
		}); r {
		case writeDone:
			return 1, writeDone
		case writeConflict:
		default:
			return 0, r
		}
	}
}

// readPartStamp reads the stamp of the part of key at seq, and retries a
// failed read until the run's finalize deadline. found is false when the
// part is absent. res is writeDeadline when the deadline passed first.
// recheck, when not nil, runs before each retry, and any answer other
// than writeDone ends the retry with that answer.
func (h *BusHandler) readPartStamp(ctx context.Context, runID string, st *runLogState, key string, seq int64, recheck func() writeResult) (stamp blob.Stamp, found bool, res writeResult) {
	for {
		stamp, err := h.logStore.PartStamp(ctx, key, seq)
		if err == nil {
			return stamp, true, writeDone
		}
		if errors.Is(err, blob.ErrObjectNotFound) {
			return blob.Stamp{}, false, writeDone
		}
		h.log().Warn("read part stamp failed, retrying", "run_id", runID, "key", key, "seq", seq, "error", err)
		if deadlinePassed(st) {
			return blob.Stamp{}, false, writeDeadline
		}
		if recheck != nil {
			if r := recheck(); r != writeDone {
				return blob.Stamp{}, false, r
			}
		}
		select {
		case <-ctx.Done():
			return blob.Stamp{}, false, writeDeadline
		case <-time.After(logAppendBackoffFloor):
		}
	}
}

// listLogParts lists the log parts of key at or above from, and retries
// a failed listing until the run's finalize deadline. res is
// writeDeadline when the deadline passed first. recheck, when not nil,
// runs before each retry, and any answer other than writeDone ends the
// retry with that answer.
func (h *BusHandler) listLogParts(ctx context.Context, runID string, st *runLogState, key string, from int64, recheck func() writeResult) (parts []blob.Part, res writeResult) {
	for {
		parts, err := h.logStore.Parts(ctx, key, from)
		if err == nil {
			return parts, writeDone
		}
		h.log().Warn("list log parts failed, retrying", "run_id", runID, "error", err)
		if deadlinePassed(st) {
			return nil, writeDeadline
		}
		if recheck != nil {
			if r := recheck(); r != writeDone {
				return nil, r
			}
		}
		select {
		case <-ctx.Done():
			return nil, writeDeadline
		case <-time.After(logAppendBackoffFloor):
		}
	}
}

// replaceStalePart handles a log part that already holds other bytes at
// the chunk's sequence. The sequence is above ackSeq and not in
// pendingEntries, so no index entry names that part: a writer that lost
// the run left it above a hole, or a blank pass left it empty. When the
// chunk's sender owns the run in a fresh ledger read, it reserves index
// slot ackSeq+1 (reserveIndexSlot) and the chunk replaces the part. A
// part that held bytes marks the run as a gap, because the old part's
// lines are lost. An empty part marks nothing. Otherwise the sender is
// the stale writer, and its chunk is refused, because it must not
// replace a part of the writer that now owns the run.
//
// Each attempt reads the part's stamp, then the owner (ownerStillMatches),
// and the Overwrite carries that stamp. A stalled call that lands after a
// second move, or after another replica replaced the part, conflicts, and
// the next attempt reads both again. The same bytes of the same writer
// mean another replica of this writer stored the chunk.
func (h *BusHandler) replaceStalePart(ctx context.Context, runID, ns, name string, st *runLogState, chunk *mitev1.LogChunk, opts blob.ObjectOptions, recheck func() writeResult) (bool, appendOutcome) {
	decision, _, ok := h.confirmOwner(ctx, runID, ns, name, chunk.CellInstance, st)
	if !ok {
		return false, appendAbandon
	}
	if decision != ownerMatched {
		h.refuseStaleWriterChunk(ns, name, runID, chunk)
		return false, appendDone
	}
	switch h.reserveIndexSlot(ctx, runID, ns, name, chunk.CellInstance, st, opts.Writer, recheck) {
	case writeDone:
	case writeRefused:
		h.refuseStaleWriterChunk(ns, name, runID, chunk)
		return false, appendDone
	default:
		return false, appendAbandon
	}
	st.mu.Lock()
	indexed := chunk.Seq <= st.ackSeq
	st.mu.Unlock()
	if indexed {
		// An index entry of another writer took this sequence before
		// the reservation. The part keeps that writer's bytes, and the
		// chunk's lines are lost.
		h.markGatewayGap(ns, name, runID, st, "an index entry of another writer holds the chunk's sequence, its lines are lost", chunk.Seq)
		h.ackStored(ns, name, runID, st)
		return false, appendDone
	}

	key := blob.LogKey(runID)
	want := blob.Digest(chunk.Data)
	empty := blob.Digest(nil)
	replacedBytes := false
	for done := false; !done; {
		stamp, found, read := h.readPartStamp(ctx, runID, st, key, chunk.Seq, recheck)
		switch read {
		case writeDone:
		case writeRefused:
			h.refuseStaleWriterChunk(ns, name, runID, chunk)
			return false, appendDone
		default:
			return false, appendAbandon
		}
		if found && stamp.Digest == want && stamp.Writer == opts.Writer {
			break
		}
		switch h.ownerStillMatches(ctx, runID, ns, name, chunk.CellInstance, st) {
		case writeDone:
		case writeRefused:
			h.refuseStaleWriterChunk(ns, name, runID, chunk)
			return false, appendDone
		default:
			return false, appendAbandon
		}
		res := h.retryWrite(ctx, runID, st, key, chunk.Seq, recheck, func(c context.Context) error {
			if !found {
				return h.logStore.Append(c, key, chunk.Seq, chunk.Data, opts)
			}
			return h.logStore.Overwrite(c, key, chunk.Seq, chunk.Data, stamp, opts)
		})
		switch res {
		case writeDone:
			replacedBytes = found && stamp.Digest != empty
			done = true
		case writeRefused:
			h.refuseStaleWriterChunk(ns, name, runID, chunk)
			return false, appendDone
		case writeConflict:
		default:
			return false, appendAbandon
		}
	}

	if replacedBytes {
		h.markGatewayGap(ns, name, runID, st, "replaced a log part that a lost writer left above a hole", chunk.Seq)
	}
	return true, appendDone
}

// markGatewayGap marks the run gateway-gap, logs msg, and publishes the
// gap mark (publishGatewayGap).
func (h *BusHandler) markGatewayGap(ns, name, runID string, st *runLogState, msg string, seq int64) {
	st.mu.Lock()
	st.incomplete = true
	st.incompleteReason = logReasonGatewayGap
	final := st.finalDurable
	st.mu.Unlock()
	h.log().Warn(msg, "run_id", runID, "seq", seq)
	h.publishGatewayGap(ns, name, runID, st.jobPath, final)
}

// publishGatewayGap publishes the gateway-gap mark of runID once.
// finalDurable is true when the run's final index entry was durable at
// the mark. The finalized marker of such a run already went out, and no
// later entry need come, so a failed publish owes the finalized marker
// with the gap (oweFinalizedMarker). The idle sweep's resend pass sends
// it. A run with no durable final entry owes nothing: its later entries
// store the gap, and its finalized marker carries it. The call makes one
// bus publish and no store call.
func (h *BusHandler) publishGatewayGap(ns, name, runID, jobPath string, finalDurable bool) {
	if h.publishRunLogBestEffort(ns, name, runID, jobPath, map[string]interface{}{
		"incomplete": true, "incomplete_reason": logReasonGatewayGap,
	}) || !finalDurable {
		return
	}
	h.oweFinalizedMarker(ns, name, runID, jobPath, true)
}

// confirmOwner reads the run's owner from the ledger again, past the
// owner cache, and compares it with the caller. It also returns the
// ledger's tuple, which carries the run's status and anchor. It retries
// an unverifiable answer until the finalize deadline. ok is false when
// the deadline passed first.
//
// The read must begin after this call, because ownerStillMatches reads a
// part stamp first. It therefore sends its own request and never joins a
// lookup in flight. The read never drops the cached entry: only an answer
// replaces it. A failed read, or a read in the owner lookup pause, leaves
// the owner's match cached, so the owner's chunks are still admitted.
func (h *BusHandler) confirmOwner(ctx context.Context, runID, ns, name, instance string, st *runLogState) (ownerDecision, ownerTuple, bool) {
	for {
		if h.ownerCache != nil {
			entry, err := h.ownerCache.readOwner(ctx, h.ledger, runID, h.cluster, ns, name, instance)
			if err == nil {
				return decideOwner(entry, h.cluster, ns, name, instance), entry.tuple, true
			}
		}
		if deadlinePassed(st) {
			return ownerUnknown, ownerTuple{}, false
		}
		select {
		case <-ctx.Done():
			return ownerUnknown, ownerTuple{}, false
		case <-time.After(h.confirmOwnerRetryWait(time.Now())):
		}
	}
}

// confirmOwnerRetryWait is the wait of confirmOwner before its next read,
// at now. In the owner lookup pause a read fails at once, so the wait
// lasts until the end of the pause, at most ownerLookupTimeout. A reply
// to another read can end the pause early, and the cap bounds the delay
// of the next read to the time that one request could take. Otherwise
// the wait is logAppendBackoffFloor.
func (h *BusHandler) confirmOwnerRetryWait(now time.Time) time.Duration {
	if h.ownerCache == nil {
		return logAppendBackoffFloor
	}
	left := h.ownerCache.pauseLeft(now)
	if left > ownerLookupTimeout {
		return ownerLookupTimeout
	}
	if left < logAppendBackoffFloor {
		return logAppendBackoffFloor
	}
	return left
}

// ownerRecheck answers the recheck that retryWrite runs before each
// attempt to write chunk. A chunk that waited longer than
// logOwnerRecheckAfter since its admission, or since its last check,
// needs a fresh owner read: a store stall can hold an old cell's chunk
// in this queue past a mesh takeover, and the chunk must not land on a
// sequence the new owner already emptied or wrote.
//
// An answer that names the sender with a terminal status and an anchor
// sets the run's terminal mark through markRunTerminal, as a chunk with
// the same answer does in OnLogChunk. The COMPLETED event can reach
// another replica, so this gateway can get no other mark, and the retry
// of a failing store must still end at the finalize deadline. A mark that
// this call sets makes the end quiet (runLogState.ownerReadTerminal).
//
// Every store retry of the chunk with no other bound takes the recheck:
// the part write, the index write, the index reservation, the blank
// pass, the part listing, and each part stamp read. A write that the
// store fences takes it only before a retry (onRetry).
func (h *BusHandler) ownerRecheck(ctx context.Context, runID, ns, name string, st *runLogState, chunk *mitev1.LogChunk, admitted time.Time) func() writeResult {
	after := logOwnerRecheckAfter
	if h.logOwnerRecheckAge > 0 {
		after = h.logOwnerRecheckAge
	}
	last := admitted
	return func() writeResult {
		if time.Since(last) < after {
			return writeDone
		}
		decision, tuple, ok := h.confirmOwner(ctx, runID, ns, name, chunk.CellInstance, st)
		if !ok {
			return writeDeadline
		}
		if decision != ownerMatched {
			return writeRefused
		}
		last = time.Now()
		if isTerminalRunStatus(tuple.status) && tuple.anchorUnixMs > 0 {
			h.markRunTerminalFrom(ns, name, runID, st.jobPath, time.UnixMilli(tuple.anchorUnixMs), true)
			if deadlinePassed(st) {
				return writeDeadline
			}
		}
		return writeDone
	}
}

// refuseStaleWriterChunk answers REJECTED{foreign-run} for one chunk of
// a writer that no longer owns the run. The run itself stays open for
// the writer that owns it.
func (h *BusHandler) refuseStaleWriterChunk(ns, name, runID string, chunk *mitev1.LogChunk) {
	h.metrics.logChunksRejected.Add(context.Background(), 1)
	h.log().Warn("refusing a log chunk from a writer that no longer owns the run",
		"run_id", runID, "controller", ns+"/"+name, "cell_instance", chunk.CellInstance, "seq", chunk.Seq)
	h.sendLogAck(ns, name, runID, chunk.Seq, logAckStatusRejected, logReasonForeignRun, 0)
}

// jitteredDelay applies up to +/-20% jitter to d, floored at
// logAppendBackoffFloor and capped at logAppendBackoffCap.
func jitteredDelay(d time.Duration) time.Duration {
	if d <= 0 {
		return logAppendBackoffFloor
	}
	spread := int64(d) / 5 // 20%
	jitter := time.Duration(0)
	if spread > 0 {
		jitter = time.Duration(rand.Int63n(2*spread+1) - spread)
	}
	out := d + jitter
	if out < logAppendBackoffFloor {
		out = logAppendBackoffFloor
	}
	if out > logAppendBackoffCap {
		out = logAppendBackoffCap
	}
	return out
}

// recoverRunState rebuilds a run's write progress from the store on the
// first chunk the gateway handles for it. A crash between a log append
// and its index append, or inside flushContiguousLogIndex, leaves log
// parts above the highest index entry with no entry of their own. It
// writes one recovered entry for each such part, with that part's own
// size and writer, before anything else appends. blob.UnindexedLogParts
// names the parts, and the recorder's next log sequence uses the same
// rule. The rule skips a part of another writer than the highest index
// entry's: a lost cell's write can land after a mesh takeover.
//
// st.offset is the end of the index entry at ackSeq, never the log's
// byte total: a part above the recovered run is not counted, and its
// writer's later chunk gets its entry at the true offset.
//
// It also restores the run's final-marker state from the index: an entry
// whose final field is true shows that the log is finished, so a
// restarted gateway needs no memory of it. The first chunk after the
// read then publishes the finalized marker before its ack
// (finalizedBeforeAck). Without the restored state, the writer heartbeat
// of a terminal run would hold the recorder's sweep off until the
// finalize deadline, and that deadline would mark the whole log
// finalize-deadline. The recorder's finalizeStaleLogs sweep reads the
// same entry when no marker reaches the record.
//
// An entry that carries gap true restores the gateway-gap mark in the
// same way.
func (h *BusHandler) recoverRunState(ctx context.Context, runID string, st *runLogState) error {
	entries, maxSeq, finalSeen, err := readLogIndex(ctx, h.logStore, blob.LogIndexKey(runID))
	if err != nil {
		return err
	}

	var offset int64
	highestWritten := int64(-1)
	if maxSeq >= 0 {
		last := entries[maxSeq]
		offset = last.Offset + last.Len
		highestWritten = maxSeq
	}

	unindexed, partWriter, err := blob.UnindexedLogParts(ctx, h.logStore, runID, highestWritten+1, indexWriter(entries, maxSeq))
	if err != nil {
		return err
	}
	createdAt := runCreatedAtFromUUIDv7(runID)
	opts := indexOptions(createdAt, partWriter)
	for _, part := range unindexed {
		entry := LogIndexEntry{Seq: part.Seq, Offset: offset, Len: part.Size, Recovered: true, Writer: partWriter}
		line, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		line = append(line, '\n')
		if err := h.appendRecoveredEntry(ctx, runID, part.Seq, line, opts); err != nil {
			return err
		}
		entries[part.Seq] = entry
		highestWritten = part.Seq
		offset += part.Size
	}

	// ackSeq is the highest sequence with no hole below it: the
	// contiguous run of index entries starting at 0. The index never
	// carries an entry above that prefix — an out-of-order chunk's entry
	// waits in st.pendingEntries, in memory only, until every lower
	// sequence is durable — so a gateway restart loses no index entry
	// this scan would otherwise have to skip over; it simply starts
	// pendingEntries empty. The mite still holds any sequence above
	// ackSeq, because such a sequence was never covered by a STORED
	// ack_seq, and re-sends it after reconnecting: the same arrival that
	// repopulates pendingEntries in the first place.
	ackSeq := int64(-1)
	for seq := int64(0); seq <= highestWritten; seq++ {
		if _, ok := entries[seq]; !ok {
			break
		}
		ackSeq = seq
	}

	// The writer of the last indexed entry is the run's writer, so a
	// moved build's first chunk after a gateway restart still reads as
	// a writer change.
	writer := ""
	for seq := ackSeq; seq >= 0 && writer == ""; seq-- {
		writer = entries[seq].Writer
	}

	// adoptedThrough is the sequence below the writer's lowest own entry,
	// once an entry of another writer lies below it. A recovered entry
	// names the writer stamped on its part. An entry that names no writer
	// does not end the walk. An index that names no writer at all cannot
	// show whose bytes it holds, so every entry is checked as a part of
	// another writer.
	adoptedThrough, own := int64(-1), int64(-1)
	if writer == "" {
		adoptedThrough = ackSeq
	}
	for seq := ackSeq; seq >= 0; seq-- {
		if w := entries[seq].Writer; w == writer {
			own = seq
		} else if w != "" {
			adoptedThrough = own - 1
			break
		}
	}

	// The next entry this writer flushes is ackSeq+1, so its offset is
	// the end of the entry at ackSeq.
	var ackEnd int64
	if ackSeq >= 0 {
		ackEnd = entries[ackSeq].Offset + entries[ackSeq].Len
	}

	st.mu.Lock()
	st.offset = ackEnd
	st.ackSeq = ackSeq
	// A pending entry at or below ackSeq is now settled by the index. One
	// above it waits for its hole, as before the read.
	for seq := range st.pendingEntries {
		if seq <= ackSeq {
			delete(st.pendingEntries, seq)
			delete(st.pendingData, seq)
		}
	}
	st.finalDurable = finalSeen
	if st.writer == "" {
		st.writer = writer
		st.adoptedThrough = adoptedThrough
	}
	// The mark only grows. An entry that carries gap true holds it for a
	// restarted gateway, so the next entries, the marker, and a COMPLETED
	// event report it again.
	if indexHoldsGap(entries) {
		st.incomplete = true
		st.incompleteReason = logReasonGatewayGap
	}
	st.mu.Unlock()
	return nil
}

// appendRecoveredEntry appends one recovered index entry at seq. When
// the slot holds the reservation of the entry's writer, the entry
// replaces it through a conditional Overwrite: the reserving writer
// stored the part the entry names.
func (h *BusHandler) appendRecoveredEntry(ctx context.Context, runID string, seq int64, line []byte, opts blob.ObjectOptions) error {
	key := blob.LogIndexKey(runID)
	err := h.logStore.Append(ctx, key, seq, line, opts)
	if !errors.Is(err, blob.ErrChunkConflict) {
		return err
	}
	stamp, serr := h.logStore.PartStamp(ctx, key, seq)
	if serr != nil {
		return serr
	}
	if !isReservationOf(stamp, seq, opts.Writer) {
		return err
	}
	return h.logStore.Overwrite(ctx, key, seq, line, stamp, opts)
}

// abandonRun runs once at the finalize deadline: it drops the run's
// pending queue, releases every sequence whose log bytes are durable but
// whose index entry never got to flush because the hole below it never
// filled, answers REJECTED{finalize-deadline} for all of them, stops the
// heartbeat, and publishes the incomplete marker. st.rejectedForever,
// and then the tombstone that evictRunState leaves, make OnLogChunk
// answer the same REJECTED to every later arrival for this run,
// including one that was answered BUSY and never entered the pending
// queue.
//
// It is idempotent, and callers rely on that: the drain goroutine calls
// it when its own append hits the deadline, and runDeadlineFired's idle
// path can call it for the same run at nearly the same moment. The
// rejectedForever check and the flag it guards sit in the same critical
// section, so whichever caller acquires st.mu first does the one real
// cleanup and every other caller finds it already done and returns
// without acting a second time.
//
// A stranded pendingEntries sequence gets no index entry of its own,
// here or ever: an absent entry is already what the manifest treats as
// missing (design.md D4's hole rule reads an index miss the same as a
// hole), so writing one with a synthetic offset would claim a byte
// position through the gap a reader can never actually reach. Leaving it
// unwritten is the smaller, and the only truthful, shape.
func (h *BusHandler) abandonRun(runID string, st *runLogState) {
	st.mu.Lock()
	if st.rejectedForever {
		st.mu.Unlock()
		return
	}
	ns, name := st.ns, st.name
	pending := st.queue
	st.queue = nil
	freedBytes := st.queueBytes
	st.queueBytes = 0
	stranded := make([]int64, 0, len(st.pendingEntries))
	for seq := range st.pendingEntries {
		stranded = append(stranded, seq)
	}
	st.pendingEntries = nil
	st.pendingData = nil
	st.rejectedForever = true
	wasDraining := st.draining
	st.draining = false
	hbCancel := st.heartbeatCancel
	st.heartbeatCancel = nil
	appendCancel := st.appendCancel
	// A gap this run will now never fill is a more precise cause than a
	// slow store: reasonGap wins when both are true of one run.
	reason := logReasonFinalizeDeadline
	if len(stranded) > 0 || st.incompleteReason == logReasonGatewayGap {
		reason = logReasonGatewayGap
	}
	// A mark from an owner read does not show that this replica wrote the
	// log, and a state that queued no chunk does not show it either. Only
	// the store knows whether another replica finished it, so the run keeps
	// the incompleteness that it holds. This gateway published a mark that
	// it set itself. A gap that keepStoredGap or recoverRunState set comes
	// from the stored index, and the recorder reads it there.
	quiet := st.ownerReadTerminal || !st.chunkQueued
	if !quiet {
		st.incomplete = true
		st.incompleteReason = reason
	}
	ackSeq := st.ackSeq
	st.mu.Unlock()

	h.log().Warn("abandoning a run's log", "run_id", runID, "controller", ns+"/"+name,
		"reason", reason, "ack_seq", ackSeq, "queued", len(pending), "queued_bytes", freedBytes,
		"stranded", len(stranded), "draining", wasDraining, "quiet", quiet)

	if hbCancel != nil {
		hbCancel()
	}
	if appendCancel != nil {
		appendCancel()
	}

	h.logMu.Lock()
	h.logTotalPendingBytes -= freedBytes
	h.logMu.Unlock()

	for _, item := range pending {
		h.sendLogAck(item.ns, item.name, runID, item.chunk.Seq, logAckStatusRejected, logReasonFinalizeDeadline, 0)
	}
	// The mite still retains a stranded sequence: it was never covered
	// by a STORED ack_seq, so LogAck's own reason enumeration applies —
	// finalize-deadline is the release token regardless of the more
	// precise gateway-gap cause the summary above records.
	for _, seq := range stranded {
		h.sendLogAck(ns, name, runID, seq, logAckStatusRejected, logReasonFinalizeDeadline, 0)
	}

	// The recorder's finalizeStaleLogs marks a short log of a quiet run.
	if !quiet {
		h.publishRunLogBestEffort(ns, name, runID, st.jobPath, map[string]interface{}{
			"incomplete": true, "incomplete_reason": reason,
		})
	}

	// Every abandoned and stranded sequence has its REJECTED ack now. The
	// tombstone gives each later chunk the same answer. A run with no
	// terminal mark keeps this state until markRunTerminal or the idle
	// sweep evicts it.
	h.evictRunState(runID, st)
}

// runCreatedAtFromUUIDv7 decodes the Unix-millisecond timestamp inside a
// UUIDv7 run id, per design.md D4: the value is identical for every part
// of both keys by construction, survives a gateway restart, and needs no
// request to the recorder. A run id that fails to parse as a UUIDv7
// falls back to the current time — the chunk is still written; only its
// partition placement may differ from the recorder's.
func runCreatedAtFromUUIDv7(runID string) time.Time {
	id, err := uuid.Parse(runID)
	if err != nil || id.Version() != 7 {
		return time.Now().UTC()
	}
	sec, nsec := id.Time().UnixTime()
	return time.Unix(sec, nsec).UTC()
}
