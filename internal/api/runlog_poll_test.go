package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/recordstore"
	"github.com/varroaci/varroa-jenkins/internal/recordstore/blob"
)

// syncSSEWriter is a concurrency-safe io.Writer + Flush(), standing in
// for the real ResponseWriter.
type syncSSEWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *syncSSEWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *syncSSEWriter) Flush() {}

func (w *syncSSEWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// --- 5.7: the terminal poll ---

// sseEvent is one parsed "event: X\ndata: Y" pair from a recorded SSE
// body.
type sseEvent struct {
	Event string
	Data  string
}

func parseSSEEvents(body string) []sseEvent {
	var events []sseEvent
	lines := strings.Split(body, "\n")
	for i := 0; i < len(lines); i++ {
		if ev, ok := strings.CutPrefix(lines[i], "event: "); ok {
			if i+1 < len(lines) {
				if data, ok := strings.CutPrefix(lines[i+1], "data: "); ok {
					events = append(events, sseEvent{Event: ev, Data: data})
				}
			}
		}
	}
	return events
}

func eventsNamed(events []sseEvent, name string) []sseEvent {
	var out []sseEvent
	for _, e := range events {
		if e.Event == name {
			out = append(out, e)
		}
	}
	return out
}

// runPollTestServer builds a bare *Server wired only for the poll loop:
// a fakeRecordReader and a logger.
func runPollTestServer(reader *fakeRecordReader) *Server {
	return &Server{deps: &Dependencies{RecordStore: reader, Logger: slog.Default()}}
}

// TestPollRunLogOnce_NoEndUntilFinalizedMarker proves a completed record
// with no finalized marker emits no end, and that the marker then emits
// end within one poll. Calling pollRunLogOnce directly — rather than
// waiting on a real ticker — is this reader's fake clock: each call is
// exactly one poll, with no dependency on wall time.
func TestPollRunLogOnce_NoEndUntilFinalizedMarker(t *testing.T) {
	reader := newFakeRecordReader()
	run := recordstore.Run{RunID: "run-poll-1", Status: recordstore.StatusCompleted, Payload: json.RawMessage(`{}`)}
	reader.addRun(run)
	srv := runPollTestServer(reader)
	rec := &syncSSEWriter{}
	known := map[string]string{}

	if done := srv.pollRunLogOnce(context.Background(), rec, rec, run, &known, nil); done {
		t.Fatal("expected no end before the marker is set")
	}
	if got := len(eventsNamed(parseSSEEvents(rec.String()), "end")); got != 0 {
		t.Fatalf("expected no end event written, got %d", got)
	}

	run.Payload = json.RawMessage(`{"log_summary":{"finalized":true,"incomplete":false}}`)
	reader.addRun(run)

	if done := srv.pollRunLogOnce(context.Background(), rec, rec, run, &known, nil); !done {
		t.Fatal("expected end within one poll once the marker is set")
	}
	ends := eventsNamed(parseSSEEvents(rec.String()), "end")
	if len(ends) != 1 {
		t.Fatalf("expected exactly one end event, got %d: %s", len(ends), rec.String())
	}
}

// TestPollRunLogOnce_FlushesBufferedPartialBeforeEnd proves a fragment
// still buffered in the assembler when the run finalizes is emitted as
// its own final line, before the end event, instead of being dropped.
func TestPollRunLogOnce_FlushesBufferedPartialBeforeEnd(t *testing.T) {
	reader := newFakeRecordReader()
	run := recordstore.Run{
		RunID: "run-poll-partial", Status: recordstore.StatusCompleted,
		Payload: json.RawMessage(`{"log_summary":{"finalized":true,"incomplete":false}}`),
	}
	reader.addRun(run)
	srv := runPollTestServer(reader)
	store := newRunLogTestStore(t)
	putRunLogConsole(t, store, run.RunID, []byte("unterminated tail"))
	srv.deps.BlobStore = store
	rec := &syncSSEWriter{}
	known := map[string]string{}

	assembler := newRunLogLiveAssembler(17, 1)
	assembler.seedPartial([]byte("unterminated tail"), 0)

	if done := srv.pollRunLogOnce(context.Background(), rec, rec, run, &known, assembler); !done {
		t.Fatal("expected end within one poll once the marker is set")
	}

	events := parseSSEEvents(rec.String())
	lines := eventsNamed(events, "line")
	if len(lines) != 1 {
		t.Fatalf("expected the buffered fragment to be flushed as one line event, got %d: %s", len(lines), rec.String())
	}
	var ln runLogLineEvent
	if err := json.Unmarshal([]byte(lines[0].Data), &ln); err != nil {
		t.Fatalf("decode line event: %v", err)
	}
	if ln.Text != "unterminated tail" {
		t.Fatalf("line event text = %q, want %q", ln.Text, "unterminated tail")
	}

	ends := eventsNamed(events, "end")
	if len(ends) != 1 {
		t.Fatalf("expected exactly one end event, got %d", len(ends))
	}
	if events[len(events)-1].Event != "end" {
		t.Fatalf("expected the flushed line to precede end, got order: %+v", events)
	}
}

// TestPollRunLogOnce_IncompleteSummaryReported proves an incomplete
// finalized summary sets logComplete false and carries the reason.
func TestPollRunLogOnce_IncompleteSummaryReported(t *testing.T) {
	reader := newFakeRecordReader()
	run := recordstore.Run{
		RunID: "run-poll-2", Status: recordstore.StatusCompleted,
		Payload: json.RawMessage(`{"log_summary":{"finalized":true,"incomplete":true,"incomplete_reason":"gateway-gap"}}`),
	}
	reader.addRun(run)
	srv := runPollTestServer(reader)
	rec := &syncSSEWriter{}
	known := map[string]string{}

	if done := srv.pollRunLogOnce(context.Background(), rec, rec, run, &known, nil); !done {
		t.Fatal("expected end on the first poll: the marker is already set")
	}

	ends := eventsNamed(parseSSEEvents(rec.String()), "end")
	if len(ends) != 1 {
		t.Fatalf("expected exactly one end event, got %d", len(ends))
	}
	var e runLogEndEvent
	if err := json.Unmarshal([]byte(ends[0].Data), &e); err != nil {
		t.Fatalf("decode end event: %v", err)
	}
	if e.LogComplete || e.IncompleteReason != "gateway-gap" {
		t.Fatalf("end event = %+v, want logComplete=false reason=gateway-gap", e)
	}
}

// TestPollRunLogOnce_NewStageEmitsOneEvent proves a stage the poll
// discovers as new produces exactly one stage event, and that an
// unchanged stage on the next poll produces none.
func TestPollRunLogOnce_NewStageEmitsOneEvent(t *testing.T) {
	reader := newFakeRecordReader()
	run := recordstore.Run{RunID: "run-poll-3", Status: recordstore.StatusRunning, Payload: json.RawMessage(`{}`)}
	reader.addRun(run)
	reader.stages[run.RunID] = []recordstore.Stage{{RunID: run.RunID, StageID: "s1", Name: "Build", Status: "IN_PROGRESS"}}
	srv := runPollTestServer(reader)
	rec := &syncSSEWriter{}
	known := map[string]string{}

	if done := srv.pollRunLogOnce(context.Background(), rec, rec, run, &known, nil); done {
		t.Fatal("expected no end: the run has no finalized marker")
	}
	stages := eventsNamed(parseSSEEvents(rec.String()), "stage")
	if len(stages) != 1 {
		t.Fatalf("expected exactly one stage event for the newly discovered stage, got %d", len(stages))
	}

	// A second poll with the same stage status must not repeat the event.
	srv.pollRunLogOnce(context.Background(), rec, rec, run, &known, nil)
	if got := len(eventsNamed(parseSSEEvents(rec.String()), "stage")); got != 1 {
		t.Fatalf("expected the stage event to fire once, got %d", got)
	}

	// A status change on the same stage fires a second event.
	reader.stages[run.RunID] = []recordstore.Stage{{RunID: run.RunID, StageID: "s1", Name: "Build", Status: "SUCCESS"}}
	srv.pollRunLogOnce(context.Background(), rec, rec, run, &known, nil)
	if got := len(eventsNamed(parseSSEEvents(rec.String()), "stage")); got != 2 {
		t.Fatalf("expected a second stage event on status change, got %d", got)
	}
}

// TestRunLogStreamLoop_AlreadyStoppedRunStillObservesMarker opens a
// stream on a run that is already stopped, with no live tail attached
// (live is nil), and asserts the stream still emits end once the ticks
// channel delivers a poll that finds the marker set.
func TestRunLogStreamLoop_AlreadyStoppedRunStillObservesMarker(t *testing.T) {
	reader := newFakeRecordReader()
	result := "SUCCESS"
	run := recordstore.Run{
		RunID: "run-poll-4", Status: recordstore.StatusCompleted, Result: &result,
		Payload: json.RawMessage(`{"log_summary":{"finalized":true,"incomplete":false}}`),
	}
	reader.addRun(run)
	srv := runPollTestServer(reader)
	srv.deps.BlobStore = newRunLogTestStore(t)

	ticks := make(chan time.Time, 1)
	rec := &syncSSEWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		// live is nil: no tail was attached, matching a stream that
		// opens after the run already stopped.
		srv.runLogStreamLoop(ctx, rec, rec, run, map[string]string{}, ticks, nil, nil, newRunLogLiveAssembler(0, 1))
		close(done)
	}()

	ticks <- time.Now()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the stream to end")
	}
	ends := eventsNamed(parseSSEEvents(rec.String()), "end")
	if len(ends) != 1 {
		t.Fatalf("expected exactly one end event, got %d", len(ends))
	}
	var e runLogEndEvent
	if err := json.Unmarshal([]byte(ends[0].Data), &e); err != nil {
		t.Fatalf("decode end event: %v", err)
	}
	if e.Result != "SUCCESS" || !e.LogComplete {
		t.Fatalf("end event = %+v, want result=SUCCESS logComplete=true", e)
	}
}

