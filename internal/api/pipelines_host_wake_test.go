package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// wakeSink collects the subject of each wake that the bus carries.
type wakeSink struct{ subjects chan string }

// subscribeWakes subscribes to the wake subjects of every cluster on conn.
func subscribeWakes(t *testing.T, conn *bus.Conn) *wakeSink {
	t.Helper()
	sink := &wakeSink{subjects: make(chan string, 16)}
	sub, err := conn.Subscribe("wake.>", func(m *nats.Msg) { sink.subjects <- m.Subject })
	if err != nil {
		t.Fatalf("subscribe wakes: %v", err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	return sink
}

// next answers the next wake subject, or "" when no wake arrives in wait.
func (w *wakeSink) next(wait time.Duration) string {
	select {
	case s := <-w.subjects:
		return s
	case <-time.After(wait):
		return ""
	}
}

// expectOneWake fails t unless exactly one wake on want arrives.
func (w *wakeSink) expectOneWake(t *testing.T, want string) {
	t.Helper()
	if got := w.next(2 * time.Second); got != want {
		t.Fatalf("wake subject = %q, want %q", got, want)
	}
	if extra := w.next(200 * time.Millisecond); extra != "" {
		t.Fatalf("a second wake arrived on %q, want one wake", extra)
	}
}

// expectNoWake fails t when a wake arrives.
func (w *wakeSink) expectNoWake(t *testing.T) {
	t.Helper()
	if got := w.next(200 * time.Millisecond); got != "" {
		t.Fatalf("a wake arrived on %q, want none", got)
	}
}

func TestPublishStartCommand_WakesTheHostOfTheCommand(t *testing.T) {
	cases := []struct {
		name string
		ref  TenantRef
		want string
	}{
		{"no cluster names the local cluster", TenantRef{Namespace: "ns", Controller: "ci"}, "wake.core.ns.ci"},
		{"the local cluster", TenantRef{Cluster: "core", Namespace: "ns", Controller: "ci"}, "wake.core.ns.ci"},
		{"a member cluster", TenantRef{Cluster: "member-b", Namespace: "varroa-system", Controller: "cell-m-0"}, "wake.member-b.varroa-system.cell-m-0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn := tenantQueueTestBus(t)
			sink := subscribeWakes(t, conn)
			mt := &clusterTriggerTransport{}
			srv := NewServer(&Dependencies{
				Brood:        newFakeBrood(newFakeResourceClient()),
				BusConn:      conn,
				MiteRegistry: mt,
				Logger:       slog.Default(),
			})

			if err := srv.publishStartCommand(context.Background(), tc.ref, &mitev1.ImperativeCommand{CommandId: "c"}); err != nil {
				t.Fatalf("publishStartCommand: %v", err)
			}
			if sent := len(mt.calls()) + len(mt.clusterCalls); sent != 1 {
				t.Fatalf("sent %d commands, want 1", sent)
			}
			sink.expectOneWake(t, tc.want)
		})
	}
}

func TestPublishStartCommand_AFailedSendPublishesNoWake(t *testing.T) {
	conn := tenantQueueTestBus(t)
	sink := subscribeWakes(t, conn)
	srv := NewServer(&Dependencies{
		Brood:        newFakeBrood(newFakeResourceClient()),
		BusConn:      conn,
		MiteRegistry: &fakeTriggerTransport{err: errors.New("stream unavailable")},
		Logger:       slog.Default(),
	})

	ref := TenantRef{Cluster: "core", Namespace: "ns", Controller: "ci"}
	if err := srv.publishStartCommand(context.Background(), ref, &mitev1.ImperativeCommand{CommandId: "c"}); err == nil {
		t.Fatal("publishStartCommand: nil error, want the send error")
	}
	sink.expectNoWake(t)
}

func TestPublishStartCommand_WithoutABusSendsTheCommand(t *testing.T) {
	mt := &fakeTriggerTransport{}
	srv := NewServer(&Dependencies{
		Brood:        newFakeBrood(newFakeResourceClient()),
		MiteRegistry: mt,
		Logger:       slog.Default(),
	})

	ref := TenantRef{Cluster: "core", Namespace: "ns", Controller: "ci"}
	if err := srv.publishStartCommand(context.Background(), ref, &mitev1.ImperativeCommand{CommandId: "c"}); err != nil {
		t.Fatalf("publishStartCommand: %v", err)
	}
	if n := len(mt.calls()); n != 1 {
		t.Fatalf("sent %d commands, want 1", n)
	}
}

// TestPipelineStartRoutesWakeTheCommandHost asserts that each route that
// starts new work wakes the controller that got its command, once.
func TestPipelineStartRoutesWakeTheCommandHost(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T) (*Server, *fakeTriggerTransport)
		call  func(t *testing.T, srv *Server) *httptest.ResponseRecorder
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
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, mt := tc.setup(t)
			conn := tenantQueueTestBus(t)
			srv.deps.BusConn = conn
			sink := subscribeWakes(t, conn)

			rec := tc.call(t, srv)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("status = %d, body = %s, want 202", rec.Code, rec.Body.String())
			}
			calls := mt.calls()
			if len(calls) != 1 {
				t.Fatalf("sent %d commands, want 1", len(calls))
			}
			sink.expectOneWake(t, bus.WakeSubject("core", calls[0].ns, calls[0].name))
		})
	}
}

