package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/api/openapi"
	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// errorBody decodes the error envelope of a refusal.
func errorBody(t *testing.T, w *httptest.ResponseRecorder) (msg, code string) {
	t.Helper()
	var body struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	return body.Error, body.Code
}

// assertNoOperator asserts the 503 operator_unavailable answer that names
// cluster.
func assertNoOperator(t *testing.T, w *httptest.ResponseRecorder, cluster string) {
	t.Helper()
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", w.Code, w.Body.String())
	}
	msg, code := errorBody(t, w)
	if code != codeOperatorUnavailable {
		t.Errorf("code = %q, want %q", code, codeOperatorUnavailable)
	}
	if msg != noOperatorText(cluster) {
		t.Errorf("error = %q, want %q", msg, noOperatorText(cluster))
	}
}

// assertUnreachable asserts the 502 answer that names cluster.
func assertUnreachable(t *testing.T, w *httptest.ResponseRecorder, cluster string) {
	t.Helper()
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502: %s", w.Code, w.Body.String())
	}
	msg, code := errorBody(t, w)
	if code != "" {
		t.Errorf("code = %q, want none", code)
	}
	if want := "cluster " + cluster + " unreachable"; msg != want {
		t.Errorf("error = %q, want %q", msg, want)
	}
}

// assertSpecStatus asserts that the embedded spec declares the status of w
// for the operation, and that the body of w matches the schema of that
// response.
func assertSpecStatus(t *testing.T, w *httptest.ResponseRecorder, method, path string) {
	t.Helper()
	doc, err := (&openapi3.Loader{IsExternalRefsAllowed: false}).LoadFromData(openapi.SpecJSON)
	if err != nil {
		t.Fatalf("load spec: %v", err)
	}
	item := doc.Paths.Find(path)
	if item == nil || item.GetOperation(method) == nil {
		t.Fatalf("spec has no %s %s", method, path)
	}
	resp := item.GetOperation(method).Responses.Status(w.Code)
	if resp == nil || resp.Value == nil {
		t.Fatalf("%s %s declares no %d response", method, path, w.Code)
	}
	var body any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	if err := resp.Value.Content.Get("application/json").Schema.Value.VisitJSON(body); err != nil {
		t.Errorf("%s %s %d body %s does not match the spec: %v", method, path, w.Code, w.Body.String(), err)
	}
}

func TestClusterRequestFailure(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   string
		msg    string
	}{
		{"no responder", nats.ErrNoResponders, http.StatusServiceUnavailable, codeOperatorUnavailable, noOperatorText("core")},
		{"wrapped no responder", fmt.Errorf("hibernate relay: %w", nats.ErrNoResponders), http.StatusServiceUnavailable, codeOperatorUnavailable, noOperatorText("core")},
		{"timeout", nats.ErrTimeout, http.StatusBadGateway, "", "cluster core unreachable"},
		{"connection closed", nats.ErrConnectionClosed, http.StatusBadGateway, "", "cluster core unreachable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			serr := clusterRequestFailure("core", tc.err)
			if serr.Status != tc.status || serr.Code != tc.code || serr.Message != tc.msg {
				t.Errorf("serr = %+v, want status %d, code %q, message %q", serr, tc.status, tc.code, tc.msg)
			}
		})
	}
}

func TestWriteUnreachable(t *testing.T) {
	w := httptest.NewRecorder()
	if !writeUnreachable(w, fmt.Errorf("sync: %w", &ErrClusterUnreachable{Cluster: "member-b", Err: nats.ErrNoResponders})) {
		t.Fatal("writeUnreachable = false for a wrapped ErrClusterUnreachable")
	}
	assertNoOperator(t, w, "member-b")

	w = httptest.NewRecorder()
	if !writeUnreachable(w, &ErrClusterUnreachable{Cluster: "member-b", Err: nats.ErrTimeout}) {
		t.Fatal("writeUnreachable = false for a timeout")
	}
	assertUnreachable(t, w, "member-b")

	w = httptest.NewRecorder()
	if writeUnreachable(w, &BroodError{Code: bus.CodeNotFound, Msg: "gone"}) {
		t.Error("writeUnreachable = true for a BroodError")
	}
	if w.Body.Len() != 0 {
		t.Errorf("writeUnreachable wrote %q for a BroodError", w.Body.String())
	}
}

