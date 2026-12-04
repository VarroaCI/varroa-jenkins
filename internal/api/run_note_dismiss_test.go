package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

func init() {
	registerContractCases(
		contractCase{
			Name:       "dismissRunNote-recordStoreDisabled",
			Method:     "POST",
			Path:       "/api/v1/runs/0190a1f0-0000-7000-8000-000000000001/notes/0190a1f0-0000-7000-8000-000000000002/dismiss",
			Claims:     adminClaims,
			WantStatus: http.StatusServiceUnavailable,
		},
		contractCase{
			Name:       "restoreRunNote-recordStoreDisabled",
			Method:     "DELETE",
			Path:       "/api/v1/runs/0190a1f0-0000-7000-8000-000000000001/notes/0190a1f0-0000-7000-8000-000000000002/dismiss",
			Claims:     adminClaims,
			WantStatus: http.StatusServiceUnavailable,
		},
	)
}

// dismissNotePath is the spec path of the note dismiss route pair.
const dismissNotePath = "/api/v1/runs/{run}/notes/{note}/dismiss"

// testNoteID is a valid note id for the note dismiss tests.
var testNoteID = uuid.Must(uuid.NewV7()).String()

// fakeRunNoteDismisser records each request and answers resp, or err.
type fakeRunNoteDismisser struct {
	reqs []recordstore.RunNoteDismissRequest
	resp recordstore.RunNoteDismissResponse
	err  error
}

func (f *fakeRunNoteDismisser) DismissNote(_ context.Context,
	req recordstore.RunNoteDismissRequest) (recordstore.RunNoteDismissResponse, error) {
	f.reqs = append(f.reqs, req)
	return f.resp, f.err
}

// noteDismissTestServer answers a write test server whose reader holds one
// run r1 of the fixture tenant, with a fake note dismisser and a recording
// activity sink.
func noteDismissTestServer(verbs []string, d *fakeRunNoteDismisser) (*Server, *fakeActivitySink) {
	reader := newFakeRecordReader()
	failure := "FAILURE"
	build := int64(7)
	reader.runs["r1"] = recordstore.Run{
		RunID: "r1", Cluster: "core", Namespace: "test-ns", Cell: "ci", Tenant: "test-ns/ci",
		JobPath: "svc/main", Status: "COMPLETED", Result: &failure, BuildNumber: &build,
	}
	srv := writeTestServerWithVerbs(reader, nil, verbs)
	sink := &fakeActivitySink{}
	srv.deps.RunNoteDismisser = d
	srv.deps.ActivityPublisher = sink
	return srv, sink
}

// serveNoteDismiss sends POST, or DELETE when restore is set, on
// /runs/{run}/notes/{note}/dismiss.
func serveNoteDismiss(srv *Server, runID, noteID string, restore bool) *httptest.ResponseRecorder {
	req := doWriteRequest("/runs/"+runID+"/notes/"+noteID+"/dismiss",
		map[string]string{"run": runID, "note": noteID}, testClaims(), nil)
	rec := httptest.NewRecorder()
	if restore {
		req.Method = http.MethodDelete
		srv.handleRestoreRunNote(rec, req)
	} else {
		srv.handleDismissRunNote(rec, req)
	}
	return rec
}

// TestDismissRunNoteSendsTheActorAndPublishesOneEvent asserts a dismiss by a
// writer reaches the recorder with the caller as the actor, answers the
// stored note with its record, and writes one activity event on the run's
// cell.
func TestDismissRunNoteSendsTheActorAndPublishesOneEvent(t *testing.T) {
	t.Parallel()
	body := "held"
	stored := recordstore.RunNote{ID: uuid.Must(uuid.Parse(testNoteID)), Cluster: "core", Tenant: "test-ns/ci",
		JobPath: "svc/main", Principal: "u", Body: body}
	by := "u"
	stored.DismissedBy = &by
	at := stored.CreatedAt
	stored.DismissedAt = &at
	d := &fakeRunNoteDismisser{resp: recordstore.RunNoteDismissResponse{Changed: true, Note: &stored}}
	srv, sink := noteDismissTestServer([]string{"read", "write"}, d)

	rec := serveNoteDismiss(srv, "r1", testNoteID, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s, want 200", rec.Code, rec.Body.String())
	}
	assertSpecStatus(t, rec, http.MethodPost, dismissNotePath)
	var note runNoteJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &note); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if note.ID != testNoteID || note.Dismissal == nil || note.Dismissal.Actor != "u" {
		t.Fatalf("note = %+v, want the note dismissed by u", note)
	}
	if len(d.reqs) != 1 || d.reqs[0].RunID != "r1" || d.reqs[0].NoteID != testNoteID || d.reqs[0].Actor != "u" || d.reqs[0].Restore {
		t.Fatalf("requests = %+v, want one dismiss of the note on r1 by u", d.reqs)
	}
	if len(sink.events) != 1 {
		t.Fatalf("events = %d, want 1", len(sink.events))
	}
	e := sink.events[0]
	if e.Type != NoteDismissedType || e.Source != "user" || e.Actor != "u" || e.Cluster != "core" ||
		e.Namespace != "test-ns" || e.Controller != "ci" || e.ItemPath != "svc/main" || e.BuildNumber != 7 {
		t.Fatalf("event = %+v, want a note dismiss event on the run's cell", e)
	}
}

