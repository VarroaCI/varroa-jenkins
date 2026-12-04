package api

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// selectorAuthorizer returns an Authorizer whose only binding is sel for
// sel-user. The role grants read and manage. The informer holds the objects.
func selectorAuthorizer(sel *metav1.LabelSelector, informer ...*v1alpha1.Controller) *Authorizer {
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
			Scope:    &v1alpha1.VarroaRoleBindingScope{ControllerSelector: sel},
		},
	}}
	return NewAuthorizer(testResolverWithControllers(roles, bindings, informer), false)
}

// A member reply that names no controller, or another one, must not supply
// labels. An empty label set matches notIn and !key, so without this check
// those selectors would admit the controller.
func TestControllerTarget_MemberReplyNotOwnFailsClosed(t *testing.T) {
	notIn := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
		{Key: "tenant", Operator: metav1.LabelSelectorOpNotIn, Values: []string{"a"}},
	}}
	absent := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
		{Key: "tenant", Operator: metav1.LabelSelectorOpDoesNotExist},
	}}
	const key = "member-b/tenant/solo"
	bad := map[string]*v1alpha1.Controller{
		"item: null":   nil,
		"empty object": {},
		"other name":   {ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "other"}},
	}
	for selName, sel := range map[string]*metav1.LabelSelector{"notIn": notIn, "!key": absent} {
		for reply, obj := range bad {
			t.Run(selName+"/"+reply, func(t *testing.T) {
				a := selectorAuthorizer(sel)
				b := &selectorBrood{replies: map[string]*v1alpha1.Controller{key: obj}}
				deps := &Dependencies{Authorizer: a, Brood: b}
				target := deps.ControllerTarget(context.Background(), "member-b", "tenant", "solo")
				if a.CanReadController(&auth.Claims{Subject: "sel-user"}, target) {
					t.Fatalf("a %s reply granted the selector", reply)
				}
			})
		}
	}
}

// A valid member reply still feeds its own labels to the selector.
func TestControllerTarget_MemberReplyValidLabelsMatch(t *testing.T) {
	absent := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
		{Key: "tenant", Operator: metav1.LabelSelectorOpDoesNotExist},
	}}
	a := selectorAuthorizer(absent)
	b := &selectorBrood{replies: map[string]*v1alpha1.Controller{
		"member-b/tenant/solo": {ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "solo"}},
	}}
	deps := &Dependencies{Authorizer: a, Brood: b}
	if !a.CanReadController(&auth.Claims{Subject: "sel-user"}, deps.ControllerTarget(context.Background(), "member-b", "tenant", "solo")) {
		t.Fatal("a valid reply with no tenant label was refused by DoesNotExist")
	}
}

func TestStreamTicket_ControllerScope_UnknownClusterRefused(t *testing.T) {
	a, b, sel, _ := selectorFixture()
	srv := NewServer(&Dependencies{Logger: slog.Default(), Authorizer: a, Brood: b, TicketIssuer: newTicketIssuerForTest(t)})

	req := httptest.NewRequest(http.MethodPost, "/stream/ticket?scope=controller:nope/tenant/twin", nil)
	req = req.WithContext(auth.ContextWithClaims(req.Context(), sel))
	w := httptest.NewRecorder()
	srv.handleStreamTicket(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("ticket for unknown cluster = %d, want 404: %s", w.Code, w.Body.String())
	}
}

// A local scope reads the informer labels. A match mints, and no match does not.
func TestStreamTicket_LocalSelectorMatchAndNoMatch(t *testing.T) {
	sel := &metav1.LabelSelector{MatchLabels: map[string]string{"tenant": "a"}}
	match := ctrl("twin", map[string]string{"tenant": "a"})
	other := ctrl("other", map[string]string{"tenant": "b"})
	a := selectorAuthorizer(sel, match, other)
	srv := NewServer(&Dependencies{Logger: slog.Default(), Authorizer: a, Brood: &selectorBrood{}, TicketIssuer: newTicketIssuerForTest(t)})

	for _, tc := range []struct {
		scope string
		want  int
	}{
		{"controller:core/tenant/twin", http.StatusOK},
		{"controller:core/tenant/other", http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodPost, "/stream/ticket?scope="+tc.scope, nil)
		req = req.WithContext(auth.ContextWithClaims(req.Context(), &auth.Claims{Subject: "sel-user"}))
		w := httptest.NewRecorder()
		srv.handleStreamTicket(w, req)
		if w.Code != tc.want {
			t.Errorf("ticket %s = %d, want %d: %s", tc.scope, w.Code, tc.want, w.Body.String())
		}
	}
}