func TestActionRequestError(t *testing.T) {
	err := ActionRequestError("core", fmt.Errorf("wake relay: %w", nats.ErrNoResponders))
	if err.Error() != noOperatorText("core") {
		t.Errorf("no responder = %q, want the no-operator text", err.Error())
	}
	err = ActionRequestError("core", fmt.Errorf("wake relay: %w", nats.ErrTimeout))
	if err.Error() != "cluster core unreachable: wake relay: nats: timeout" {
		t.Errorf("timeout = %q, want the unreachable text", err.Error())
	}
	once := &ErrClusterUnreachable{Cluster: "member-b", Err: nats.ErrTimeout}
	if got := ActionRequestError("core", once); got != once {
		t.Errorf("an ErrClusterUnreachable = %v, want it unchanged", got)
	}
	refusal := &BroodError{Code: bus.CodeConflict, Msg: "stopped"}
	if got := ActionRequestError("core", refusal); got != refusal {
		t.Errorf("a refusal = %v, want it unchanged", got)
	}
}

func TestClusterRowFailure(t *testing.T) {
	code, msg := clusterRowFailure("member-b", nats.ErrNoResponders)
	if code != codeOperatorUnavailable || msg != noOperatorText("member-b") {
		t.Errorf("no responder row = (%q, %q), want the no-operator code and text", code, msg)
	}
	code, msg = clusterRowFailure("member-b", nats.ErrTimeout)
	if code != "" || msg != "cluster member-b unreachable: nats: timeout" {
		t.Errorf("timeout row = (%q, %q), want no code and the unreachable text", code, msg)
	}
}

