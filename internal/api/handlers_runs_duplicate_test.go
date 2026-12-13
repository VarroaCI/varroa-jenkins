package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// unbuiltDuplicatePayload is the payload that the recorder stores for a
// DUPLICATE run that never built: the accepted keys and a final, complete,
// empty log.
const unbuiltDuplicatePayload = `{"accepted_at":"2026-12-06T10:00:00Z","accepted_instance":"pod-a","log_summary":{"finalized":true}}`

// unbuiltDuplicateRun answers the record of a DUPLICATE run that never
// built. It holds no result, no build number, and no start time.
func unbuiltDuplicateRun(runID string) recordstore.Run {
	return recordstore.Run{
		RunID: runID, Tenant: "test-ns/ctrl-a", JobPath: "svc/main", Status: recordstore.StatusDuplicate,
		Payload: json.RawMessage(unbuiltDuplicatePayload),
	}
}

// TestGetRun_UnbuiltDuplicateReportsAFinalizedCompleteLog proves a
// DUPLICATE run that never built answers a finalized and complete log on
// both the HTTP path and the service path that get_run calls.
func TestGetRun_UnbuiltDuplicateReportsAFinalizedCompleteLog(t *testing.T) {
	reader := newFakeRecordReader()
	reader.runs["d1"] = unbuiltDuplicateRun("d1")
	srv := newRunFixtureServer(reader, nil)

	rec := doRunRequest(t, srv.handleGetRun, "/runs/d1", map[string]string{"run": "d1"}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s, want 200", rec.Code, rec.Body.String())
	}
	var detail map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if detail["logFinalized"] != true || detail["logComplete"] != true {
		t.Fatalf("logFinalized/logComplete = %v/%v, want true/true", detail["logFinalized"], detail["logComplete"])
	}

	out, serr := srv.GetRun(context.Background(), testClaims(), "d1")
	if serr != nil {
		t.Fatalf("GetRun: %v", serr)
	}
	if !out.LogFinalized || !out.LogComplete {
		t.Fatalf("GetRun logFinalized/logComplete = %v/%v, want true/true", out.LogFinalized, out.LogComplete)
	}
}

// TestRunLog_UnbuiltDuplicateEndsWithACompleteEmptyLog proves the log
// stream of a DUPLICATE run that never built opens with a complete, empty
// manifest. It sends end on its first poll, with no result and no
// incomplete reason.
func TestRunLog_UnbuiltDuplicateEndsWithACompleteEmptyLog(t *testing.T) {
	run := unbuiltDuplicateRun("d2")
	reader := newFakeRecordReader()
	reader.addRun(run)
	srv := newRunFixtureServer(reader, newRunLogTestStore(t))

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(150*time.Millisecond, cancel)
	opened := parseSSEEvents(doStreamRunLogRequest(ctx, srv, run.RunID, "").Body.String())
	metas := eventsNamed(opened, "meta")
	if len(metas) != 1 {
		t.Fatalf("meta events = %d, want 1: %+v", len(metas), opened)
	}
	var meta runLogMetaEvent
	if err := json.Unmarshal([]byte(metas[0].Data), &meta); err != nil {
		t.Fatalf("decode meta: %v", err)
	}
	if !meta.Complete || meta.ChunkCount != 0 || meta.ByteCount != 0 || meta.Status != recordstore.StatusDuplicate {
		t.Fatalf("meta = %+v, want a complete DUPLICATE log with no chunk", meta)
	}
	if n := len(eventsNamed(opened, "line")) + len(eventsNamed(opened, "gap")); n != 0 {
		t.Fatalf("line and gap events = %d, want 0", n)
	}

	ticks := make(chan time.Time, 1)
	ticks <- time.Now()
	rec := &syncSSEWriter{}
	done := make(chan struct{})
	go func() {
		srv.runLogStreamLoop(context.Background(), rec, rec, run, map[string]string{}, ticks, nil, nil, newRunLogLiveAssembler(0, 1))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for end on the first poll")
	}
	ends := eventsNamed(parseSSEEvents(rec.String()), "end")
	if len(ends) != 1 {
		t.Fatalf("end events = %d, want 1: %s", len(ends), rec.String())
	}
	var end runLogEndEvent
	if err := json.Unmarshal([]byte(ends[0].Data), &end); err != nil {
		t.Fatalf("decode end: %v", err)
	}
	if end != (runLogEndEvent{LogComplete: true}) {
		t.Fatalf("end = %+v, want no result, logComplete true, no reason, no first error line", end)
	}
}
