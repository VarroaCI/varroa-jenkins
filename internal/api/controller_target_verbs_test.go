package api

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// fakeCellRecordStore answers the cell usage read. Other reads panic, because
// the embedded Reader is nil.
type fakeCellRecordStore struct {
	recordstore.Reader
}

func (fakeCellRecordStore) CellUsage(context.Context, string, string, string) (recordstore.CellUsage, error) {
	return recordstore.CellUsage{}, nil
}

// verbFixture grants sel-user every controller verb through a tenant=a
// selector, and rolebindings read cluster-wide, so the cell grants read
// reaches its answer. The member-b twin (tenant=b) has a core twin (tenant=a)
// with the same name. The member-b solo (tenant=a) has no core twin. Only solo
// is a cell.
func verbFixture(t *testing.T) (*Server, *auth.Claims) {
	t.Helper()
	verbs := []string{"read", "update", "delete", "manage", "approve-restart", "approve-deletion", "break-glass"}
	roles := []*v1alpha1.VarroaRole{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "sel-role"},
			Spec: v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{
				{Resources: []string{"controllers"}, Verbs: verbs},
			}},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "rb-reader"},
			Spec: v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{
				{Resources: []string{"rolebindings"}, Verbs: []string{"read"}},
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
			ObjectMeta: metav1.ObjectMeta{Name: "rb-binding"},
			Spec: v1alpha1.VarroaRoleBindingSpec{
				Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "sel-user"}},
				RoleRef:  "rb-reader",
			},
		},
	}
	coreTwin := ctrl("twin", map[string]string{"tenant": "a"})
	solo := ctrl("solo", map[string]string{"tenant": "a"})
	solo.Spec.Cell = &v1alpha1.CellSpec{Enabled: true}
	b := &selectorBrood{rows: map[string][]*v1alpha1.Controller{
		"core":     {coreTwin},
		"member-b": {ctrl("twin", map[string]string{"tenant": "b"}), solo},
	}}
	a := NewAuthorizer(testResolverWithControllers(roles, bindings, []*v1alpha1.Controller{coreTwin}), false)
	srv := NewServer(&Dependencies{
		Logger:            slog.Default(),
		Authorizer:        a,
		Brood:             b,
		Reconciler:        fakeReconcilerAPI{},
		RecordStore:       fakeCellRecordStore{},
		ActivityPublisher: &recordingActivitySink{},
	})
	return srv, &auth.Claims{Subject: "sel-user"}
}

// Each write verb on a member controller. The same-name twin is refused, and
// the member with no core twin is allowed.
func TestControllerVerbs_MemberSelector(t *testing.T) {
	type verb struct {
		name   string
		method string
		body   string
		call   func(srv *Server, w http.ResponseWriter, r *http.Request, name string)
	}
	const cluster, ns = "member-b", "tenant"
	verbs := []verb{
		{"update", http.MethodPatch, `{"spec":{"version":"2"}}`, func(s *Server, w http.ResponseWriter, r *http.Request, n string) {
			s.handleUpdateController(w, r, cluster, ns, n)
		}},
		{"delete", http.MethodDelete, "", func(s *Server, w http.ResponseWriter, r *http.Request, n string) {
			s.handleDeleteController(w, r, cluster, ns, n)
		}},
		{"approve restart", http.MethodPost, `{"action":"restart"}`, func(s *Server, w http.ResponseWriter, r *http.Request, n string) {
			s.handleApproveRestart(w, r, cluster, ns, n)
		}},
		{"approve deletion", http.MethodPost, `{"path":"jobs/foo"}`, func(s *Server, w http.ResponseWriter, r *http.Request, n string) {
			s.handleApproveDeletion(w, r, cluster, ns, n)
		}},
		{"break-glass", http.MethodPost, `{"reason":"incident"}`, func(s *Server, w http.ResponseWriter, r *http.Request, n string) {
			s.handleBreakGlass(w, r, cluster, ns, n)
		}},
		{"reprovision", http.MethodPost, "", func(s *Server, w http.ResponseWriter, r *http.Request, n string) {
			s.handleReprovision(w, r, cluster, ns, n)
		}},
		{"restart", http.MethodPost, "", func(s *Server, w http.ResponseWriter, r *http.Request, n string) {
			s.handleRestartController(w, r, cluster, ns, n)
		}},
		{"wake", http.MethodPost, "", func(s *Server, w http.ResponseWriter, r *http.Request, n string) {
			s.handleWake(w, r, cluster, ns, n)
		}},
	}
	for _, v := range verbs {
		t.Run(v.name, func(t *testing.T) {
			srv, sel := verbFixture(t)
			run := func(name string) int {
				req := httptest.NewRequest(v.method, "/clusters/member-b/controllers/tenant/"+name, strings.NewReader(v.body))
				req = req.WithContext(auth.ContextWithClaims(req.Context(), sel))
				w := httptest.NewRecorder()
				func() {
					defer func() {
						if p := recover(); p != nil {
							t.Fatalf("%s on %s panicked: %v", v.name, name, p)
						}
					}()
					v.call(srv, w, req, name)
				}()
				return w.Code
			}
			if got := run("twin"); got != http.StatusForbidden {
				t.Errorf("%s on member-b/tenant/twin (same-name pair, labels do not match) = %d, want 403", v.name, got)
			}
			if got := run("solo"); got == http.StatusForbidden {
				t.Errorf("%s on member-b/tenant/solo (no core twin, labels match) = 403, want past the gate", v.name)
			}
		})
	}
}

// The cell usage and grants reads, and the plugins route, on the same pair.
func TestControllerReads_MemberSelector(t *testing.T) {
	const cluster, ns = "member-b", "tenant"

	t.Run("cell usage", func(t *testing.T) {
		srv, sel := verbFixture(t)
		ctx := auth.ContextWithClaims(context.Background(), sel)
		if _, serr := srv.CellUsage(ctx, sel, cluster, ns, "twin"); serr == nil || serr.Status != http.StatusNotFound {
			t.Errorf("cell usage of member-b/tenant/twin = %v, want 404 from the gate", serr)
		}
		if _, serr := srv.CellUsage(ctx, sel, cluster, ns, "solo"); serr != nil {
			t.Errorf("cell usage of member-b/tenant/solo refused: %+v", serr)
		}
	})

	t.Run("cell grants", func(t *testing.T) {
		srv, sel := verbFixture(t)
		ctx := auth.ContextWithClaims(context.Background(), sel)
		if _, serr := srv.CellGrants(ctx, sel, cluster, ns, "twin"); serr == nil || serr.Status != http.StatusNotFound {
			t.Errorf("cell grants of member-b/tenant/twin = %v, want 404 from the gate", serr)
		}
		if _, serr := srv.CellGrants(ctx, sel, cluster, ns, "solo"); serr != nil {
			t.Errorf("cell grants of member-b/tenant/solo refused: %+v", serr)
		}
	})

	t.Run("plugins", func(t *testing.T) {
		srv, sel := verbFixture(t)
		get := func(name string) int {
			req := httptest.NewRequest(http.MethodGet, "/clusters/member-b/controllers/tenant/"+name+"/plugins", nil)
			req = req.WithContext(auth.ContextWithClaims(req.Context(), sel))
			w := httptest.NewRecorder()
			srv.handleControllerPlugins(w, req, cluster, ns, name)
			return w.Code
		}
		if got := get("twin"); got != http.StatusForbidden {
			t.Errorf("plugins of member-b/tenant/twin = %d, want 403", got)
		}
		if got := get("solo"); got == http.StatusForbidden {
			t.Errorf("plugins of member-b/tenant/solo = 403, want past the gate")
		}
	})
}