func TestBroodFailureStatus(t *testing.T) {
	noOp := codeOperatorUnavailable
	cases := []struct {
		name  string
		codes []string
		want  int
	}{
		{"no operator only", []string{noOp, noOp}, http.StatusServiceUnavailable},
		{"no operator and a reply", []string{noOp, bus.CodeConflict}, http.StatusConflict},
		{"a reply and no operator", []string{bus.CodeInternal, noOp}, http.StatusInternalServerError},
		{"two replies answer the first", []string{noOp, bus.CodeInvalid, bus.CodeConflict}, http.StatusBadRequest},
		{"an unknown reply code", []string{noOp, bus.CodeDraining}, http.StatusInternalServerError},
		{"no reply only", []string{""}, http.StatusBadGateway},
		{"no operator and no reply", []string{noOp, ""}, http.StatusBadGateway},
		{"a reply and no reply", []string{bus.CodeNotFound, ""}, http.StatusBadGateway},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := broodFailureStatus(tc.codes); got != tc.want {
				t.Errorf("status = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestBroodHandlers_MixedFailureStatus pins the status of a create or preview
// with no success for each mix of failed rows. The fan-out targets core first,
// then member-b.
func TestBroodHandlers_MixedFailureStatus(t *testing.T) {
	body := `{"spec":{"action":{"verb":"reconcile"},"targets":{"selector":{},"namespaces":["all"]}},"clusters":["core","member-b"]}`
	conflict := broodReply{code: bus.CodeConflict, err: "already exists"}
	internal := broodReply{code: bus.CodeInternal, err: "create: dial tcp 10.0.0.1:443: connect: host unreachable"}
	invalid := broodReply{code: bus.CodeInvalid, err: "invalid spec"}
	notFound := broodReply{code: bus.CodeNotFound, err: "namespace not found"}
	unreadable := broodReply{err: "invalid response"}
	cases := []struct {
		name        string
		noOperator  []string
		unreachable []string
		replies     map[string]broodReply
		want        int
		wantCode    string
	}{
		{name: "no operator and a conflict reply", noOperator: []string{"core"}, replies: map[string]broodReply{"member-b": conflict}, want: http.StatusConflict},
		{name: "a conflict reply and no operator", noOperator: []string{"member-b"}, replies: map[string]broodReply{"core": conflict}, want: http.StatusConflict},
		{name: "no operator and an internal reply", noOperator: []string{"core"}, replies: map[string]broodReply{"member-b": internal}, want: http.StatusInternalServerError},
		{name: "an internal reply that names an unreachable host", replies: map[string]broodReply{"core": internal, "member-b": invalid}, want: http.StatusInternalServerError},
		{name: "two replies answer the first", replies: map[string]broodReply{"core": invalid, "member-b": conflict}, want: http.StatusBadRequest},
		{name: "no operator and a not_found reply", noOperator: []string{"core"}, replies: map[string]broodReply{"member-b": notFound}, want: http.StatusNotFound},
		{name: "no operator and a timeout", noOperator: []string{"core"}, unreachable: []string{"member-b"}, want: http.StatusBadGateway},
		{name: "a timeout and a reply", unreachable: []string{"core"}, replies: map[string]broodReply{"member-b": conflict}, want: http.StatusBadGateway},
		{name: "no operator and an unreadable reply", noOperator: []string{"core"}, replies: map[string]broodReply{"member-b": unreadable}, want: http.StatusBadGateway},
		{name: "no operator on each cluster", noOperator: []string{"core", "member-b"}, want: http.StatusServiceUnavailable, wantCode: codeOperatorUnavailable},
	}
	for _, path := range []string{"/brood-operations", "/brood-operations/preview"} {
		for _, tc := range cases {
			t.Run(path+" "+tc.name, func(t *testing.T) {
				ops := &countingBroodOps{noOperator: map[string]bool{}, unreachable: map[string]bool{}, replies: tc.replies}
				for _, c := range tc.noOperator {
					ops.noOperator[c] = true
				}
				for _, c := range tc.unreachable {
					ops.unreachable[c] = true
				}
				srv := newBroodTestServer()
				srv.deps.Brood = broodWithMembers()
				srv.deps.BroodOps = ops
				w := postBroodAsAdmin(srv, path, body)
				if w.Code != tc.want {
					t.Fatalf("status = %d, want %d: %s", w.Code, tc.want, w.Body.String())
				}
				_, code := errorBody(t, w)
				if code != tc.wantCode {
					t.Errorf("code = %q, want %q", code, tc.wantCode)
				}
				if rows := broodClusterRows(t, w); len(rows) != 2 {
					t.Errorf("rows = %+v, want two", rows)
				}
				assertSpecStatus(t, w, http.MethodPost, "/api/v1"+path)
			})
		}
	}
}

func TestWriteConfigBroodError_NoOperatorIs503(t *testing.T) {
	w := httptest.NewRecorder()
	writeConfigBroodError(w, &ErrClusterUnreachable{Cluster: "member-b", Err: nats.ErrNoResponders}, "member-b")
	assertNoOperator(t, w, "member-b")

	w = httptest.NewRecorder()
	writeConfigBroodError(w, &ErrClusterUnreachable{Cluster: "member-b", Err: nats.ErrTimeout}, "member-b")
	assertUnreachable(t, w, "member-b")
}

func TestWriteBroodError_NoOperatorIs503(t *testing.T) {
	w := httptest.NewRecorder()
	writeBroodError(w, &ErrClusterUnreachable{Cluster: "core", Err: nats.ErrNoResponders})
	assertNoOperator(t, w, "core")

	w = httptest.NewRecorder()
	writeBroodError(w, &ErrClusterUnreachable{Cluster: "core", Err: nats.ErrTimeout})
	assertUnreachable(t, w, "core")
}

// controllerPath is the spec path of a controller route. sub names the route
// below the controller, or is empty for the controller itself.
func controllerPath(sub string) string {
	p := "/api/v1/clusters/{cluster}/controllers/{ns}/{name}"
	if sub != "" {
		p += "/" + sub
	}
	return p
}

// getErrBrood answers every controller read with err.
type getErrBrood struct {
	Brood
	err error
}

func (b *getErrBrood) LocalCluster() string { return "core" }

func (b *getErrBrood) Get(context.Context, string, string, string) (*v1alpha1.Controller, error) {
	return nil, b.err
}

func TestControllerDetailAndYAML_NoOperatorIs503(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		assert func(*testing.T, *httptest.ResponseRecorder, string)
	}{
		{"no responder", nats.ErrNoResponders, assertNoOperator},
		{"timeout", nats.ErrTimeout, assertUnreachable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(&Dependencies{
				Authorizer: adminTestAuthorizer(),
				Store:      crdstore.NewFake(),
				Brood:      &getErrBrood{Brood: newFakeBrood(newFakeResourceClient()), err: &ErrClusterUnreachable{Cluster: "member-b", Err: tc.err}},
				Logger:     slog.Default(),
			})
			w := httptest.NewRecorder()
			srv.handleControllerDetail(w, reqCtxRequest(http.MethodGet, "/", ""), "member-b", "ns1", "c1")
			tc.assert(t, w, "member-b")
			assertSpecStatus(t, w, http.MethodGet, controllerPath(""))
			w = httptest.NewRecorder()
			srv.handleControllerYAML(w, reqCtxRequest(http.MethodGet, "/", ""), "member-b", "ns1", "c1")
			tc.assert(t, w, "member-b")
			assertSpecStatus(t, w, http.MethodGet, controllerPath("yaml"))
		})
	}
}

// TestControllerDetailAndYAML_ReplyFailuresMatchSpec pins the answer of a
// member controller read when the operator replies with an error or the
// reply is unreadable.
func TestControllerDetailAndYAML_ReplyFailuresMatchSpec(t *testing.T) {
	for _, tc := range []struct {
		name         string
		err          error
		detail, yaml int
	}{
		{"operator error reply", &BroodError{Code: bus.CodeInternal, Msg: "read failed"}, http.StatusBadGateway, http.StatusBadGateway},
		{"unreadable reply", errors.New("get decode: unexpected end of JSON input"), http.StatusInternalServerError, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(&Dependencies{
				Authorizer: adminTestAuthorizer(),
				Store:      crdstore.NewFake(),
				Brood:      &getErrBrood{Brood: newFakeBrood(newFakeResourceClient()), err: tc.err},
				Logger:     slog.Default(),
			})
			w := httptest.NewRecorder()
			srv.handleControllerDetail(w, reqCtxRequest(http.MethodGet, "/", ""), "member-b", "ns1", "c1")
			if w.Code != tc.detail {
				t.Fatalf("detail status = %d, want %d: %s", w.Code, tc.detail, w.Body.String())
			}
			assertSpecStatus(t, w, http.MethodGet, controllerPath(""))
			w = httptest.NewRecorder()
			srv.handleControllerYAML(w, reqCtxRequest(http.MethodGet, "/", ""), "member-b", "ns1", "c1")
			if w.Code != tc.yaml {
				t.Fatalf("yaml status = %d, want %d: %s", w.Code, tc.yaml, w.Body.String())
			}
			assertSpecStatus(t, w, http.MethodGet, controllerPath("yaml"))
		})
	}
}

// writeErrBrood answers every controller write and preflight with err.
type writeErrBrood struct {
	Brood
	err error
}

func (b *writeErrBrood) LocalCluster() string { return "core" }

func (b *writeErrBrood) Create(context.Context, string, ControllersCreateArgs) (*v1alpha1.Controller, []bus.Check, error) {
	return nil, nil, b.err
}

func (b *writeErrBrood) Preflight(context.Context, string, ControllersCreateArgs) ([]bus.Check, error) {
	return nil, b.err
}

func (b *writeErrBrood) Update(context.Context, string, string, string, json.RawMessage, string, bool) (*v1alpha1.Controller, []bus.Check, []bus.UnappliedRemoval, error) {
	return nil, nil, nil, b.err
}

func (b *writeErrBrood) Delete(context.Context, string, string, string) error { return b.err }

func (b *writeErrBrood) DeletePod(context.Context, string, string, string) error { return b.err }

// TestControllerBroodWrites_RelayAnswersMatchSpec pins the answer of each
// controller write and preflight that the BFF sends to an operator, when the
// operator does not reply or replies with an internal error.
func TestControllerBroodWrites_RelayAnswersMatchSpec(t *testing.T) {
	const nsPath = "/api/v1/clusters/{cluster}/controllers/{ns}"
	createBody := `{"apiVersion":"varroa.dev/v1alpha1","kind":"Controller","metadata":{"name":"c1"},"spec":{}}`
	for _, tc := range []struct {
		name   string
		err    error
		want   int
		assert func(*testing.T, *httptest.ResponseRecorder, string)
	}{
		{"no responder", &ErrClusterUnreachable{Cluster: "member-b", Err: nats.ErrNoResponders}, http.StatusServiceUnavailable, assertNoOperator},
		{"timeout", &ErrClusterUnreachable{Cluster: "member-b", Err: nats.ErrTimeout}, http.StatusBadGateway, assertUnreachable},
		{"internal reply", &BroodError{Code: bus.CodeInternal, Msg: "apply failed"}, http.StatusInternalServerError, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(&Dependencies{
				Authorizer: adminTestAuthorizer(),
				Store:      crdstore.NewFake(),
				Brood:      &writeErrBrood{Brood: newFakeBrood(newFakeResourceClient()), err: tc.err},
				Logger:     slog.Default(),
			})
			for _, c := range []struct {
				method, path string
				call         func(http.ResponseWriter)
			}{
				{http.MethodPost, nsPath, func(w http.ResponseWriter) {
					srv.handleCreateController(w, reqCtxRequest(http.MethodPost, "/", createBody), "member-b", "ns1")
				}},
				{http.MethodPost, nsPath + "/preflight", func(w http.ResponseWriter) {
					srv.handlePreflightController(w, reqCtxRequest(http.MethodPost, "/", createBody), "member-b", "ns1")
				}},
				{http.MethodPatch, controllerPath(""), func(w http.ResponseWriter) {
					srv.handleUpdateController(w, reqCtxRequest(http.MethodPatch, "/", `{"spec":{"version":"2.555"}}`), "member-b", "ns1", "c1")
				}},
				{http.MethodDelete, controllerPath(""), func(w http.ResponseWriter) {
					srv.handleDeleteController(w, reqCtxRequest(http.MethodDelete, "/", ""), "member-b", "ns1", "c1")
				}},
				{http.MethodPost, controllerPath("restart"), func(w http.ResponseWriter) {
					srv.handleRestartController(w, reqCtxRequest(http.MethodPost, "/", ""), "member-b", "ns1", "c1")
				}},
			} {
				w := httptest.NewRecorder()
				c.call(w)
				if w.Code != tc.want {
					t.Fatalf("%s %s: status = %d, want %d: %s", c.method, c.path, w.Code, tc.want, w.Body.String())
				}
				if tc.assert != nil {
					tc.assert(t, w, "member-b")
				}
				assertSpecStatus(t, w, c.method, c.path)
			}
		})
	}
}

