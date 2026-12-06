package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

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
