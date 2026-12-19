package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api/sse"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// gateClass names the class of a status: the caller is allowed, refused, or
// the gate cannot decide now.
func gateClass(code int) string {
	switch {
	case code >= 200 && code < 300:
		return "allowed"
	case code == http.StatusForbidden || code == http.StatusNotFound:
		return "refused"
	case code >= 500:
		return "unknown"
	default:
		return http.StatusText(code)
	}
}

// mintStatus mints a ticket of scope for claims and answers the status.
func mintStatus(srv *Server, claims *auth.Claims, scope string) int {
	req := httptest.NewRequest(http.MethodPost, "/stream/ticket", strings.NewReader(`{"scope":"`+scope+`"}`)).
		WithContext(authContext(claims))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.handleStreamTicket(w, req)
	return w.Code
}

// openStatus opens a stream for claims over a request context that has
// ended, so an allowed stream returns at once. It answers the status.
func openStatus(t *testing.T, claims *auth.Claims, target string, serve func(http.ResponseWriter, *http.Request)) int {
	t.Helper()
	ctx, cancel := context.WithCancel(authContext(claims))
	cancel()
	req := httptest.NewRequest(http.MethodGet, target, nil).WithContext(ctx)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		serve(w, req)
	}()
	select {
	case <-done:
	case <-time.After(failAfter):
		t.Fatalf("the stream %s did not return for an ended request", target)
	}
	return w.Code
}

// gateParityCase is one caller of one stream scope.
type gateParityCase struct {
	name   string
	scope  string
	want   string
	claims *auth.Claims
	server func(t *testing.T) *Server
	open   func(srv *Server) func(http.ResponseWriter, *http.Request)
}

// controllerParityServer wires the controller scope over one binding and a
// brood whose member answers each label read with err, or with no labels.
func controllerParityServer(t *testing.T, role *v1alpha1.VarroaRole, binding *v1alpha1.VarroaRoleBinding, err error) *Server {
	t.Helper()
	authz, _ := revocableAuthorizer([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{binding})
	brood := &labelBrood{}
	brood.answer(nil, err)
	return NewServer(&Dependencies{
		Authorizer:   authz,
		Broadcaster:  newRecordSource(),
		Brood:        brood,
		TicketIssuer: newTicketIssuerForTest(t),
		Logger:       quietLogger(),
	})
}

// assistantParityServer creates one session of the viewer and answers the
// server and the session id. A false use drops the viewer's assistant:use.
func assistantParityServer(t *testing.T, use bool) (*Server, string) {
	t.Helper()
	f := newAssistantFixture(t, assistantTextTurn("answer"))
	f.deps.Broadcaster = sse.NewBroadcaster()
	created := f.do(t, f.viewer, http.MethodPost, "/assistant/sessions", map[string]any{"message": "hello"})
	var sess assistantSessionJSON
	decodeBody(t, created, &sess)
	f.rt.Wait()
	if !use {
		role := &v1alpha1.VarroaRole{
			ObjectMeta: metav1.ObjectMeta{Name: "other"},
			Spec:       v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{{Resources: []string{"catalogitems"}, Verbs: []string{"read"}}}},
		}
		binding := &v1alpha1.VarroaRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "other-b"},
			Spec:       v1alpha1.VarroaRoleBindingSpec{Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "viewer-user"}}, RoleRef: "other"},
		}
		f.deps.Authorizer, _ = revocableAuthorizer([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{binding})
	}
	f.deps.TicketIssuer = newTicketIssuerForTest(t)
	return NewServer(f.deps), sess.ID
}