func TestControllerActions_NoOperatorIs503(t *testing.T) {
	assertInternal := func(t *testing.T, w *httptest.ResponseRecorder, _ string) {
		t.Helper()
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500: %s", w.Code, w.Body.String())
		}
	}
	for _, tc := range []struct {
		name   string
		err    error
		assert func(*testing.T, *httptest.ResponseRecorder, string)
	}{
		{"no responder", fmt.Errorf("hibernate relay: %w", nats.ErrNoResponders), assertNoOperator},
		{"timeout", fmt.Errorf("hibernate relay: %w", nats.ErrTimeout), assertUnreachable},
		{"operator internal refusal", &controller.ActionError{Code: bus.CodeInternal, Msg: "patch status: boom"}, assertInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newActionTestServer()
			srv.deps.Reconciler = &fakeActionReconciler{hibernateErr: tc.err, wakeErr: tc.err}
			for _, action := range []string{"hibernate", "wake"} {
				w := postAction(t, srv, managerClaims, "/clusters/core/controllers/team-a/ci/"+action)
				tc.assert(t, w, "core")
				assertSpecStatus(t, w, http.MethodPost, controllerPath(action))
			}

			approve, _ := approveTestServer(tc.err)
			w := postApprove(t, approve, `{"action":"restart"}`)
			tc.assert(t, w, "core")
			assertSpecStatus(t, w, http.MethodPost, controllerPath("approve"))

			approve.deps.Reconciler = &fakeActionReconciler{deletionErr: tc.err}
			req := httptest.NewRequest(http.MethodPost, "/controllers/ns/ctrl/approve-deletion", strings.NewReader(`{"path":"jobs/a"}`))
			req = req.WithContext(contextWithClaims(req.Context(), publishClaims))
			w = httptest.NewRecorder()
			approve.handleApproveDeletion(w, req, "core", "ns", "ctrl")
			tc.assert(t, w, "core")
			assertSpecStatus(t, w, http.MethodPost, controllerPath("approve-deletion"))
		})
	}
}

