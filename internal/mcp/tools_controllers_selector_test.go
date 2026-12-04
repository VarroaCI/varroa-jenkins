package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/rbac"
)

// selectorDeps wires a caller that holds read and manage through a tenant=a
// controllerSelector. The core cluster has tenant/twin with tenant=a. member-b
// has tenant/twin with tenant=b and tenant/solo with tenant=a.
func selectorDeps(t *testing.T) (*api.Dependencies, *controllerBrood, *auth.Claims) {
	t.Helper()
	roles := []*v1alpha1.VarroaRole{{
		ObjectMeta: metav1.ObjectMeta{Name: "sel-role"},
		Spec: v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{
			{Resources: []string{"controllers"}, Verbs: []string{"read", "manage"}},
		}},
	}}
	bindings := []*v1alpha1.VarroaRoleBinding{{
		ObjectMeta: metav1.ObjectMeta{Name: "sel-binding"},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "sel-user"}},
			RoleRef:  "sel-role",
			Scope: &v1alpha1.VarroaRoleBindingScope{
				ControllerSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"tenant": "a"}},
			},
		},
	}}
	coreTwin := &v1alpha1.Controller{ObjectMeta: metav1.ObjectMeta{
		Namespace: "tenant", Name: "twin", ResourceVersion: "1", Labels: map[string]string{"tenant": "a"},
	}}
	deps := &api.Dependencies{
		Client:     &stubClient{},
		Store:      crdstore.NewFake(),
		Authorizer: api.NewAuthorizer(rbac.NewTestResolverWithControllers(roles, bindings, []*v1alpha1.Controller{coreTwin}), false),
	}
	crdstore.MustSeed(deps.Store.(*crdstore.Fake), coreTwin)
	b := withControllerBrood(deps)
	crdstore.MustSeed(b.member,
		&v1alpha1.Controller{ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "twin", ResourceVersion: "1", Labels: map[string]string{"tenant": "b"},
		}},
		&v1alpha1.Controller{ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "solo", ResourceVersion: "1", Labels: map[string]string{"tenant": "a"},
		}},
	)
	return deps, b, &auth.Claims{Subject: "sel-user"}
}

func TestGetController_MemberSelectorUsesMemberLabels(t *testing.T) {
	deps, _, sel := selectorDeps(t)

	denied := callToolAs(t, deps, sel, "get_controller", map[string]interface{}{
		"cluster": "member-b", "namespace": "tenant", "name": "twin",
	})
	if !denied.IsError || !strings.Contains(toolText(denied), "access denied") {
		t.Fatalf("member-b/tenant/twin: want access denied, got %+v", denied)
	}

	allowed := callToolAs(t, deps, sel, "get_controller", map[string]interface{}{
		"cluster": "member-b", "namespace": "tenant", "name": "solo",
	})
	if allowed.IsError {
		t.Fatalf("member-b/tenant/solo: want success, got %+v", allowed)
	}

	local := callToolAs(t, deps, sel, "get_controller", map[string]interface{}{
		"namespace": "tenant", "name": "twin",
	})
	if local.IsError {
		t.Fatalf("local tenant/twin: want success, got %+v", local)
	}
}

func TestListControllers_MemberRowsUseRowLabels(t *testing.T) {
	deps, b, sel := selectorDeps(t)

	tr := callToolAs(t, deps, sel, "list_controllers", map[string]interface{}{})
	if tr.IsError {
		t.Fatalf("list_controllers: %+v", tr)
	}
	var payload any
	if err := json.Unmarshal(tr.StructuredContent, &payload); err != nil {
		t.Fatalf("decode structuredContent: %v", err)
	}
	items, _ := payload.([]any)
	if m, ok := payload.(map[string]any); ok {
		items, _ = m["items"].([]any)
	}
	got := map[string]bool{}
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		cluster, _ := m["cluster"].(string)
		ns, _ := m["namespace"].(string)
		name, _ := m["name"].(string)
		got[cluster+"/"+ns+"/"+name] = true
	}
	for _, want := range []string{"core/tenant/twin", "member-b/tenant/solo"} {
		if !got[want] {
			t.Errorf("list_controllers dropped %s: %v", want, got)
		}
	}
	if got["member-b/tenant/twin"] {
		t.Error("list_controllers showed member-b/tenant/twin on the core twin's labels")
	}
	for _, c := range b.calls {
		if strings.HasPrefix(c, "get ") {
			t.Errorf("list_controllers read one controller: calls = %v", b.calls)
		}
	}
}

func TestHibernateController_MemberSelectorUsesMemberLabels(t *testing.T) {
	deps, _, sel := selectorDeps(t)

	denied := callToolAs(t, deps, sel, "hibernate_controller", map[string]interface{}{
		"cluster": "member-b", "namespace": "tenant", "name": "twin",
	})
	if got := toolText(denied); !strings.Contains(got, "access denied: missing controllers:manage permission") {
		t.Fatalf("member-b/tenant/twin: want manage denial, got %q", got)
	}

	passed := callToolAs(t, deps, sel, "hibernate_controller", map[string]interface{}{
		"cluster": "member-b", "namespace": "tenant", "name": "solo",
	})
	if got := toolText(passed); !strings.Contains(got, "reconciler not available") {
		t.Fatalf("member-b/tenant/solo: want the gate to pass, got %q", got)
	}
}
