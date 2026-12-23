package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// awaitingTenantObject builds a pipelines Tenant that has no cell yet.
func awaitingTenantObject(name string, namespaces ...string) *unstructured.Unstructured {
	obj := unplacedTenantObject(name, namespaces...)
	_ = unstructured.SetNestedMap(obj.Object, map[string]any{}, "spec", "pipelines")
	return obj
}

// awaitingRef is the reference of a pipelines Tenant that has no cell.
func awaitingRef(name string) TenantRef {
	return TenantRef{Cluster: "core", Tenant: name, TenantName: name, Folder: name}
}

// TestTenantResolver_AwaitingTenantUsesTheTenantGrant proves that a pipelines
// Tenant with no cell resolves to one tenant of its own name, and that a
// binding on a namespace of the Tenant does not pass the read check.
func TestTenantResolver_AwaitingTenantUsesTheTenantGrant(t *testing.T) {
	store := crdstore.NewFake()
	seedTenant(t, store, awaitingTenantObject("payments", "ns-a"))
	brood := fakeResolverBrood{controllers: []ClusterController{clusterController("core", "ns-a", "svc-a")}}

	refs, err := NewTenantTenantResolver(store, brood, resolverAuthorizer("payments")).
		Resolve(context.Background(), resolverClaims, "payments")
	if err != nil || len(refs) != 1 || refs[0] != awaitingRef("payments") {
		t.Errorf("tenant grant: refs = %+v, %v; want %+v", refs, err, awaitingRef("payments"))
	}

	_, err = NewTenantTenantResolver(store, brood, namespaceAuthorizer("ns-a")).
		Resolve(context.Background(), resolverClaims, "payments")
	assertNotFound(t, err)
}

// awaitingRecordReader is the fake reader with no Tenant agent spend and no
// job note.
type awaitingRecordReader struct{ *fakeRecordReader }

func (awaitingRecordReader) TenantAgentSpend(context.Context, string, time.Time) (recordstore.TenantAgentSpendRow, error) {
	return recordstore.TenantAgentSpendRow{}, nil
}

func (awaitingRecordReader) ListJobNotes(context.Context, string, string, string, int, time.Time) ([]recordstore.RunNote, error) {
	return nil, nil
}

// awaitingFixture is resolverFixture with the pipelines Tenant team-a, which has
// no cell.
func awaitingFixture(t *testing.T) (f *tenantAgentFixture, outsider, member *auth.Claims) {
	t.Helper()
	return resolverFixture(t, awaitingTenantObject("team-a", "ns-a", "ns-b"), "svc-a")
}

// resolverFixture is the agent task fixture with the real resolver. obj is the
// stored Tenant object, and nil stores none. The namespace ns-a holds one
// Controller. The caller outsider has only a binding on ns-a. The caller member
// has a binding on team-a.
func resolverFixture(t *testing.T, obj *unstructured.Unstructured, controller string) (f *tenantAgentFixture, outsider, member *auth.Claims) {
	t.Helper()
	f, _, _, _ = newTaskRunFixture(t)
	store := crdstore.NewFake()
	if obj != nil {
		seedTenant(t, store, obj)
	}
	brood := fakeResolverBrood{controllers: []ClusterController{clusterController("core", "ns-a", controller)}}

	role := &v1alpha1.VarroaRole{ObjectMeta: metav1.ObjectMeta{Name: "dev"}, Spec: v1alpha1.VarroaRoleSpec{
		APIRules: []v1alpha1.APIRule{
			{Resources: []string{"pipelines"}, Verbs: []string{"read", "write"}},
			{Resources: []string{"assistant"}, Verbs: []string{"use"}},
		},
	}}
	bind := func(subject string, scope v1alpha1.VarroaRoleBindingScope) *v1alpha1.VarroaRoleBinding {
		return &v1alpha1.VarroaRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: subject},
			Spec: v1alpha1.VarroaRoleBindingSpec{
				Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: subject}}, RoleRef: "dev", Scope: &scope,
			},
		}
	}
	authz := NewAuthorizer(testResolver([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{
		bind("outsider", v1alpha1.VarroaRoleBindingScope{Namespaces: []string{"ns-a"}}),
		bind("member", v1alpha1.VarroaRoleBindingScope{Tenants: []v1alpha1.TenantScope{{Name: "team-a"}}}),
	}), false)

	f.deps.Store = store
	f.deps.Brood = brood
	f.deps.Authorizer = authz
	f.deps.TenantResolver = NewTenantTenantResolver(store, brood, authz)
	f.deps.RecordStore = awaitingRecordReader{newFakeRecordReader()}
	f.deps.MiteRegistry = &fakeTriggerTransport{}
	f.deps.RunFanout = &runFanoutStub{}
	f.deps.TicketIssuer = newTicketIssuerForTest(t)
	f.router = NewRouter(f.deps)
	return f, &auth.Claims{Subject: "outsider"}, &auth.Claims{Subject: "member"}
}

// awaitingCall is one request on a Tenant with no cell. member is the status
// that a caller with the tenant grant gets.
type awaitingCall struct {
	method, path string
	body         any
	member       int
}

// checkAwaitingCalls proves that the outsider gets 404, and that the member gets
// the status of the call.
func checkAwaitingCalls(t *testing.T, calls []awaitingCall) {
	t.Helper()
	for _, c := range calls {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			f, outsider, member := awaitingFixture(t)
			rec := f.do(t, outsider, c.method, c.path, c.body)
			if rec.Code != http.StatusNotFound {
				t.Errorf("namespace binding = %d %s, want 404", rec.Code, rec.Body)
			}
			if rec = f.do(t, member, c.method, c.path, c.body); rec.Code != c.member {
				t.Errorf("tenant binding = %d %s, want %d", rec.Code, rec.Body, c.member)
			}
		})
	}
}