// TestPollRunLogOnce_EmitsLinesPastWatermarkBeforeEnd proves the
// finalizing poll reads the blob store a last time. A lost last relay
// message shows no gap, so only that read emits its lines.
func TestPollRunLogOnce_EmitsLinesPastWatermarkBeforeEnd(t *testing.T) {
	reader := newFakeRecordReader()
	run := recordstore.Run{
		RunID: "run-poll-tail", Status: recordstore.StatusCompleted,
		Payload: json.RawMessage(`{"log_summary":{"finalized":true,"incomplete":false}}`),
	}
	reader.addRun(run)
	srv := runPollTestServer(reader)
	store := newRunLogTestStore(t)
	putRunLogConsole(t, store, run.RunID, []byte("a\nb\nc"))
	srv.deps.BlobStore = store
	rec := &syncSSEWriter{}
	known := map[string]string{}

	// The stream already emitted line 1, "a".
	if done := srv.pollRunLogOnce(context.Background(), rec, rec, run, &known, newRunLogLiveAssembler(2, 2)); !done {
		t.Fatal("expected end within one poll once the marker is set")
	}

	events := parseSSEEvents(rec.String())
	var got []runLogLineEvent
	for _, ev := range events {
		if ev.Event == "end" {
			break
		}
		if ev.Event != "line" {
			continue
		}
		var le runLogLineEvent
		if err := json.Unmarshal([]byte(ev.Data), &le); err != nil {
			t.Fatalf("decode line event: %v", err)
		}
		got = append(got, le)
	}
	want := []runLogLineEvent{{N: 2, Off: 2, Text: "b"}, {N: 3, Off: 4, Text: "c"}}
	if len(got) != len(want) {
		t.Fatalf("lines before end = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i].N != want[i].N || got[i].Off != want[i].Off || got[i].Text != want[i].Text {
			t.Fatalf("line %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if n := len(eventsNamed(events, "end")); n != 1 {
		t.Fatalf("end events = %d, want 1", n)
	}
}

// TestPollRunLogOnce_EndCarriesFirstErrorLineOfFinalizedLog proves end
// names the failure line that the build wrote after the stream opened.
// The meta event would still name the early word match.
func TestPollRunLogOnce_EndCarriesFirstErrorLineOfFinalizedLog(t *testing.T) {
	reader := newFakeRecordReader()
	run := recordstore.Run{
		RunID: "run-poll-first-error", Status: recordstore.StatusCompleted,
		Payload: json.RawMessage(`{"log_summary":{"finalized":true,"incomplete":false}}`),
	}
	reader.addRun(run)
	srv := runPollTestServer(reader)
	store := newRunLogTestStore(t)
	putRunLogConsole(t, store, run.RunID, []byte("step one\nerror-reporter built\nstep two\n--- FAIL: TestX (0.01s)\ndone"))
	srv.deps.BlobStore = store
	rec := &syncSSEWriter{}
	known := map[string]string{}

	stale := computeFirstErrorLine(splitRunLogLines([]byte("step one\nerror-reporter built\n"), nil))
	if stale != 2 {
		t.Fatalf("stale first error line = %d, want 2", stale)
	}

	// The stream already emitted lines 1 and 2, bytes 0 to 29.
	if done := srv.pollRunLogOnce(context.Background(), rec, rec, run, &known, newRunLogLiveAssembler(30, 3)); !done {
		t.Fatal("expected end within one poll once the marker is set")
	}

	ends := eventsNamed(parseSSEEvents(rec.String()), "end")
	if len(ends) != 1 {
		t.Fatalf("end events = %d, want 1", len(ends))
	}
	var end runLogEndEvent
	if err := json.Unmarshal([]byte(ends[0].Data), &end); err != nil {
		t.Fatalf("decode end event: %v", err)
	}
	if end.FirstErrorLine != 4 {
		t.Fatalf("end firstErrorLine = %d, want 4", end.FirstErrorLine)
	}
}

// TestPollRunLogOnce_EndOmitsFirstErrorLineWhenNoLineMatches proves the
// field is absent from the wire when no stored line is a failure line.
func TestPollRunLogOnce_EndOmitsFirstErrorLineWhenNoLineMatches(t *testing.T) {
	reader := newFakeRecordReader()
	run := recordstore.Run{
		RunID: "run-poll-no-error", Status: recordstore.StatusCompleted,
		Payload: json.RawMessage(`{"log_summary":{"finalized":true,"incomplete":false}}`),
	}
	reader.addRun(run)
	srv := runPollTestServer(reader)
	store := newRunLogTestStore(t)
	putRunLogConsole(t, store, run.RunID, []byte("all good\ndone"))
	srv.deps.BlobStore = store
	rec := &syncSSEWriter{}
	known := map[string]string{}

	if done := srv.pollRunLogOnce(context.Background(), rec, rec, run, &known, newRunLogLiveAssembler(0, 1)); !done {
		t.Fatal("expected end within one poll once the marker is set")
	}

	ends := eventsNamed(parseSSEEvents(rec.String()), "end")
	if len(ends) != 1 {
		t.Fatalf("end events = %d, want 1", len(ends))
	}
	if strings.Contains(ends[0].Data, "firstErrorLine") {
		t.Fatalf("end data carries firstErrorLine: %s", ends[0].Data)
	}
}

// failingRangeStore refuses every range read.
type failingRangeStore struct{ blob.Store }

func (failingRangeStore) NewRangeReader(context.Context, string, int64, int64) (io.ReadCloser, error) {
	return nil, errors.New("blob read failed")
}

// TestPollRunLogOnce_BlobReadFailureEndsWithoutEnd proves a failed last
// read ends the stream with no end event, so the client reconnects and
// replays the finalized log.
func TestPollRunLogOnce_BlobReadFailureEndsWithoutEnd(t *testing.T) {
	reader := newFakeRecordReader()
	run := recordstore.Run{
		RunID: "run-poll-fail", Status: recordstore.StatusCompleted,
		Payload: json.RawMessage(`{"log_summary":{"finalized":true,"incomplete":false}}`),
	}
	reader.addRun(run)
	srv := runPollTestServer(reader)
	srv.deps.BlobStore = failingRangeStore{Store: newRunLogTestStore(t)}
	rec := &syncSSEWriter{}
	known := map[string]string{}

	if done := srv.pollRunLogOnce(context.Background(), rec, rec, run, &known, newRunLogLiveAssembler(0, 1)); !done {
		t.Fatal("expected the stream to end")
	}
	if n := len(eventsNamed(parseSSEEvents(rec.String()), "end")); n != 0 {
		t.Fatalf("end events = %d, want 0", n)
	}
}

// triggerFailedRun returns a refused-trigger run with the given payload.
func triggerFailedRun(runID, payload string) recordstore.Run {
	result := recordstore.ResultTriggerFailed
	return recordstore.Run{
		RunID: runID, Status: recordstore.StatusCompleted, Result: &result,
		Payload: json.RawMessage(payload),
	}
}

// TestPollRunLogOnce_TriggerFailedEndsWithoutSummary proves a refused
// trigger ends the stream at its first poll. No writer sets its log
// summary, so the poll must not wait for one.
func TestPollRunLogOnce_TriggerFailedEndsWithoutSummary(t *testing.T) {
	run := triggerFailedRun("run-trigger-failed-1",
		`{"trigger_error":"trigger build t/j: HTTP 409: Conflict: the queue refused to schedule t/j","trigger_reason_code":"JOB_NOT_BUILDABLE"}`)
	reader := newFakeRecordReader()
	reader.addRun(run)
	srv := runPollTestServer(reader)
	rec := &syncSSEWriter{}
	known := map[string]string{}

	if done := srv.pollRunLogOnce(context.Background(), rec, rec, run, &known, nil); !done {
		t.Fatal("expected the stream to end on a TRIGGER_FAILED run")
	}
	events := parseSSEEvents(rec.String())
	if n := len(eventsNamed(events, "line")); n != 0 {
		t.Fatalf("line events = %d, want 0", n)
	}
	ends := eventsNamed(events, "end")
	if len(ends) != 1 {
		t.Fatalf("expected exactly one end event, got %d: %s", len(ends), rec.String())
	}
	var e runLogEndEvent
	if err := json.Unmarshal([]byte(ends[0].Data), &e); err != nil {
		t.Fatalf("decode end event: %v", err)
	}
	want := runLogEndEvent{
		Result: recordstore.ResultTriggerFailed, LogComplete: true,
		TriggerError:      "trigger build t/j: HTTP 409: Conflict: the queue refused to schedule t/j",
		TriggerReasonCode: "JOB_NOT_BUILDABLE",
	}
	if e != want {
		t.Fatalf("end event = %+v, want %+v", e, want)
	}
}

// TestPollRunLogOnce_TriggerFailedReadsNoBlob proves the branch reads no
// blob. A blob read would fail here and end the stream with no end event.
func TestPollRunLogOnce_TriggerFailedReadsNoBlob(t *testing.T) {
	run := triggerFailedRun("run-trigger-failed-2", `{"trigger_reason_code":"INVALID_KEY"}`)
	reader := newFakeRecordReader()
	reader.addRun(run)
	srv := runPollTestServer(reader)
	srv.deps.BlobStore = failingRangeStore{Store: newRunLogTestStore(t)}
	rec := &syncSSEWriter{}
	known := map[string]string{}

	if done := srv.pollRunLogOnce(context.Background(), rec, rec, run, &known, newRunLogLiveAssembler(0, 1)); !done {
		t.Fatal("expected the stream to end without a blob read")
	}
	if n := len(eventsNamed(parseSSEEvents(rec.String()), "end")); n != 1 {
		t.Fatalf("end events = %d, want 1", n)
	}
}

// TestPollRunLogOnce_QueuedRunEndsOnceMarkedTriggerFailed proves a
// follow of a queued run keeps polling, and ends once the claim-expiry
// sweep marks the row TRIGGER_FAILED. The accepted keys stay in the row.
func TestPollRunLogOnce_QueuedRunEndsOnceMarkedTriggerFailed(t *testing.T) {
	queued := recordstore.Run{
		RunID: "run-trigger-failed-3", Status: recordstore.StatusQueued,
		Payload: json.RawMessage(`{"accepted_at":"2026-12-14T00:00:00Z"}`),
	}
	reader := newFakeRecordReader()
	reader.addRun(queued)
	srv := runPollTestServer(reader)
	rec := &syncSSEWriter{}
	known := map[string]string{}

	if done := srv.pollRunLogOnce(context.Background(), rec, rec, queued, &known, nil); done {
		t.Fatal("expected no end while the run is queued")
	}

	expired := triggerFailedRun(queued.RunID, `{"accepted_at":"2026-12-14T00:00:00Z","trigger_reason_code":"CLAIM_EXPIRED"}`)
	reader.addRun(expired)

	if done := srv.pollRunLogOnce(context.Background(), rec, rec, queued, &known, nil); !done {
		t.Fatal("expected end once the row is marked TRIGGER_FAILED")
	}
	ends := eventsNamed(parseSSEEvents(rec.String()), "end")
	if len(ends) != 1 {
		t.Fatalf("expected exactly one end event, got %d", len(ends))
	}
	var e runLogEndEvent
	if err := json.Unmarshal([]byte(ends[0].Data), &e); err != nil {
		t.Fatalf("decode end event: %v", err)
	}
	if e.TriggerReasonCode != "CLAIM_EXPIRED" {
		t.Fatalf("triggerReasonCode = %q, want CLAIM_EXPIRED", e.TriggerReasonCode)
	}
}

// TestRunLogStreamLoop_TriggerFailedRunEndsAtFirstTick proves the stream
// loop ends a refused-trigger run on its first tick.
func TestRunLogStreamLoop_TriggerFailedRunEndsAtFirstTick(t *testing.T) {
	run := triggerFailedRun("run-trigger-failed-4", `{"trigger_reason_code":"JOB_NOT_FOUND"}`)
	reader := newFakeRecordReader()
	reader.addRun(run)
	srv := runPollTestServer(reader)
	srv.deps.BlobStore = failingRangeStore{Store: newRunLogTestStore(t)}

	ticks := make(chan time.Time, 1)
	rec := &syncSSEWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		srv.runLogStreamLoop(ctx, rec, rec, run, map[string]string{}, ticks, nil, nil, newRunLogLiveAssembler(0, 1))
		close(done)
	}()

	ticks <- time.Now()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the stream to end")
	}
	ends := eventsNamed(parseSSEEvents(rec.String()), "end")
	if len(ends) != 1 {
		t.Fatalf("expected exactly one end event, got %d", len(ends))
	}
	var e runLogEndEvent
	if err := json.Unmarshal([]byte(ends[0].Data), &e); err != nil {
		t.Fatalf("decode end event: %v", err)
	}
	if e.Result != recordstore.ResultTriggerFailed {
		t.Fatalf("end result = %q, want TRIGGER_FAILED", e.Result)
	}
}
