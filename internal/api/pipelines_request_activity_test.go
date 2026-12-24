package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// requestRun is run r1 of the fixture controller tenant test-ns/ci, on the
// controller test-ns/ci of the cluster core.
func requestRun(status string) recordstore.Run {
	seven := int64(7)
	return recordstore.Run{
		RunID: "r1", Cluster: "core", Namespace: "test-ns", Cell: "ci",
		Tenant: "test-ns/ci", JobPath: "svc/main", Status: status, BuildNumber: &seven,
	}
}

// runIDOf decodes the run identifier of a 202 run action answer.
func runIDOf(t *testing.T, body []byte) string {
	t.Helper()
	var resp runActionResponse
	if err := json.Unmarshal(body, &resp); err != nil || resp.RunID == "" {
		t.Fatalf("decode run answer %s: %v", body, err)
	}
	return resp.RunID
}

// scanIDOf decodes the scan identifier of a 202 scan answer.
func scanIDOf(t *testing.T, body []byte) string {
	t.Helper()
	var resp scanRequestedResponse
	if err := json.Unmarshal(body, &resp); err != nil || resp.ScanID == "" {
		t.Fatalf("decode scan answer %s: %v", body, err)
	}
	return resp.ScanID
}

// serveRun posts an empty body to one run route of r1 and answers the
// recorder.
func serveRun(path string, h func(http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h(rec, doWriteRequest(path, map[string]string{"run": "r1"}, testClaims(), nil))
	return rec
}

// TestPipelineRequestRoutesPublishTheRequestEvent asserts that each request
// route writes one request event with source user, the caller as actor, and
// the namespace and controller that the command reached.
func TestPipelineRequestRoutesPublishTheRequestEvent(t *testing.T) {
	cases := []struct {
		name        string
		setup       func(t *testing.T) (*Server, *fakeTriggerTransport)
		call        func(t *testing.T, srv *Server) *httptest.ResponseRecorder
		wantType    string
		wantMessage func(t *testing.T, body []byte) string
	}{
		{
			name: "run",
			setup: func(t *testing.T) (*Server, *fakeTriggerTransport) {
				mt := &fakeTriggerTransport{}
				return writeTestServer(newFakeRecordReader(), mt), mt
			},
			call: func(t *testing.T, srv *Server) *httptest.ResponseRecorder {
				return postCreateRun(t, srv, createRunRequest{})
			},
			wantType: activity.RunRequestedType,
			wantMessage: func(t *testing.T, body []byte) string {
				return "Pipeline run requested for svc/main (run " + runIDOf(t, body) + ")"
			},
		},
		{
			name: "rerun",
			setup: func(t *testing.T) (*Server, *fakeTriggerTransport) {
				reader := newFakeRecordReader()
				reader.runs["r1"] = requestRun(recordstore.StatusCompleted)
				mt := &fakeTriggerTransport{}
				return writeTestServer(reader, mt), mt
			},
			call: func(t *testing.T, srv *Server) *httptest.ResponseRecorder {
				return serveRun("/runs/r1/rerun", srv.handleRerunRun)
			},
			wantType: activity.RunRequestedType,
			wantMessage: func(t *testing.T, body []byte) string {
				return "Rerun of run r1 requested for svc/main (run " + runIDOf(t, body) + ")"
			},
		},
		{
			name: "cancel",
			setup: func(t *testing.T) (*Server, *fakeTriggerTransport) {
				reader := newFakeRecordReader()
				reader.runs["r1"] = requestRun("RUNNING")
				mt := &fakeTriggerTransport{}
				return writeTestServer(reader, mt), mt
			},
			call: func(t *testing.T, srv *Server) *httptest.ResponseRecorder {
				return serveRun("/runs/r1/cancel", srv.handleCancelRun)
			},
			wantType:    activity.RunCancelRequestedType,
			wantMessage: func(t *testing.T, body []byte) string { return "Cancel of run r1 requested" },
		},
		{
			name: "replay",
			setup: func(t *testing.T) (*Server, *fakeTriggerTransport) {
				srv, reader, mt := replayFixture(t, []string{"read", "write"})
				run := reader.runs[scriptRunID]
				run.Cluster, run.Namespace, run.Cell = "core", "test-ns", "ci"
				reader.runs[scriptRunID] = run
				return srv, mt
			},
			call: func(t *testing.T, srv *Server) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				srv.handleReplayRun(rec, doWriteRequest("/runs/"+scriptRunID+"/replay",
					map[string]string{"run": scriptRunID}, testClaims(), replayRunRequest{Script: "echo 'edited'"}))
				return rec
			},
			wantType: activity.RunReplayRequestedType,
			wantMessage: func(t *testing.T, body []byte) string {
				return "Replay of run " + scriptRunID + " requested (run " + runIDOf(t, body) + ")"
			},
		},
		{
			name: "restart",
			setup: func(t *testing.T) (*Server, *fakeTriggerTransport) {
				srv, reader, mt := restartFixture(t, []string{"read", "write"}, []string{"build", "deploy"})
				run := reader.runs[scriptRunID]
				run.Namespace = "test-ns"
				reader.runs[scriptRunID] = run
				return srv, mt
			},
			call: func(t *testing.T, srv *Server) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				srv.handleRestartRun(rec, doWriteRequest("/runs/"+scriptRunID+"/restart",
					map[string]string{"run": scriptRunID}, testClaims(), restartRunRequest{Stage: "deploy"}))
				return rec
			},
			wantType: activity.RunRestartRequestedType,
			wantMessage: func(t *testing.T, body []byte) string {
				return "Restart of run " + scriptRunID + " requested (run " + runIDOf(t, body) + ")"
			},
		},
		{
			name: "scan",
			setup: func(t *testing.T) (*Server, *fakeTriggerTransport) {
				mt := &fakeTriggerTransport{}
				return writeTestServer(newFakeRecordReader(), mt), mt
			},
			call: func(t *testing.T, srv *Server) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				srv.handleScanMultibranch(rec, doWriteRequest("/pipelines/ci/jobs/svc/main/scan",
					map[string]string{"tenant": "ci", "job": "svc/main"}, testClaims(), scanMultibranchRequest{}))
				return rec
			},
			wantType: activity.BranchScanRequestedType,
			wantMessage: func(t *testing.T, body []byte) string {
				return "Scan of svc/main requested (scan " + scanIDOf(t, body) + ")"
			},
		},
		{
			name: "proceed",
			setup: func(t *testing.T) (*Server, *fakeTriggerTransport) {
				mt := &fakeTriggerTransport{}
				return runInputServer(t, mt, []string{"read", "write"}), mt
			},
			call: func(t *testing.T, srv *Server) *httptest.ResponseRecorder {
				return postRunInput(srv, "r1", "in-1", "proceed", testClaims(), proceedRunInputRequest{})
			},
			wantType:    activity.RunInputProceededType,
			wantMessage: func(t *testing.T, body []byte) string { return "Run r1 input in-1 proceed requested" },
		},
		{
			name: "abort",
			setup: func(t *testing.T) (*Server, *fakeTriggerTransport) {
				mt := &fakeTriggerTransport{}
				return runInputServer(t, mt, []string{"read", "write"}), mt
			},
			call: func(t *testing.T, srv *Server) *httptest.ResponseRecorder {
				return postRunInput(srv, "r1", "in-1", "abort", testClaims(), nil)
			},
			wantType:    activity.RunInputAbortedType,
			wantMessage: func(t *testing.T, body []byte) string { return "Run r1 input in-1 abort requested" },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, mt := tc.setup(t)
			sink := &recordingActivitySink{}
			srv.deps.ActivityPublisher = sink
			rec := tc.call(t, srv)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("status = %d, body = %s, want 202", rec.Code, rec.Body.String())
			}
			calls := mt.calls()
			if len(calls) != 1 || calls[0].ns == "" || calls[0].name == "" {
				t.Fatalf("commands = %+v, want one command to a named controller", calls)
			}
			if len(sink.events) != 1 {
				t.Fatalf("published %d events, want 1", len(sink.events))
			}
			want := activity.Event{
				Type: tc.wantType, Message: tc.wantMessage(t, rec.Body.Bytes()),
				Source: "user", Actor: ActorFrom(testClaims()), Severity: "info",
				Cluster: "core", Namespace: calls[0].ns, Controller: calls[0].name, ItemPath: "svc/main",
			}
			if got := sink.events[0]; !reflect.DeepEqual(got, want) {
				t.Fatalf("event = %+v, want %+v", got, want)
			}
		})
	}
}

