package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

func init() {
	registerContractCases(
		contractCase{
			Name:       "dismissRunFailure-recordStoreDisabled",
			Method:     "POST",
			Path:       "/api/v1/runs/0190a1f0-0000-7000-8000-000000000001/dismiss",
			Claims:     adminClaims,
			WantStatus: http.StatusServiceUnavailable,
		},
		contractCase{
			Name:       "restoreRunFailure-recordStoreDisabled",
			Method:     "DELETE",
			Path:       "/api/v1/runs/0190a1f0-0000-7000-8000-000000000001/dismiss",
			Claims:     adminClaims,
			WantStatus: http.StatusServiceUnavailable,
		},
	)
}

// dismissPath is the spec path of the dismiss route pair.
const dismissPath = "/api/v1/runs/{run}/dismiss"

// fakeRunDismisser records each request and answers resp, or err.
type fakeRunDismisser struct {
	reqs []recordstore.RunDismissRequest
	resp recordstore.RunDismissResponse
	err  error
}

func (f *fakeRunDismisser) DismissRun(_ context.Context, req recordstore.RunDismissRequest) (recordstore.RunDismissResponse, error) {
	f.reqs = append(f.reqs, req)
	return f.resp, f.err
}

// dismissTestServer answers a write test server whose reader holds one
// FAILURE run r1 of the fixture tenant, with a fake dismisser and a
// recording activity sink.
func dismissTestServer(verbs []string, d *fakeRunDismisser) (*Server, *fakeActivitySink) {
	reader := newFakeRecordReader()
	failure := "FAILURE"
	build := int64(7)
	reader.runs["r1"] = recordstore.Run{
		RunID: "r1", Cluster: "core", Namespace: "test-ns", Cell: "ci", Tenant: "test-ns/ci",
		JobPath: "svc/main", Status: "COMPLETED", Result: &failure, BuildNumber: &build,
	}
	srv := writeTestServerWithVerbs(reader, nil, verbs)
	sink := &fakeActivitySink{}
	srv.deps.RunDismisser = d
	srv.deps.ActivityPublisher = sink
	return srv, sink
}

// serveDismiss sends POST, or DELETE when restore is set, on
// /runs/{run}/dismiss.
func serveDismiss(srv *Server, runID string, restore bool) *httptest.ResponseRecorder {
	req := doWriteRequest("/runs/"+runID+"/dismiss", map[string]string{"run": runID}, testClaims(), nil)
	rec := httptest.NewRecorder()
	if restore {
		req.Method = http.MethodDelete
		srv.handleRestoreRun(rec, req)
	} else {
		srv.handleDismissRun(rec, req)
	}
	return rec
}

// TestDismissRunSendsTheActorAndPublishesOneEvent asserts a dismiss by a
// writer reaches the recorder with the caller as the actor, answers the
// stored record, and writes one activity event on the run's cell.
func TestDismissRunSendsTheActorAndPublishesOneEvent(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	d := &fakeRunDismisser{resp: recordstore.RunDismissResponse{Changed: true, DismissedBy: "u", DismissedAt: &at}}
	srv, sink := dismissTestServer([]string{"read", "write"}, d)

	rec := serveDismiss(srv, "r1", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s, want 200", rec.Code, rec.Body.String())
	}
	assertSpecStatus(t, rec, http.MethodPost, dismissPath)
	var state RunDismissState
	if err := json.Unmarshal(rec.Body.Bytes(), &state); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if state.RunID != "r1" || state.Dismissal == nil || state.Dismissal.Actor != "u" || !state.Dismissal.At.Equal(at) {
		t.Fatalf("state = %+v, want r1 dismissed by u", state)
	}
	if len(d.reqs) != 1 || d.reqs[0].RunID != "r1" || d.reqs[0].Actor != "u" || d.reqs[0].Restore {
		t.Fatalf("requests = %+v, want one dismiss of r1 by u", d.reqs)
	}
	if len(sink.events) != 1 {
		t.Fatalf("events = %d, want 1", len(sink.events))
	}
	e := sink.events[0]
	if e.Type != FailureDismissedType || e.Source != "user" || e.Actor != "u" || e.Cluster != "core" ||
		e.Namespace != "test-ns" || e.Controller != "ci" || e.ItemPath != "svc/main" || e.BuildNumber != 7 {
		t.Fatalf("event = %+v, want a dismiss event on the run's cell", e)
	}
}