// TestReconcileAndReprovision_NoReplyMapsThroughClusterRequestFailure pins
// that both actions answer 503 or 502 when the operator does not reply, 500
// when the operator refuses, and publish no activity event in either case.
func TestReconcileAndReprovision_NoReplyMapsThroughClusterRequestFailure(t *testing.T) {
	assertInternal := func(t *testing.T, w *httptest.ResponseRecorder, _ string) {
		t.Helper()
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500: %s", w.Code, w.Body.String())
		}
	}
	for _, tc := range []struct {
		name   string
		err    error
		assert func(*testing.T, *httptest.ResponseRecorder, string)
	}{
		{"no responder", fmt.Errorf("reconcile relay: %w", nats.ErrNoResponders), assertNoOperator},
		{"timeout", fmt.Errorf("reconcile relay: %w", nats.ErrTimeout), assertUnreachable},
		{"operator refusal", errors.New("reconcile: bad request"), assertInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, sink := publishTestServer(t)
			srv.deps.Reconciler = &fakeActionReconciler{reconcileErr: tc.err, reprovisionErr: tc.err}
			for action, handle := range map[string]func(http.ResponseWriter, *http.Request, string, string, string){
				"reconcile":   srv.handleReconcile,
				"reprovision": srv.handleReprovision,
			} {
				w := httptest.NewRecorder()
				r := withClaims(httptest.NewRequest(http.MethodPost, "/clusters/member-b/controllers/ns/ctrl/"+action, nil))
				handle(w, r, "member-b", "ns", "ctrl")
				tc.assert(t, w, "member-b")
				assertSpecStatus(t, w, http.MethodPost, controllerPath(action))
			}
			if len(sink.events) != 0 {
				t.Errorf("events = %+v, want none", sink.events)
			}
		})
	}
}