// TestPipelineRequestRoutesPublishTheServiceEvent asserts that the route of
// a request publishes the event that its service builds, plus the three
// caller fields.
func TestPipelineRequestRoutesPublishTheServiceEvent(t *testing.T) {
	cases := []struct {
		name    string
		service func(srv *Server) (RequestTarget, *ServiceError)
		call    func(srv *Server) *httptest.ResponseRecorder
	}{
		{
			name: "cancel",
			service: func(srv *Server) (RequestTarget, *ServiceError) {
				return srv.CancelRun(context.Background(), testClaims(), "r1")
			},
			call: func(srv *Server) *httptest.ResponseRecorder {
				return serveRun("/runs/r1/cancel", srv.handleCancelRun)
			},
		},
		{
			name: "proceed",
			service: func(srv *Server) (RequestTarget, *ServiceError) {
				return srv.ProceedRunInput(context.Background(), testClaims(), "r1", "in-1", nil)
			},
			call: func(srv *Server) *httptest.ResponseRecorder {
				return postRunInput(srv, "r1", "in-1", "proceed", testClaims(), nil)
			},
		},
		{
			name: "abort",
			service: func(srv *Server) (RequestTarget, *ServiceError) {
				return srv.AbortRunInput(context.Background(), testClaims(), "r1", "in-1")
			},
			call: func(srv *Server) *httptest.ResponseRecorder {
				return postRunInput(srv, "r1", "in-1", "abort", testClaims(), nil)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reader := newFakeRecordReader()
			reader.runs["r1"] = requestRun("RUNNING")
			srv := writeTestServer(reader, &fakeTriggerTransport{})
			target, serr := tc.service(srv)
			if serr != nil {
				t.Fatalf("service: %v", serr)
			}
			want := target.Event()
			want.Source, want.Actor, want.Severity = "user", ActorFrom(testClaims()), "info"

			sink := &recordingActivitySink{}
			srv.deps.ActivityPublisher = sink
			if rec := tc.call(srv); rec.Code != http.StatusAccepted {
				t.Fatalf("status = %d, body = %s, want 202", rec.Code, rec.Body.String())
			}
			if len(sink.events) != 1 {
				t.Fatalf("published %d events, want 1", len(sink.events))
			}
			if got := sink.events[0]; !reflect.DeepEqual(got, want) {
				t.Fatalf("route event = %+v, want the service event %+v", got, want)
			}
		})
	}
}