// TestRestoreRunPublishesTheRestoreEvent asserts a restore sends Restore
// and writes one restore event. A restore that changes nothing writes none.
func TestRestoreRunPublishesTheRestoreEvent(t *testing.T) {
	t.Parallel()
	d := &fakeRunDismisser{resp: recordstore.RunDismissResponse{Changed: true}}
	srv, sink := dismissTestServer([]string{"read", "write"}, d)

	rec := serveDismiss(srv, "r1", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s, want 200", rec.Code, rec.Body.String())
	}
	assertSpecStatus(t, rec, http.MethodDelete, dismissPath)
	if len(d.reqs) != 1 || !d.reqs[0].Restore {
		t.Fatalf("requests = %+v, want one restore", d.reqs)
	}
	if len(sink.events) != 1 || sink.events[0].Type != FailureRestoredType {
		t.Fatalf("events = %+v, want one restore event", sink.events)
	}

	d.resp = recordstore.RunDismissResponse{}
	if rec := serveDismiss(srv, "r1", true); rec.Code != http.StatusOK {
		t.Fatalf("repeat status = %d, want 200", rec.Code)
	}
	if len(sink.events) != 1 {
		t.Fatalf("events = %d after a repeat, want 1", len(sink.events))
	}
}

// TestDismissRunRefusals asserts each refusal and that a refused call sends
// no request to the recorder where the BFF refuses first.
func TestDismissRunRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		verbs    []string
		runID    string
		result   string
		dismiss  *fakeRunDismisser
		nilDeps  bool
		want     int
		wantSent int
	}{
		{name: "reader without write", verbs: []string{"read"}, runID: "r1", want: http.StatusForbidden},
		{name: "unknown run", verbs: []string{"read", "write"}, runID: "nope", want: http.StatusNotFound},
		{name: "passed run", verbs: []string{"read", "write"}, runID: "r1", result: "SUCCESS", want: http.StatusConflict},
		{name: "no dismisser", verbs: []string{"read", "write"}, runID: "r1", nilDeps: true, want: http.StatusServiceUnavailable},
		{name: "no responder", verbs: []string{"read", "write"}, runID: "r1",
			dismiss: &fakeRunDismisser{err: ErrRunDismissNotDelivered}, want: http.StatusServiceUnavailable, wantSent: 1},
		{name: "recorder not_failed", verbs: []string{"read", "write"}, runID: "r1",
			dismiss: &fakeRunDismisser{resp: recordstore.RunDismissResponse{Error: recordstore.RunDismissErrNotFailed}},
			want:    http.StatusConflict, wantSent: 1},
		{name: "recorder not_found", verbs: []string{"read", "write"}, runID: "r1",
			dismiss: &fakeRunDismisser{resp: recordstore.RunDismissResponse{Error: recordstore.RunDismissErrNotFound}},
			want:    http.StatusNotFound, wantSent: 1},
		{name: "recorder fault", verbs: []string{"read", "write"}, runID: "r1",
			dismiss: &fakeRunDismisser{err: errors.New("timeout")}, want: http.StatusServiceUnavailable, wantSent: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := tc.dismiss
			if d == nil {
				d = &fakeRunDismisser{}
			}
			srv, sink := dismissTestServer(tc.verbs, d)
			if tc.result != "" {
				reader := srv.deps.RecordStore.(*fakeRecordReader)
				run := reader.runs["r1"]
				run.Result = &tc.result
				reader.runs["r1"] = run
			}
			if tc.nilDeps {
				srv.deps.RunDismisser = nil
			}
			rec := serveDismiss(srv, tc.runID, false)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, body = %s, want %d", rec.Code, rec.Body.String(), tc.want)
			}
			assertSpecStatus(t, rec, http.MethodPost, dismissPath)
			if len(d.reqs) != tc.wantSent {
				t.Fatalf("sent %d requests, want %d", len(d.reqs), tc.wantSent)
			}
			if len(sink.events) != 0 {
				t.Fatalf("events = %+v, want none", sink.events)
			}
		})
	}
}

// TestRunDetailCarriesTheDismissal asserts the run detail answers the
// stored record, and leaves the key out for a run that holds none.
func TestRunDetailCarriesTheDismissal(t *testing.T) {
	t.Parallel()
	failure, actor := "FAILURE", "alice"
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	run := recordstore.Run{RunID: "r1", Tenant: "test-ns/ci", JobPath: "svc/main", Status: "COMPLETED", Result: &failure}
	if d := buildRunDetail(run, nil, "", ""); d.Dismissal != nil {
		t.Fatalf("dismissal = %+v, want none", d.Dismissal)
	}
	run.DismissedBy, run.DismissedAt = &actor, &at
	d := buildRunDetail(run, nil, "", "")
	if d.Dismissal == nil || d.Dismissal.Actor != "alice" || !d.Dismissal.At.Equal(at) {
		t.Fatalf("dismissal = %+v, want alice", d.Dismissal)
	}
}