func TestCellGrants_MemberNoOperatorIs503(t *testing.T) {
	srv := memberCellGrantsServer(&memberGrantsBrood{err: &ErrClusterUnreachable{Cluster: "member-c", Err: nats.ErrNoResponders}})
	rec := doCellRequest(t, srv.handleCellGrants, "/cells/ns-a/cell-a/grants?cluster=member-c",
		map[string]string{"namespace": "ns-a", "name": "cell-a"}, cellOperatorClaims)
	assertNoOperator(t, rec, "member-c")
	assertSpecStatus(t, rec, http.MethodGet, "/api/v1/cells/{namespace}/{name}/grants")
}

func TestLintJenkinsfile_MemberNoOperatorIs503(t *testing.T) {
	fx, _ := memberLintFixture(t, v1alpha1.ControllerPhaseConnected, bus.CellLintResponse{},
		&ErrClusterUnreachable{Cluster: "east", Err: nats.ErrNoResponders})
	_, serr := lintCall(t, fx, lintPlainTextBody)
	if serr == nil || serr.Status != http.StatusServiceUnavailable || serr.Code != codeOperatorUnavailable {
		t.Fatalf("serr = %+v, want 503 operator_unavailable", serr)
	}
}

func TestCellPools_NoOperatorMemberIs503(t *testing.T) {
	srv, _, members, _, ctx := broodCellPoolServer(t)
	members.noOperator = map[string]bool{"member-c": true}

	for _, method := range []string{http.MethodGet, http.MethodPatch} {
		req := httptest.NewRequest(method, "/cellpools/member-2-570?cluster=member-c",
			strings.NewReader(`{"spec":{"warm":2}}`)).WithContext(ctx)
		w := httptest.NewRecorder()
		srv.HandleCellPoolDispatch(w, req)
		assertNoOperator(t, w, "member-c")
		assertSpecStatus(t, w, method, "/api/v1/cellpools/{name}")
	}
}

func TestBroodScheduleHandlers_NoOperatorIs503(t *testing.T) {
	failure := &ErrClusterUnreachable{Cluster: "core", Err: nats.ErrNoResponders}
	srv := newBroodScheduleTestServer(&stubBroodSchedules{
		createErr: failure, getErr: failure, deleteErr: failure, suspendErr: failure,
	})
	admin := &auth.Claims{Subject: "admin", Groups: []string{"admins"}}
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodPost, "/brood-schedules", `{"namespace":"team-ns","name":"s","spec":{"schedule":"*/5 * * * *","template":{"targets":{"names":["ctrl-1"]},"action":{"verb":"reconcile"}}}}`},
		{http.MethodGet, "/brood-schedules/team-ns/s", ""},
		{http.MethodDelete, "/brood-schedules/team-ns/s", ""},
		{http.MethodPost, "/brood-schedules/team-ns/s/suspend", `{"suspend":true}`},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req = req.WithContext(auth.ContextWithClaims(req.Context(), admin))
			w := httptest.NewRecorder()
			srv.handleBroodSchedules(w, req)
			assertNoOperator(t, w, "core")
		})
	}
}