// TestPipelineRequestEventNamesTheHomeCell asserts that a run request names
// the home member of the job, not the tenant's controller.
func TestPipelineRequestEventNamesTheHomeCell(t *testing.T) {
	reader := newFakeRecordReader()
	reader.jobHomes["core/test-ns/ci/svc/main"] = jobHomeAnswer{namespace: "cells-ns", cell: "cell-b"}
	mt := &fakeTriggerTransport{}
	srv := writeTestServer(reader, mt)
	sink := &recordingActivitySink{}
	srv.deps.ActivityPublisher = sink

	if rec := postCreateRun(t, srv, createRunRequest{}); rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s, want 202", rec.Code, rec.Body.String())
	}
	if len(sink.events) != 1 {
		t.Fatalf("published %d events, want 1", len(sink.events))
	}
	e := sink.events[0]
	if e.Cluster != "core" || e.Namespace != "cells-ns" || e.Controller != "cell-b" || e.ItemPath != "svc/main" {
		t.Fatalf("event target = %s/%s/%s %s, want core cells-ns cell-b svc/main", e.Cluster, e.Namespace, e.Controller, e.ItemPath)
	}
}

// TestPipelineRequestOfAPlacedTenantCarriesTheTenant asserts that a run
// request of a placed Tenant carries the tenant, and that a reader with only
// the pipelines read on that tenant reads the event.
func TestPipelineRequestOfAPlacedTenantCarriesTheTenant(t *testing.T) {
	mt := &fakeTriggerTransport{}
	srv := placedTenantWriteServer(t, mt)
	sink := &recordingActivitySink{}
	srv.deps.ActivityPublisher = sink

	rec := httptest.NewRecorder()
	srv.handleCreateRun(rec, doWriteRequest("/pipelines/payments/jobs/checkout/build/runs",
		map[string]string{"tenant": "payments", "job": "checkout/build"}, testClaims(), createRunRequest{}))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s, want 202", rec.Code, rec.Body.String())
	}
	calls := mt.calls()
	if len(calls) != 1 || len(sink.events) != 1 {
		t.Fatalf("commands = %d, events = %d, want 1 and 1", len(calls), len(sink.events))
	}
	e := sink.events[0]
	if e.Tenant != "payments" || e.ItemPath != "payments/checkout/build" {
		t.Fatalf("tenant/item path = %q/%q, want payments and payments/checkout/build", e.Tenant, e.ItemPath)
	}
	if e.Namespace != calls[0].ns || e.Controller != calls[0].name {
		t.Fatalf("controller = %s/%s, want the command target %s/%s", e.Namespace, e.Controller, calls[0].ns, calls[0].name)
	}
	if want := "Pipeline run requested for payments/checkout/build (run " + runIDOf(t, rec.Body.Bytes()) + ")"; e.Message != want {
		t.Fatalf("message = %q, want %q", e.Message, want)
	}
	if !pipelineGrantAuthorizer([]string{"read"}, "payments").CanReadActivityEvent(testClaims(), e, "core") {
		t.Fatalf("a pipelines reader of payments cannot read %+v", e)
	}
}