func TestAwaitingTenant_TenantAgentRoutes(t *testing.T) {
	checkAwaitingCalls(t, []awaitingCall{
		{http.MethodGet, "/pipelines/team-a/agent", nil, http.StatusOK},
		{http.MethodGet, "/pipelines/team-a/agent/sessions", nil, http.StatusOK},
		{http.MethodGet, "/pipelines/team-a/agent/capabilities", nil, http.StatusOK},
		{http.MethodPost, "/pipelines/team-a/agent/run", map[string]any{}, http.StatusAccepted},
	})
}

// TestAwaitingTenant_TenantAgentSession covers the session routes, which take
// the Tenant from the session row.
func TestAwaitingTenant_TenantAgentSession(t *testing.T) {
	f, outsider, member := awaitingFixture(t)
	path := "/assistant/sessions/" + f.newTenantSession(t, agent.StateRunning).ID.String()
	for _, c := range []awaitingCall{
		{http.MethodGet, path, nil, http.StatusOK},
		{http.MethodPost, path + "/cancel", nil, http.StatusAccepted},
	} {
		if rec := f.do(t, outsider, c.method, c.path, nil); rec.Code != http.StatusNotFound {
			t.Errorf("namespace binding %s = %d %s, want 404", c.method, rec.Code, rec.Body)
		}
		if rec := f.do(t, member, c.method, c.path, nil); rec.Code != c.member {
			t.Errorf("tenant binding %s = %d %s, want %d", c.method, rec.Code, rec.Body, c.member)
		}
	}
}

func TestAwaitingTenant_AgentTaskRoutes(t *testing.T) {
	checkAwaitingCalls(t, []awaitingCall{
		{http.MethodGet, "/pipelines/team-a/tasks", nil, http.StatusOK},
		{http.MethodGet, "/pipelines/team-a/tasks/review", nil, http.StatusOK},
		{http.MethodGet, "/pipelines/team-a/tasks/review/runs", nil, http.StatusOK},
		{http.MethodPost, "/pipelines/team-a/tasks", createBody("fresh", "", nil), http.StatusCreated},
		{http.MethodPut, "/pipelines/team-a/tasks/review", updateBody(), http.StatusOK},
		{http.MethodDelete, "/pipelines/team-a/tasks/review", nil, http.StatusNoContent},
		{http.MethodPost, "/pipelines/team-a/tasks/review/run", nil, http.StatusAccepted},
	})
}

func TestAwaitingTenant_PipelinesReads(t *testing.T) {
	checkAwaitingCalls(t, []awaitingCall{
		{http.MethodGet, "/pipelines/team-a", nil, http.StatusOK},
		{http.MethodGet, "/pipelines/team-a/jobs/build", nil, http.StatusOK},
		{http.MethodGet, "/pipelines/team-a/jobs/build/branches", nil, http.StatusOK},
		{http.MethodGet, "/pipelines/team-a/jobs/build/badge", nil, http.StatusOK},
		{http.MethodGet, "/pipelines/team-a/jobs/build/notes", nil, http.StatusOK},
		{http.MethodGet, "/pipelines/team-a/jobs/build/runs", nil, http.StatusOK},
		{http.MethodGet, "/pipelines/team-a/locks", nil, http.StatusOK},
		{http.MethodPost, "/pipelines/team-a/markers/validate", map[string]any{"marker": "template: x"}, http.StatusOK},
	})
}

// TestAwaitingTenant_PipelinesWritesNeedACell proves that a write which sends a
// command answers 409 to a member, and that no command goes out.
func TestAwaitingTenant_PipelinesWritesNeedACell(t *testing.T) {
	f, outsider, member := awaitingFixture(t)
	sent := &fakeTriggerTransport{}
	f.deps.MiteRegistry = sent
	f.router = NewRouter(f.deps)
	for _, c := range []awaitingCall{
		{http.MethodPost, "/pipelines/team-a/jobs/build/runs", map[string]any{}, http.StatusConflict},
		{http.MethodPost, "/pipelines/team-a/jobs/build/scan", map[string]any{}, http.StatusConflict},
		{http.MethodPost, "/pipelines/team-a/lint", map[string]any{"jenkinsfile": "pipeline {}"}, http.StatusConflict},
	} {
		if rec := f.do(t, outsider, c.method, c.path, c.body); rec.Code != http.StatusNotFound {
			t.Errorf("namespace binding %s = %d %s, want 404", c.path, rec.Code, rec.Body)
		}
		rec := f.do(t, member, c.method, c.path, c.body)
		if rec.Code != c.member || !strings.Contains(rec.Body.String(), "has no cell yet") {
			t.Errorf("tenant binding %s = %d %s, want %d", c.path, rec.Code, rec.Body, c.member)
		}
	}
	if len(sent.calls()) != 0 {
		t.Errorf("sent %d commands, want none", len(sent.calls()))
	}
}

func TestAwaitingTenant_RunStreamTicket(t *testing.T) {
	f, outsider, member := awaitingFixture(t)
	srv := NewServer(f.deps)
	if code := mintStatus(srv, outsider, "pipelines:team-a"); code == http.StatusOK {
		t.Error("a namespace binding got a stream ticket")
	}
	if code := mintStatus(srv, member, "pipelines:team-a"); code != http.StatusOK {
		t.Errorf("tenant binding = %d, want 200", code)
	}
}