// TestStreamGates_MintAndStreamAgree proves that for each stream scope the
// ticket mint and the stream open give the same class of answer to the same
// caller. A mint that admits a caller whom the stream refuses makes the
// dashboard open the stream again with no end, because an EventSource shows
// no status.
func TestStreamGates_MintAndStreamAgree(t *testing.T) {
	unreachable := &ErrClusterUnreachable{Cluster: "member-b", Err: errors.New("no responders")}
	viewer := &auth.Claims{Subject: "viewer-user", PreferredUsername: "viewer", IssuedAt: time.Now()}
	stranger := &auth.Claims{Subject: "viewer2-user", IssuedAt: time.Now()}
	broodViewer := &auth.Claims{Subject: "v", Groups: []string{"v"}}
	var assistantID string

	controllerOpen := func(cluster string) func(*Server) func(http.ResponseWriter, *http.Request) {
		return func(srv *Server) func(http.ResponseWriter, *http.Request) {
			return func(w http.ResponseWriter, r *http.Request) {
				srv.handleControllerEvents(w, r, cluster, "ns-a", "ctrl1")
			}
		}
	}
	broodOpOpen := func(ns string) func(*Server) func(http.ResponseWriter, *http.Request) {
		return func(srv *Server) func(http.ResponseWriter, *http.Request) {
			return func(w http.ResponseWriter, r *http.Request) {
				srv.handleBroodStreamWithPoll(w, r, ns, "test-op", time.Millisecond, time.Minute)
			}
		}
	}
	broodOpServer := func(t *testing.T) *Server {
		srv := newBroodStreamTestServer(&stubBroodOps{getFunc: runningBroodOp})
		srv.deps.TicketIssuer = newTicketIssuerForTest(t)
		srv.deps.Logger = quietLogger()
		return srv
	}
	runServer := func(verbsOn string) func(t *testing.T) *Server {
		return func(t *testing.T) *Server {
			reader := newFakeRecordReader()
			reader.addRun(recordstore.Run{RunID: "r1", Tenant: "test-ns/ctrl-a", JobPath: "svc/main", Status: recordstore.StatusRunning})
			srv := pipelinesTestServer(newFakeResourceClient(), pipelineGrantAuthorizer([]string{"read"}, verbsOn), reader, newRunLogTestStore(t))
			srv.deps.TicketIssuer = newTicketIssuerForTest(t)
			srv.deps.Logger = quietLogger()
			return srv
		}
	}
	// The run stream reads its log blobs after the gate. The gate is
	// resolveRunOrNotFound, so the open below stops after the gate.
	runOpen := func(srv *Server) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			if _, _, ok := srv.resolveRunOrNotFound(w, r, auth.ClaimsFromContext(r.Context()), "r1"); ok {
				w.WriteHeader(http.StatusOK)
			}
		}
	}
	tenantServer := func(resolver TenantResolver) func(t *testing.T) *Server {
		return func(t *testing.T) *Server {
			srv := streamTestServer(resolver, pipelineGrantAuthorizer([]string{"read"}, "alpha"), &runFanoutStub{})
			srv.deps.TicketIssuer = newTicketIssuerForTest(t)
			srv.deps.Logger = quietLogger()
			return srv
		}
	}
	tenantOpen := func(srv *Server) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("tenant", "alpha")
			srv.handleTenantRunStream(w, r)
		}
	}
	fleetServerOf := func(tenants ...*v1alpha1.Tenant) func(t *testing.T) *Server {
		return func(t *testing.T) *Server {
			srv := fleetServer(t, pipelineGrantAuthorizer([]string{"read"}, "pay"), &fakeRecordReader{}, tenants...)
			srv.deps.RunFanout = &runFanoutStub{}
			srv.deps.TicketIssuer = newTicketIssuerForTest(t)
			srv.deps.Logger = quietLogger()
			return srv
		}
	}
	fleetOpen := func(srv *Server) func(http.ResponseWriter, *http.Request) { return srv.handleFleetRunStream }
	assistantServer := func(use bool) func(t *testing.T) *Server {
		return func(t *testing.T) *Server {
			srv, id := assistantParityServer(t, use)
			assistantID = id
			return srv
		}
	}
	assistantOpen := func(srv *Server) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("id", assistantID)
			srv.handleStreamAssistantEvents(w, r)
		}
	}
	broodServer := func(namespaces ...string) func(t *testing.T) *Server {
		return func(t *testing.T) *Server {
			role, binding := controllerReader(namespaces...)
			return controllerParityServer(t, role, binding, nil)
		}
	}

	cases := []gateParityCase{
		{name: "brood: a cluster-wide reader", scope: "brood", want: "allowed", claims: userAClaims(), server: broodServer(),
			open: func(srv *Server) func(http.ResponseWriter, *http.Request) { return srv.handleBroodStreamSSE }},
		{name: "brood: a namespace reader", scope: "brood", want: "refused", claims: userAClaims(), server: broodServer("ns-a"),
			open: func(srv *Server) func(http.ResponseWriter, *http.Request) { return srv.handleBroodStreamSSE }},
		{name: "controller: a reader of the namespace", scope: "controller:core/ns-a/ctrl1", want: "allowed", claims: userAClaims(),
			server: func(t *testing.T) *Server {
				role, binding := controllerReader("ns-a")
				return controllerParityServer(t, role, binding, nil)
			}, open: controllerOpen("core")},
		{name: "controller: a reader of another namespace", scope: "controller:core/ns-a/ctrl1", want: "refused", claims: userAClaims(),
			server: func(t *testing.T) *Server {
				role, binding := controllerReader("ns-b")
				return controllerParityServer(t, role, binding, nil)
			}, open: controllerOpen("core")},
		{name: "controller: a selector reader of a member that does not answer", scope: "controller:member-b/ns-a/ctrl1", want: "unknown", claims: userAClaims(),
			server: func(t *testing.T) *Server {
				role, binding := selectorReader()
				return controllerParityServer(t, role, binding, unreachable)
			}, open: controllerOpen("member-b")},
		{name: "broodop: a reader of the namespace", scope: "broodop:ns/test-op", want: "allowed", claims: broodViewer,
			server: broodOpServer, open: broodOpOpen("ns")},
		{name: "broodop: a reader who is no admin, in the operator namespace", scope: "broodop:operator-ns/test-op", want: "refused", claims: broodViewer,
			server: broodOpServer, open: broodOpOpen("operator-ns")},
		{name: "run: a reader of the tenant", scope: "run:r1", want: "allowed", claims: testClaims(),
			server: runServer("test-ns/ctrl-a"), open: runOpen},
		{name: "run: a reader of another tenant", scope: "run:r1", want: "refused", claims: testClaims(),
			server: runServer("other-ns/ctrl-z"), open: runOpen},
		{name: "pipelines: a reader of the tenant", scope: "pipelines:alpha", want: "allowed", claims: testClaims(),
			server: tenantServer(fixedTenantResolver{refs: []TenantRef{{Cluster: "core", Tenant: "alpha", Folder: "alpha"}}}), open: tenantOpen},
		{name: "pipelines: a caller who reads no tenant of it", scope: "pipelines:alpha", want: "refused", claims: testClaims(),
			server: tenantServer(refusingTenantResolver{}), open: tenantOpen},
		{name: "pipelines-runs: a reader of one tenant", scope: "pipelines-runs", want: "allowed", claims: resolverClaims,
			server: fleetServerOf(pipelinesTenant("pay", true, "core", "ns", "c1")), open: fleetOpen},
		{name: "pipelines-runs: a caller who reads no tenant", scope: "pipelines-runs", want: "refused", claims: resolverClaims,
			server: fleetServerOf(), open: fleetOpen},
		{name: "assistant: the owner", scope: "assistant:", want: "allowed", claims: viewer,
			server: assistantServer(true), open: assistantOpen},
		{name: "assistant: the owner without assistant:use", scope: "assistant:", want: "refused", claims: viewer,
			server: assistantServer(false), open: assistantOpen},
		{name: "assistant: another user", scope: "assistant:", want: "refused", claims: stranger,
			server: assistantServer(true), open: assistantOpen},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := tc.server(t)
			scope := tc.scope
			if scope == "assistant:" {
				scope += assistantID
			}
			mint := gateClass(mintStatus(srv, tc.claims, scope))
			open := gateClass(openStatus(t, tc.claims, "/stream", tc.open(srv)))
			if mint != open {
				t.Fatalf("the mint answers %s and the stream answers %s", mint, open)
			}
			if mint != tc.want {
				t.Fatalf("both answer %s, want %s", mint, tc.want)
			}
		})
	}
}