// TestPipelineRequestRoutesWriteNoEventOnRefusal asserts that a refused
// request and a request that publishes no command write no event.
func TestPipelineRequestRoutesWriteNoEventOnRefusal(t *testing.T) {
	t.Run("read-only cancel", func(t *testing.T) {
		reader := newFakeRecordReader()
		reader.runs["r1"] = requestRun("RUNNING")
		srv := writeTestServerWithVerbs(reader, &fakeTriggerTransport{}, []string{"read"})
		sink := &recordingActivitySink{}
		srv.deps.ActivityPublisher = sink
		if rec := serveRun("/runs/r1/cancel", srv.handleCancelRun); rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
		if len(sink.events) != 0 {
			t.Fatalf("published %d events on a refusal, want none", len(sink.events))
		}
	})
	t.Run("failed publish", func(t *testing.T) {
		srv := writeTestServer(newFakeRecordReader(), &fakeTriggerTransport{err: errors.New("no responders")})
		sink := &recordingActivitySink{}
		srv.deps.ActivityPublisher = sink
		if rec := postCreateRun(t, srv, createRunRequest{}); rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		if len(sink.events) != 0 {
			t.Fatalf("published %d events on a failed publish, want none", len(sink.events))
		}
	})
	t.Run("existing retry", func(t *testing.T) {
		reader := newFakeRecordReader()
		reader.runs["r1"] = requestRun(recordstore.StatusCompleted)
		reader.intents["core/test-ns/ci/retry:r1"] = recordstore.Intent{IntentKey: "retry:r1", RunID: "r2", State: "granted"}
		mt := &fakeTriggerTransport{}
		srv := writeTestServer(reader, mt)
		sink := &recordingActivitySink{}
		srv.deps.ActivityPublisher = sink
		if rec := serveRun("/runs/r1/rerun", srv.handleRerunRun); rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202", rec.Code)
		}
		if len(mt.calls()) != 0 || len(sink.events) != 0 {
			t.Fatalf("commands = %d, events = %d, want none", len(mt.calls()), len(sink.events))
		}
	})
}