func TestBusBroodSchedules_NoResponderNamesTheOperator(t *testing.T) {
	f := &busBroodSchedules{
		localCluster: "core",
		logger:       slog.Default(),
		request: func(string, []byte, time.Duration) ([]byte, error) {
			return nil, nats.ErrNoResponders
		},
	}
	err := f.Delete(context.Background(), "", "team-ns", "s")
	var unreachable *ErrClusterUnreachable
	if !errors.As(err, &unreachable) || unreachable.Cluster != "core" {
		t.Fatalf("err = %v, want ErrClusterUnreachable naming core", err)
	}
	if err.Error() != noOperatorText("core") {
		t.Errorf("err = %q, want the no-operator text", err.Error())
	}
}

func TestBusBroodOps_NoResponderRowCarriesTheCode(t *testing.T) {
	f := &busBroodOps{
		localCluster: "core",
		logger:       slog.Default(),
		request: func(string, []byte, time.Duration) ([]byte, error) {
			return nil, nats.ErrNoResponders
		},
	}
	spec := map[string]v1alpha1.BroodOperationSpec{"member-b": {}}
	created := f.Create(context.Background(), []string{"member-b"}, "team-ns", "op", spec, "alice")
	canceled := f.Cancel(context.Background(), []string{"member-b"}, "team-ns", "op")
	previewed := f.Preview(context.Background(), []string{"member-b"}, "team-ns", spec)
	rows := []broodReply{
		{code: created[0].Code, err: created[0].Error},
		{code: canceled[0].Code, err: canceled[0].Error},
		{code: previewed[0].Code, err: previewed[0].Error},
	}
	for i, r := range rows {
		if r.code != codeOperatorUnavailable || r.err != noOperatorText("member-b") {
			t.Errorf("row %d = %+v, want the no-operator code and text", i, r)
		}
	}
}

func TestBroodHandlers_NoOperatorOnEveryFailedClusterIs503(t *testing.T) {
	body := `{"spec":{"action":{"verb":"reconcile"},"targets":{"selector":{},"namespaces":["all"]}},"clusters":["core","member-b"]}`
	for _, path := range []string{"/brood-operations", "/brood-operations/preview"} {
		t.Run(path, func(t *testing.T) {
			ops := &countingBroodOps{noOperator: map[string]bool{"core": true, "member-b": true}}
			srv := newBroodTestServer()
			srv.deps.Brood = broodWithMembers()
			srv.deps.BroodOps = ops
			w := postBroodAsAdmin(srv, path, body)
			if w.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503: %s", w.Code, w.Body.String())
			}
			var resp struct {
				Code     string `json:"code"`
				Clusters []struct {
					Cluster string `json:"cluster"`
					Code    string `json:"code"`
				} `json:"clusters"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.Code != codeOperatorUnavailable || len(resp.Clusters) != 2 {
				t.Fatalf("body = %s, want the operator_unavailable code and two rows", w.Body.String())
			}
			assertSpecStatus(t, w, http.MethodPost, "/api/v1"+path)
			for _, row := range resp.Clusters {
				if row.Code != codeOperatorUnavailable {
					t.Errorf("row %s code = %q, want %q", row.Cluster, row.Code, codeOperatorUnavailable)
				}
			}

			ops = &countingBroodOps{
				noOperator:  map[string]bool{"core": true},
				unreachable: map[string]bool{"member-b": true},
			}
			srv.deps.BroodOps = ops
			if w := postBroodAsAdmin(srv, path, body); w.Code != http.StatusBadGateway {
				t.Errorf("a timeout row with a no-operator row: status = %d, want 502: %s", w.Code, w.Body.String())
			}

			// The 503 of a missing store keeps the Error body, which the same
			// spec entry declares.
			srv.deps.BroodOps = nil
			w = postBroodAsAdmin(srv, path, body)
			if w.Code != http.StatusServiceUnavailable {
				t.Fatalf("no store: status = %d, want 503: %s", w.Code, w.Body.String())
			}
			assertSpecStatus(t, w, http.MethodPost, "/api/v1"+path)
		})
	}
}
