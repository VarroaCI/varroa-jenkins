package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// checkErrBrood answers each controller create, preflight, and patch with the
// checks and the error of the target operator.
type checkErrBrood struct {
	Brood
	checks []bus.Check
	err    error
}

func (b *checkErrBrood) LocalCluster() string { return "core" }

func (b *checkErrBrood) Create(context.Context, string, ControllersCreateArgs) (*v1alpha1.Controller, []bus.Check, error) {
	return nil, b.checks, b.err
}

func (b *checkErrBrood) Preflight(context.Context, string, ControllersCreateArgs) ([]bus.Check, error) {
	return b.checks, b.err
}

func (b *checkErrBrood) Update(context.Context, string, string, string, json.RawMessage, string, bool) (*v1alpha1.Controller, []bus.Check, []bus.UnappliedRemoval, error) {
	return nil, b.checks, nil, b.err
}

// refusalChecks decodes the checks of a refusal body.
func refusalChecks(t *testing.T, w *httptest.ResponseRecorder) []bus.Check {
	t.Helper()
	var body struct {
		Checks []bus.Check `json:"checks"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	return body.Checks
}

// TestControllerCreateAndPreflight_CheckFailuresMatchSpec pins the body of
// each create and preflight refusal that the operator's preflight answers.
// A failed check answers 400, a failed name check answers 409, and both
// carry the checks. A draining cluster answers 409 with no checks.
func TestControllerCreateAndPreflight_CheckFailuresMatchSpec(t *testing.T) {
	const nsPath = "/api/v1/clusters/{cluster}/controllers/{ns}"
	body := `{"apiVersion":"varroa.dev/v1alpha1","kind":"Controller","metadata":{"name":"c1"},"spec":{}}`
	failed := []bus.Check{
		{ID: "name", Status: "fail", Message: "controller c1 exists"},
		{ID: "namespace", Status: "pass", Message: "ok"},
	}
	for _, tc := range []struct {
		name       string
		checks     []bus.Check
		err        error
		want       int
		wantChecks int
	}{
		{"failed check", []bus.Check{{ID: "version", Status: "fail", Message: "unknown version"}}, &BroodError{Code: bus.CodeInvalid, Msg: "preflight failed"}, http.StatusBadRequest, 1},
		{"failed name check", failed, &BroodError{Code: bus.CodeConflict, Msg: "preflight failed"}, http.StatusConflict, 2},
		{"draining cluster", nil, &BroodError{Code: bus.CodeDraining, Msg: "cluster is draining: controller creation is blocked"}, http.StatusConflict, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(&Dependencies{
				Authorizer: adminTestAuthorizer(),
				Store:      crdstore.NewFake(),
				Brood:      &checkErrBrood{Brood: newFakeBrood(newFakeResourceClient()), checks: tc.checks, err: tc.err},
				Logger:     slog.Default(),
			})
			for _, c := range []struct {
				path string
				call func(http.ResponseWriter)
			}{
				{nsPath, func(w http.ResponseWriter) {
					srv.handleCreateController(w, reqCtxRequest(http.MethodPost, "/", body), "member-b", "ns1")
				}},
				{nsPath + "/preflight", func(w http.ResponseWriter) {
					srv.handlePreflightController(w, reqCtxRequest(http.MethodPost, "/", body), "member-b", "ns1")
				}},
			} {
				w := httptest.NewRecorder()
				c.call(w)
				if w.Code != tc.want {
					t.Fatalf("POST %s: status = %d, want %d: %s", c.path, w.Code, tc.want, w.Body.String())
				}
				if got := len(refusalChecks(t, w)); got != tc.wantChecks {
					t.Errorf("POST %s: %d checks, want %d: %s", c.path, got, tc.wantChecks, w.Body.String())
				}
				assertSpecStatus(t, w, http.MethodPost, c.path)
			}
		})
	}
}

// drainingBrood reports each member cluster as draining.
type drainingBrood struct {
	*storeBrood
}

func (b *drainingBrood) StateOf(_ context.Context, cluster string) (string, error) {
	if cluster == b.LocalCluster() {
		return bus.ClusterStateActive, nil
	}
	return bus.ClusterStateDraining, nil
}

// TestDispatchControllers_DrainingClusterRefusesCreateAndPreflight pins the
// 409 that the dispatcher answers before it sends a create or a preflight to
// a draining cluster.
func TestDispatchControllers_DrainingClusterRefusesCreateAndPreflight(t *testing.T) {
	const nsPath = "/api/v1/clusters/{cluster}/controllers/{ns}"
	for _, c := range []struct{ path, spec string }{
		{"/api/v1/clusters/member-b/controllers/ns", nsPath},
		{"/api/v1/clusters/member-b/controllers/ns/preflight", nsPath + "/preflight"},
	} {
		t.Run(c.path, func(t *testing.T) {
			deps, store, sink := clusterRouteDeps(t)
			brood := &drainingBrood{storeBrood: newStoreBrood(store, "member-b")}
			deps.Brood = brood
			w := serveClusterRoute(deps, http.MethodPost, c.path, `{"metadata":{"name":"new"}}`)
			assertRefusal(t, w, http.StatusConflict, "cluster member-b is "+bus.ClusterStateDraining, store, sink)
			if len(brood.calls) != 0 {
				t.Errorf("brood calls = %v, want none", brood.calls)
			}
			assertSpecStatus(t, w, http.MethodPost, c.spec)
		})
	}
}

// TestPatchController_RefusalBodiesMatchSpec pins the 409 of a patch with
// and without field conflicts, and the 400 of a failed preflight with its
// checks.
func TestPatchController_RefusalBodiesMatchSpec(t *testing.T) {
	failing := []bus.Check{
		{ID: "quota", Status: "fail", Message: "requested cpu 2 exceeds remaining 1"},
		{ID: "namespace", Status: "pass", Message: "namespace exists"},
	}
	for _, tc := range []struct {
		name          string
		checks        []bus.Check
		err           error
		want          int
		wantConflicts bool
		wantChecks    int
	}{
		{"field conflict", nil, &BroodError{Code: bus.CodeConflict, Msg: "field conflict", Conflicts: []bus.FieldConflict{
			{Field: ".spec.version", Manager: "kubectl", Message: "conflict with kubectl"},
		}}, http.StatusConflict, true, 0},
		{"kubernetes conflict", nil, &BroodError{Code: bus.CodeConflict, Msg: "failed to update controller: the object has been modified"}, http.StatusConflict, false, 0},
		{"failed preflight", failing, &BroodError{Code: bus.CodeInvalid, Msg: "preflight failed"}, http.StatusBadRequest, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(&Dependencies{
				Authorizer: adminTestAuthorizer(),
				Store:      crdstore.NewFake(),
				Brood:      &checkErrBrood{Brood: newFakeBrood(newFakeResourceClient()), checks: tc.checks, err: tc.err},
				Logger:     slog.Default(),
			})
			w := httptest.NewRecorder()
			srv.handleUpdateController(w, reqCtxRequest(http.MethodPatch, "/", `{"spec":{"version":"2.555"}}`), "member-b", "ns1", "c1")
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.want, w.Body.String())
			}
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode %q: %v", w.Body.String(), err)
			}
			if _, ok := body["conflicts"]; ok != tc.wantConflicts {
				t.Errorf("conflicts present = %v, want %v: %s", ok, tc.wantConflicts, w.Body.String())
			}
			if got := len(refusalChecks(t, w)); got != tc.wantChecks {
				t.Errorf("checks = %d, want %d: %s", got, tc.wantChecks, w.Body.String())
			}
			assertSpecStatus(t, w, http.MethodPatch, controllerPath(""))
		})
	}
}

// TestBreakGlass_MintFailureIs500 pins the 500 of a grant whose token the
// signer cannot mint: the caller holds the verb but has no subject.
func TestBreakGlass_MintFailureIs500(t *testing.T) {
	srv, client, _ := newBreakGlassTestServer(t)
	seedHeadlessController(t, client)
	w := postBreakGlass(t, srv, &auth.Claims{Groups: []string{"admins"}}, "core", "ci", `{"reason":"incident"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", w.Code, w.Body.String())
	}
	assertSpecStatus(t, w, http.MethodPost, controllerPath("break-glass"))
}

// TestControllerPlugins_RemoteClusterIs501 pins the 501 of a plugin
// inventory read for a cluster other than the local one.
func TestControllerPlugins_RemoteClusterIs501(t *testing.T) {
	srv := NewServer(&Dependencies{
		Authorizer: adminTestAuthorizer(),
		Store:      crdstore.NewFake(),
		Brood:      newStoreBrood(nil, "member-b"),
		Logger:     slog.Default(),
	})
	w := httptest.NewRecorder()
	srv.handleControllerPlugins(w, reqCtxRequest(http.MethodGet, "/", ""), "member-b", "ns1", "c1")
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501: %s", w.Code, w.Body.String())
	}
	assertSpecStatus(t, w, http.MethodGet, controllerPath("plugins"))
}

// noFlushWriter hides the http.Flusher of the writer it wraps.
type noFlushWriter struct {
	http.ResponseWriter
}

// TestControllerLogs_FollowWithoutFlusherIs500 pins the 500 of a followed
// log read on a writer that cannot flush.
func TestControllerLogs_FollowWithoutFlusherIs500(t *testing.T) {
	srv := NewServer(&Dependencies{
		Authorizer: adminTestAuthorizer(),
		Store:      crdstore.NewFake(),
		Brood:      newStoreBrood(nil),
		Logger:     slog.Default(),
	})
	w := httptest.NewRecorder()
	srv.handleControllerLogs(noFlushWriter{w}, reqCtxRequest(http.MethodGet, "/?follow=true", ""), "core", "ns1", "c1")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", w.Code, w.Body.String())
	}
	assertSpecStatus(t, w, http.MethodGet, controllerPath("logs"))
}
