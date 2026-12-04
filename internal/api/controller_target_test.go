package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// selectorBrood serves Controllers of two clusters from memory. core is the
// local cluster, member-b is a member. Each Get appends "get <cluster>" to
// calls. Any method the test does not use panics, because Brood is nil.
type selectorBrood struct {
	Brood
	rows   map[string][]*v1alpha1.Controller // cluster -> controllers
	getErr map[string]error
	// replies overrides Get for "cluster/ns/name". A nil value is a nil reply.
	replies map[string]*v1alpha1.Controller
	calls   []string
}

func (b *selectorBrood) LocalCluster() string { return "core" }

func (b *selectorBrood) IsKnown(_ context.Context, c string) bool {
	return c == "core" || c == "member-b"
}

func (b *selectorBrood) Clusters(_ context.Context) ([]ClusterInfo, error) {
	return []ClusterInfo{
		{ClusterInfo: bus.ClusterInfo{Name: "core", State: "active"}, Core: true, Healthy: true},
		{ClusterInfo: bus.ClusterInfo{Name: "member-b", State: "active"}, Healthy: true},
	}, nil
}

func (b *selectorBrood) ListAll(_ context.Context, ns, clusterFilter string) ([]ClusterController, []ClusterFanoutStatus, error) {
	clusters := []string{"core", "member-b"}
	if clusterFilter != "" {
		clusters = []string{clusterFilter}
	}
	var rows []ClusterController
	statuses := make([]ClusterFanoutStatus, 0, len(clusters))
	for _, c := range clusters {
		b.calls = append(b.calls, "list "+c)
		for _, cr := range b.rows[c] {
			if ns == "" || cr.Namespace == ns {
				rows = append(rows, ClusterController{Cluster: c, CR: cr})
			}
		}
		statuses = append(statuses, ClusterFanoutStatus{Name: c, OK: true})
	}
	return rows, statuses, nil
}

func (b *selectorBrood) Get(_ context.Context, cluster, ns, name string) (*v1alpha1.Controller, error) {
	b.calls = append(b.calls, "get "+cluster)
	if err := b.getErr[cluster]; err != nil {
		return nil, err
	}
	if reply, ok := b.replies[cluster+"/"+ns+"/"+name]; ok {
		return reply, nil
	}
	for _, cr := range b.rows[cluster] {
		if cr.Namespace == ns && cr.Name == name {
			return cr, nil
		}
	}
	return nil, &BroodError{Code: bus.CodeNotFound, Msg: "controller not found"}
}

func (b *selectorBrood) Update(_ context.Context, cluster, ns, name string, _ json.RawMessage, _ string, _ bool) (*v1alpha1.Controller, []bus.Check, []bus.UnappliedRemoval, error) {
	b.calls = append(b.calls, "update "+cluster)
	return &v1alpha1.Controller{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}, nil, nil, nil
}

func (b *selectorBrood) Delete(_ context.Context, cluster, _, _ string) error {
	b.calls = append(b.calls, "delete "+cluster)
	return nil
}

func (b *selectorBrood) DeletePod(_ context.Context, cluster, _, _ string) error {
	b.calls = append(b.calls, "deletepod "+cluster)
	return nil
}

func (b *selectorBrood) countCalls(prefix string) int {
	n := 0
	for _, c := range b.calls {
		if c == prefix {
			n++
		}
	}
	return n
}

// selectorFixture returns the roles, bindings, and controllers of the
// selector tests. sel-user holds read and manage through a tenant=a selector.
// admin-user holds every verb cluster-wide. The core cluster has tenant/twin
// with tenant=a. member-b has tenant/twin with tenant=b and tenant/solo with tenant=a.
func selectorFixture() (*Authorizer, *selectorBrood, *auth.Claims, *auth.Claims) {
	roles := []*v1alpha1.VarroaRole{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "sel-role"},
			Spec: v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{
				{Resources: []string{"controllers"}, Verbs: []string{"read", "manage"}},
			}},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "admin-role"},
			Spec: v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{
				{Resources: []string{"*"}, Verbs: []string{"*"}},
			}},
		},
	}
	bindings := []*v1alpha1.VarroaRoleBinding{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "sel-binding"},
			Spec: v1alpha1.VarroaRoleBindingSpec{
				Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "sel-user"}},
				RoleRef:  "sel-role",
				Scope: &v1alpha1.VarroaRoleBindingScope{
					ControllerSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"tenant": "a"}},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "admin-binding"},
			Spec: v1alpha1.VarroaRoleBindingSpec{
				Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "admin-user"}},
				RoleRef:  "admin-role",
			},
		},
	}
	coreTwin := ctrl("twin", map[string]string{"tenant": "a"})
	b := &selectorBrood{rows: map[string][]*v1alpha1.Controller{
		"core":     {coreTwin},
		"member-b": {ctrl("twin", map[string]string{"tenant": "b"}), ctrl("solo", map[string]string{"tenant": "a"})},
	}}
	a := NewAuthorizer(testResolverWithControllers(roles, bindings, []*v1alpha1.Controller{coreTwin}), false)
	return a, b, &auth.Claims{Subject: "sel-user"}, &auth.Claims{Subject: "admin-user"}
}