// TestPipelineCancelPublishesNoWake asserts that a cancel addresses work
// that runs already, so it wakes no controller.
func TestPipelineCancelPublishesNoWake(t *testing.T) {
	reader := newFakeRecordReader()
	reader.runs["r1"] = requestRun("RUNNING")
	mt := &fakeTriggerTransport{}
	srv := writeTestServer(reader, mt)
	conn := tenantQueueTestBus(t)
	srv.deps.BusConn = conn
	sink := subscribeWakes(t, conn)

	if rec := serveRun("/runs/r1/cancel", srv.handleCancelRun); rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s, want 202", rec.Code, rec.Body.String())
	}
	if n := len(mt.calls()); n != 1 {
		t.Fatalf("sent %d commands, want 1", n)
	}
	sink.expectNoWake(t)
}

// TestCreateRunWakesTheJobsHomeMember asserts that the wake reaches the
// member that holds the job's home slot, not the slot-0 cell of the tenant.
func TestCreateRunWakesTheJobsHomeMember(t *testing.T) {
	reader := newFakeRecordReader()
	reader.jobHomes["core/test-ns/ci/svc/main"] = jobHomeAnswer{namespace: "cells-ns", cell: "cell-b"}
	mt := &fakeTriggerTransport{}
	srv := writeTestServer(reader, mt)
	conn := tenantQueueTestBus(t)
	srv.deps.BusConn = conn
	sink := subscribeWakes(t, conn)

	if rec := postCreateRun(t, srv, createRunRequest{}); rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s, want 202", rec.Code, rec.Body.String())
	}
	sink.expectOneWake(t, "wake.core.cells-ns.cell-b")
}

// TestCreateRunOfAMemberPlacedTenantWakesTheMemberCell asserts that a run
// of a tenant on a member cluster wakes the home cell on the wake subject
// of that member cluster, which only that cluster's operator receives.
func TestCreateRunOfAMemberPlacedTenantWakesTheMemberCell(t *testing.T) {
	client := newFakeResourceClient()
	client.controllers = map[string]*v1alpha1.Controller{
		"cell-a": {ObjectMeta: metav1.ObjectMeta{Name: "cell-a", Namespace: "varroa-cells"}},
	}
	store := storeFromFake(client)
	seedTenant(t, store, placedTenantObject("payments", "member-b", "varroa-cells", "cell-a"))
	authz := pipelineGrantAuthorizer([]string{"read", "write"}, "payments")
	brood := newFakeBrood(client)
	reader := newFakeRecordReader()
	reader.jobHomes["member-b/payments/payments/checkout/build"] = jobHomeAnswer{namespace: "varroa-cells", cell: "cell-b"}
	mt := &clusterTriggerTransport{}
	conn := tenantQueueTestBus(t)
	srv := NewServer(&Dependencies{
		Store:          store,
		Client:         client,
		Brood:          brood,
		Authorizer:     authz,
		RecordStore:    reader,
		TenantResolver: NewTenantTenantResolver(store, brood, authz),
		MiteRegistry:   mt,
		BusConn:        conn,
		Logger:         slog.Default(),
	})
	sink := subscribeWakes(t, conn)

	rec := httptest.NewRecorder()
	srv.handleCreateRun(rec, doWriteRequest("/pipelines/payments/jobs/checkout/build/runs",
		map[string]string{"tenant": "payments", "job": "checkout/build"}, testClaims(), createRunRequest{}))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s, want 202", rec.Code, rec.Body.String())
	}
	if len(mt.clusterCalls) != 1 || mt.clusterCalls[0] != "member-b/varroa-cells/cell-b" {
		t.Fatalf("cluster sends = %v, want [member-b/varroa-cells/cell-b]", mt.clusterCalls)
	}
	sink.expectOneWake(t, "wake.member-b.varroa-cells.cell-b")
}

// TestTenantDoorRerunWakesTheJobsHomeMember asserts that a forge re-run
// through the tenant door wakes the member that holds the job's home slot.
func TestTenantDoorRerunWakesTheJobsHomeMember(t *testing.T) {
	h := newRerunHarness(t, nil)
	h.reader.jobHomes["core/payments/payments/app/main"] = jobHomeAnswer{namespace: "ns2", cell: "cell-b"}
	sink := subscribeWakes(t, h.conn)

	h.post(t, "check_run", checkRunBody(t, "rerequested", "payments/app/main#42"))
	if n := len(h.transp.calls()); n != 1 {
		t.Fatalf("trigger calls = %d, want 1", n)
	}
	sink.expectOneWake(t, "wake.core.ns2.cell-b")
}
