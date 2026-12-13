package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// TestGetRun_CarriesTheCanceller proves a cancelled run answers its
// canceller on both the HTTP path and the service path that get_run calls.
func TestGetRun_CarriesTheCanceller(t *testing.T) {
	aborted, canceller := "ABORTED", "alice@example.com"
	reader := newFakeRecordReader()
	reader.runs["r1"] = recordstore.Run{
		RunID: "r1", Tenant: "test-ns/ctrl-a", JobPath: "svc/main", Status: "COMPLETED",
		Result: &aborted, CancelledBy: &canceller,
	}
	srv := newRunFixtureServer(reader, nil)

	rec := doRunRequest(t, srv.handleGetRun, "/runs/r1", map[string]string{"run": "r1"}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s, want 200", rec.Code, rec.Body.String())
	}
	var detail map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if detail["cancelledBy"] != canceller {
		t.Fatalf("cancelledBy = %v, want %s", detail["cancelledBy"], canceller)
	}

	out, serr := srv.GetRun(context.Background(), testClaims(), "r1")
	if serr != nil {
		t.Fatalf("GetRun: %v", serr)
	}
	if out.CancelledBy != canceller {
		t.Fatalf("GetRun cancelledBy = %q, want %s", out.CancelledBy, canceller)
	}
}

// TestGetRun_OmitsTheCancellerWhenAbsent proves a run that no Varroa
// cancel stopped answers no cancelledBy key.
func TestGetRun_OmitsTheCancellerWhenAbsent(t *testing.T) {
	aborted := "ABORTED"
	reader := newFakeRecordReader()
	reader.runs["r2"] = recordstore.Run{
		RunID: "r2", Tenant: "test-ns/ctrl-a", JobPath: "svc/main", Status: "COMPLETED", Result: &aborted,
	}
	srv := newRunFixtureServer(reader, nil)

	rec := doRunRequest(t, srv.handleGetRun, "/runs/r2", map[string]string{"run": "r2"}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s, want 200", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "cancelledBy") {
		t.Fatalf("body = %s, want no cancelledBy", rec.Body.String())
	}
}

// TestGetRun_UnreadableRunHidesTheCanceller proves the canceller takes the
// run read check: a run of another tenant answers 404 and no name.
func TestGetRun_UnreadableRunHidesTheCanceller(t *testing.T) {
	aborted, canceller := "ABORTED", "alice@example.com"
	reader := newFakeRecordReader()
	reader.runs["r3"] = recordstore.Run{
		RunID: "r3", Tenant: "other-ns/ctrl-b", JobPath: "svc/main", Status: "COMPLETED",
		Result: &aborted, CancelledBy: &canceller,
	}
	srv := newRunFixtureServer(reader, nil)

	rec := doRunRequest(t, srv.handleGetRun, "/runs/r3", map[string]string{"run": "r3"}, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, body = %s, want 404", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), canceller) {
		t.Fatalf("body = %s, want no canceller for an unreadable run", rec.Body.String())
	}
}

// queuedCancelPayload is the payload that the recorder stores for a run that
// a queued cancel ended: the accepted keys and a final, complete, empty log.
const queuedCancelPayload = `{"accepted_at":"2026-12-06T10:00:00Z","accepted_instance":"pod-a","log_summary":{"finalized":true}}`

// TestGetRun_QueuedCancelReportsAFinalizedCompleteLog proves a run that a
// queued cancel ended answers a finalized and complete log on both the HTTP
// path and the service path that get_run calls.
func TestGetRun_QueuedCancelReportsAFinalizedCompleteLog(t *testing.T) {
	aborted := "ABORTED"
	reader := newFakeRecordReader()
	reader.runs["r5"] = recordstore.Run{
		RunID: "r5", Tenant: "test-ns/ctrl-a", JobPath: "svc/main", Status: "COMPLETED",
		Result: &aborted, Payload: json.RawMessage(queuedCancelPayload),
	}
	srv := newRunFixtureServer(reader, nil)

	rec := doRunRequest(t, srv.handleGetRun, "/runs/r5", map[string]string{"run": "r5"}, nil)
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

	out, serr := srv.GetRun(context.Background(), testClaims(), "r5")
	if serr != nil {
		t.Fatalf("GetRun: %v", serr)
	}
	if !out.LogFinalized || !out.LogComplete {
		t.Fatalf("GetRun logFinalized/logComplete = %v/%v, want true/true", out.LogFinalized, out.LogComplete)
	}
}

// TestRunLog_QueuedCancelEndsWithACompleteEmptyLog proves the log stream of
// a run that a queued cancel ended opens with a complete, empty manifest and
// sends end on its first poll, with the result ABORTED and no incomplete
// reason.
func TestRunLog_QueuedCancelEndsWithACompleteEmptyLog(t *testing.T) {
	aborted := "ABORTED"
	run := recordstore.Run{
		RunID: "r6", Tenant: "test-ns/ctrl-a", JobPath: "svc/main", Status: "COMPLETED",
		Result: &aborted, Payload: json.RawMessage(queuedCancelPayload),
	}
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
	if !meta.Complete || meta.ChunkCount != 0 || meta.ByteCount != 0 || len(meta.MissingSeq) != 0 {
		t.Fatalf("meta = %+v, want a complete log with no chunk", meta)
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
	if end != (runLogEndEvent{Result: "ABORTED", LogComplete: true}) {
		t.Fatalf("end = %+v, want result ABORTED, logComplete true, no reason, no first error line", end)
	}
}

// TestRunLinkCarriesNoCanceller proves an upstream or downstream link
// answers no canceller, so a link to another tenant's run cannot name one.
func TestRunLinkCarriesNoCanceller(t *testing.T) {
	aborted, canceller := "ABORTED", "alice@example.com"
	link := runLinkFromRun(recordstore.Run{
		RunID: "r4", Tenant: "other-ns/ctrl-b", JobPath: "svc/main", Status: "COMPLETED",
		Result: &aborted, CancelledBy: &canceller,
	})
	b, err := json.Marshal(link)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(b), canceller) {
		t.Fatalf("link = %s, want no canceller", b)
	}
}