// ctrl returns a Controller of namespace tenant with the given name and labels.
func ctrl(name string, labels map[string]string) *v1alpha1.Controller {
	return &v1alpha1.Controller{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: name, Labels: labels}}
}

func TestControllerTarget_MemberSelectorReadsMemberLabels(t *testing.T) {
	a, b, sel, _ := selectorFixture()
	deps := &Dependencies{Authorizer: a, Brood: b}
	ctx := context.Background()

	if a.CanReadController(sel, deps.ControllerTarget(ctx, "member-b", "tenant", "twin")) {
		t.Fatal("selector allowed member-b/tenant/twin on the core twin's labels")
	}
	if !a.CanReadController(sel, deps.ControllerTarget(ctx, "member-b", "tenant", "solo")) {
		t.Fatal("selector denied member-b/tenant/solo, whose member labels match")
	}
	if !a.CanReadController(sel, deps.ControllerTarget(ctx, "core", "tenant", "twin")) {
		t.Fatal("selector denied the local core twin")
	}
	if b.countCalls("get core") != 0 {
		t.Fatalf("local target read the brood: calls = %v", b.calls)
	}
}

func TestControllerTarget_ClusterWideCallerReadsNoMemberLabels(t *testing.T) {
	a, b, _, admin := selectorFixture()
	deps := &Dependencies{Authorizer: a, Brood: b}

	if !a.CanReadController(admin, deps.ControllerTarget(context.Background(), "member-b", "tenant", "twin")) {
		t.Fatal("cluster-wide admin denied member-b/tenant/twin")
	}
	if len(b.calls) != 0 {
		t.Fatalf("cluster-wide caller read the brood: calls = %v", b.calls)
	}
}

func TestControllerTarget_MemberReadErrorFailsClosed(t *testing.T) {
	a, b, sel, _ := selectorFixture()
	b.getErr = map[string]error{"member-b": &ErrClusterUnreachable{Cluster: "member-b", Err: errors.New("no responders")}}
	deps := &Dependencies{Authorizer: a, Brood: b}

	if a.CanReadController(sel, deps.ControllerTarget(context.Background(), "member-b", "tenant", "solo")) {
		t.Fatal("a failed member label read granted the selector binding")
	}
}

func TestControllerTarget_OneTargetReadsOnce(t *testing.T) {
	a, b, sel, _ := selectorFixture()
	deps := &Dependencies{Authorizer: a, Brood: b}
	target := deps.ControllerTarget(context.Background(), "member-b", "tenant", "solo")

	if a.CanUpdateController(sel, target) {
		t.Fatal("sel-role grants no update verb, but update was allowed")
	}
	if !a.CanManageController(sel, target) {
		t.Fatal("manage denied on a matching member controller")
	}
	if got := b.countCalls("get member-b"); got != 1 {
		t.Fatalf("one target read the member %d times, want 1: calls = %v", got, b.calls)
	}
}

func TestClusterDispatch_MemberSelectorYAML(t *testing.T) {
	a, b, sel, _ := selectorFixture()
	srv := NewServer(&Dependencies{Logger: slog.Default(), Authorizer: a, Brood: b})

	for _, tc := range []struct {
		path string
		want int
	}{
		{"/clusters/member-b/controllers/tenant/twin/yaml", http.StatusForbidden},
		{"/clusters/member-b/controllers/tenant/solo/yaml", http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req = req.WithContext(auth.ContextWithClaims(req.Context(), sel))
		w := httptest.NewRecorder()
		srv.handleClusterDispatch(w, req)
		if w.Code != tc.want {
			t.Errorf("GET %s = %d, want %d: %s", tc.path, w.Code, tc.want, w.Body.String())
		}
	}
}

func TestClusterDispatch_MemberSelectorHibernate(t *testing.T) {
	a, b, sel, _ := selectorFixture()
	srv := NewServer(&Dependencies{Logger: slog.Default(), Authorizer: a, Brood: b})

	for _, tc := range []struct {
		path string
		want int
	}{
		{"/clusters/member-b/controllers/tenant/twin/hibernate", http.StatusForbidden},
		// The check passes. Reconciler is nil, so the handler stops after it.
		{"/clusters/member-b/controllers/tenant/solo/hibernate", http.StatusServiceUnavailable},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, nil)
		req = req.WithContext(auth.ContextWithClaims(req.Context(), sel))
		w := httptest.NewRecorder()
		srv.handleClusterDispatch(w, req)
		if w.Code != tc.want {
			t.Errorf("POST %s = %d, want %d: %s", tc.path, w.Code, tc.want, w.Body.String())
		}
	}
}