// TestRestoreRunNotePublishesTheRestoreEvent asserts a restore sends Restore
// and writes one restore event. A restore that changes nothing writes none.
func TestRestoreRunNotePublishesTheRestoreEvent(t *testing.T) {
	t.Parallel()
	d := &fakeRunNoteDismisser{resp: recordstore.RunNoteDismissResponse{Changed: true,
		Note: &recordstore.RunNote{ID: uuid.Must(uuid.Parse(testNoteID))}}}
	srv, sink := noteDismissTestServer([]string{"read", "write"}, d)

	rec := serveNoteDismiss(srv, "r1", testNoteID, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s, want 200", rec.Code, rec.Body.String())
	}
	assertSpecStatus(t, rec, http.MethodDelete, dismissNotePath)
	if len(d.reqs) != 1 || !d.reqs[0].Restore {
		t.Fatalf("requests = %+v, want one restore", d.reqs)
	}
	if len(sink.events) != 1 || sink.events[0].Type != NoteRestoredType {
		t.Fatalf("events = %+v, want one restore event", sink.events)
	}

	d.resp = recordstore.RunNoteDismissResponse{Note: &recordstore.RunNote{ID: uuid.Must(uuid.Parse(testNoteID))}}
	if rec := serveNoteDismiss(srv, "r1", testNoteID, true); rec.Code != http.StatusOK {
		t.Fatalf("repeat status = %d, want 200", rec.Code)
	}
	if len(sink.events) != 1 {
		t.Fatalf("events = %d after a repeat, want 1", len(sink.events))
	}
}

// TestDismissRunNoteRefusals asserts each refusal, and that a refused call
// sends no request to the recorder where the BFF refuses first.
func TestDismissRunNoteRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		verbs    []string
		runID    string
		noteID   string
		dismiss  *fakeRunNoteDismisser
		nilDeps  bool
		want     int
		wantSent int
	}{
		{name: "reader without write", verbs: []string{"read"}, runID: "r1", noteID: testNoteID, want: http.StatusForbidden},
		{name: "unknown run", verbs: []string{"read", "write"}, runID: "nope", noteID: testNoteID, want: http.StatusNotFound},
		{name: "bad note id", verbs: []string{"read", "write"}, runID: "r1", noteID: "nope", want: http.StatusNotFound},
		{name: "no dismisser", verbs: []string{"read", "write"}, runID: "r1", noteID: testNoteID, nilDeps: true,
			want: http.StatusServiceUnavailable},
		{name: "recorder not_found", verbs: []string{"read", "write"}, runID: "r1", noteID: testNoteID,
			dismiss: &fakeRunNoteDismisser{resp: recordstore.RunNoteDismissResponse{Error: recordstore.RunNoteDismissErrNotFound}},
			want:    http.StatusNotFound, wantSent: 1},
		{name: "recorder fault", verbs: []string{"read", "write"}, runID: "r1", noteID: testNoteID,
			dismiss: &fakeRunNoteDismisser{err: errors.New("timeout")}, want: http.StatusServiceUnavailable, wantSent: 1},
		{name: "recorder refusal without a note", verbs: []string{"read", "write"}, runID: "r1", noteID: testNoteID,
			dismiss: &fakeRunNoteDismisser{resp: recordstore.RunNoteDismissResponse{Error: recordstore.RunNoteDismissErrInternal}},
			want:    http.StatusServiceUnavailable, wantSent: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := tc.dismiss
			if d == nil {
				d = &fakeRunNoteDismisser{}
			}
			srv, sink := noteDismissTestServer(tc.verbs, d)
			if tc.nilDeps {
				srv.deps.RunNoteDismisser = nil
			}
			rec := serveNoteDismiss(srv, tc.runID, tc.noteID, false)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, body = %s, want %d", rec.Code, rec.Body.String(), tc.want)
			}
			assertSpecStatus(t, rec, http.MethodPost, dismissNotePath)
			if len(d.reqs) != tc.wantSent {
				t.Fatalf("sent %d requests, want %d", len(d.reqs), tc.wantSent)
			}
			if len(sink.events) != 0 {
				t.Fatalf("events = %+v, want none", sink.events)
			}
		})
	}
}

// TestDismissRunNoteUnchangedWritesNoEvent asserts a dismiss that changed
// nothing answers the note with 200 and publishes no event.
func TestDismissRunNoteUnchangedWritesNoEvent(t *testing.T) {
	t.Parallel()
	d := &fakeRunNoteDismisser{resp: recordstore.RunNoteDismissResponse{Changed: false,
		Note: &recordstore.RunNote{ID: uuid.Must(uuid.Parse(testNoteID))}}}
	srv, sink := noteDismissTestServer([]string{"read", "write"}, d)

	rec := serveNoteDismiss(srv, "r1", testNoteID, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s, want 200", rec.Code, rec.Body.String())
	}
	if len(d.reqs) != 1 {
		t.Fatalf("sent %d requests, want 1", len(d.reqs))
	}
	if len(sink.events) != 0 {
		t.Fatalf("events = %+v, want none", sink.events)
	}
}