func TestHandleControllers_MemberRowsUseRowLabels(t *testing.T) {
	a, b, sel, _ := selectorFixture()
	srv, _ := newRoutingTestServer()
	srv.deps.Authorizer = a
	srv.deps.Brood = b

	req := httptest.NewRequest(http.MethodGet, "/controllers", nil)
	req = req.WithContext(auth.ContextWithClaims(req.Context(), sel))
	w := httptest.NewRecorder()
	srv.handleControllersFiltered(w, req, "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /controllers = %d: %s", w.Code, w.Body.String())
	}
	var body struct {
		Items []struct {
			Cluster   string `json:"cluster"`
			Namespace string `json:"namespace"`
			Name      string `json:"name"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	got := map[string]bool{}
	for _, it := range body.Items {
		got[it.Cluster+"/"+it.Namespace+"/"+it.Name] = true
	}
	for _, want := range []string{"core/tenant/twin", "member-b/tenant/solo"} {
		if !got[want] {
			t.Errorf("list dropped %s: %v", want, got)
		}
	}
	if got["member-b/tenant/twin"] {
		t.Error("list showed member-b/tenant/twin on the core twin's labels")
	}
	if b.countCalls("get core")+b.countCalls("get member-b") != 0 {
		t.Errorf("list read controllers one by one: calls = %v", b.calls)
	}
}

func TestSearch_MemberRowsUseRowLabels(t *testing.T) {
	a, b, sel, _ := selectorFixture()
	srv := NewServer(&Dependencies{Logger: slog.Default(), Authorizer: a, Brood: b})
	ctx := context.Background()

	resp, err := srv.Search(ctx, sel, "twin", "")
	if err != nil {
		t.Fatalf("search twin: %v", err)
	}
	for _, it := range resp.Items {
		if it.Type == "controller" && it.Cluster == "member-b" {
			t.Errorf("search showed member-b/tenant/twin: %+v", it)
		}
	}

	resp, err = srv.Search(ctx, sel, "solo", "")
	if err != nil {
		t.Fatalf("search solo: %v", err)
	}
	found := false
	for _, it := range resp.Items {
		if it.Type == "controller" && it.Cluster == "member-b" && it.Name == "solo" {
			found = true
		}
	}
	if !found {
		t.Errorf("search dropped member-b/tenant/solo: %+v", resp.Items)
	}
}

func TestStreamTicket_MemberSelector(t *testing.T) {
	a, b, sel, _ := selectorFixture()
	srv := NewServer(&Dependencies{Logger: slog.Default(), Authorizer: a, Brood: b, TicketIssuer: newTicketIssuerForTest(t)})

	for _, tc := range []struct {
		scope string
		want  int
	}{
		{"controller:member-b/tenant/twin", http.StatusForbidden},
		{"controller:member-b/tenant/solo", http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodPost, "/stream/ticket?scope="+tc.scope, nil)
		req = req.WithContext(auth.ContextWithClaims(req.Context(), sel))
		w := httptest.NewRecorder()
		srv.handleStreamTicket(w, req)
		if w.Code != tc.want {
			t.Errorf("ticket %s = %d, want %d: %s", tc.scope, w.Code, tc.want, w.Body.String())
		}
	}
}

func TestCanCreateController_SelectorNeverGrants(t *testing.T) {
	roles := []*v1alpha1.VarroaRole{{
		ObjectMeta: metav1.ObjectMeta{Name: "creator"},
		Spec: v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{
			{Resources: []string{"controllers"}, Verbs: []string{"create"}},
		}},
	}}
	bindings := []*v1alpha1.VarroaRoleBinding{{
		ObjectMeta: metav1.ObjectMeta{Name: "creator-binding"},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "sel-user"}},
			RoleRef:  "creator",
			Scope: &v1alpha1.VarroaRoleBindingScope{
				ControllerSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"tenant": "a"}},
			},
		},
	}}
	coreTwin := ctrl("twin", map[string]string{"tenant": "a"})
	a := NewAuthorizer(testResolverWithControllers(roles, bindings, []*v1alpha1.Controller{coreTwin}), false)

	if a.CanCreateController(&auth.Claims{Subject: "sel-user"}, "tenant", "twin") {
		t.Fatal("a controllerSelector binding granted create")
	}
}

func TestCanReadActivityEvent_MemberEventFailsClosed(t *testing.T) {
	a, _, sel, _ := selectorFixture()
	twin := func(cluster string) activity.Event {
		return activity.Event{Cluster: cluster, Namespace: "tenant", Controller: "twin"}
	}

	if a.CanReadActivityEvent(sel, twin("member-b"), "core") {
		t.Error("a member event passed a selector binding on the core twin's labels")
	}
	if !a.CanReadActivityEvent(sel, twin("core"), "core") {
		t.Error("a core event of the matching twin was denied")
	}
	if !a.CanReadActivityEvent(sel, twin(""), "core") {
		t.Error("an event with no cluster was denied")
	}
}
