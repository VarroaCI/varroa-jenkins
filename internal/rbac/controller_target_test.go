package rbac

import (
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// selectorTargetFixture returns a role that grants controllers:read, a
// selector binding for user u (tenant=a), and the informer copy ns/x (tenant=a).
func selectorTargetFixture() ([]*v1alpha1.VarroaRole, []*v1alpha1.VarroaRoleBinding, []*v1alpha1.Controller) {
	roles := []*v1alpha1.VarroaRole{{
		ObjectMeta: metav1.ObjectMeta{Name: "viewer"},
		Spec: v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{
			{Resources: []string{"controllers"}, Verbs: []string{"read"}},
		}},
	}}
	bindings := []*v1alpha1.VarroaRoleBinding{{
		ObjectMeta: metav1.ObjectMeta{Name: "sel"},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "u"}},
			RoleRef:  "viewer",
			Scope: &v1alpha1.VarroaRoleBindingScope{
				ControllerSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"tenant": "a"}},
			},
		},
	}}
	controllers := []*v1alpha1.Controller{{
		ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "ns", Labels: map[string]string{"tenant": "a"}},
	}}
	return roles, bindings, controllers
}

func labelsTarget(ns, name string, labels map[string]string) ControllerTarget {
	return ControllerTarget{
		Namespace: ns,
		Name:      name,
		Labels:    func() (map[string]string, error) { return labels, nil },
	}
}

func TestEffectiveControllerCapabilities_SelectorReadsTargetLabels(t *testing.T) {
	roles, bindings, controllers := selectorTargetFixture()
	r := testResolver(roles, bindings, controllers, false)
	claims := &auth.Claims{Subject: "u"}

	// The informer copy of ns/x matches tenant=a. The target says tenant=b, so
	// the selector must read the target and miss.
	caps := r.EffectiveControllerCapabilities(claims, labelsTarget("ns", "x", map[string]string{"tenant": "b"}))
	if caps["controllers"]["read"] {
		t.Fatal("selector matched the informer copy instead of the target labels")
	}
}

func TestEffectiveControllerCapabilities_SelectorMatchesWithoutInformerCopy(t *testing.T) {
	roles, bindings, controllers := selectorTargetFixture()
	r := testResolver(roles, bindings, controllers, false)
	claims := &auth.Claims{Subject: "u"}

	// No informer copy of ns/y exists. The target labels match tenant=a.
	caps := r.EffectiveControllerCapabilities(claims, labelsTarget("ns", "y", map[string]string{"tenant": "a"}))
	if !caps["controllers"]["read"] {
		t.Fatal("selector did not match the target labels without an informer copy")
	}
}

func TestEffectiveControllerCapabilities_LabelsErrorOrNilFailsClosed(t *testing.T) {
	roles, bindings, controllers := selectorTargetFixture()
	r := testResolver(roles, bindings, controllers, false)
	claims := &auth.Claims{Subject: "u"}

	failing := ControllerTarget{
		Namespace: "ns",
		Name:      "x",
		Labels:    func() (map[string]string, error) { return nil, errors.New("unreachable") },
	}
	if caps := r.EffectiveControllerCapabilities(claims, failing); caps["controllers"]["read"] {
		t.Fatal("a failed label read granted the selector binding")
	}

	nilLabels := ControllerTarget{Namespace: "ns", Name: "x"}
	if caps := r.EffectiveControllerCapabilities(claims, nilLabels); caps["controllers"]["read"] {
		t.Fatal("a nil Labels func granted the selector binding")
	}
}

func TestEffectiveControllerCapabilities_ReadsLabelsOnlyForSelector(t *testing.T) {
	claims := &auth.Claims{Subject: "u"}
	viewer := &v1alpha1.VarroaRole{
		ObjectMeta: metav1.ObjectMeta{Name: "viewer"},
		Spec: v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{
			{Resources: []string{"controllers"}, Verbs: []string{"read"}},
		}},
	}
	viewer2 := viewer.DeepCopy()
	viewer2.Name = "viewer2"

	subject := []v1alpha1.SubjectRef{{Kind: "User", Name: "u"}}
	selector := &v1alpha1.VarroaRoleBindingScope{
		ControllerSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"tenant": "a"}},
	}

	t.Run("cluster-wide and namespace bindings read no labels", func(t *testing.T) {
		bindings := []*v1alpha1.VarroaRoleBinding{
			{ObjectMeta: metav1.ObjectMeta{Name: "cw"}, Spec: v1alpha1.VarroaRoleBindingSpec{
				Subjects: subject, RoleRef: "viewer"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "nsb"}, Spec: v1alpha1.VarroaRoleBindingSpec{
				Subjects: subject, RoleRef: "viewer2",
				Scope: &v1alpha1.VarroaRoleBindingScope{Namespaces: []string{"ns"}}}},
		}
		r := testResolver([]*v1alpha1.VarroaRole{viewer, viewer2}, bindings, nil, false)
		calls := 0
		target := ControllerTarget{Namespace: "ns", Name: "x", Labels: func() (map[string]string, error) {
			calls++
			return nil, nil
		}}
		r.EffectiveControllerCapabilities(claims, target)
		if calls != 0 {
			t.Fatalf("labels read %d times for a binding with no selector, want 0", calls)
		}
	})

	t.Run("two selector bindings read the labels once", func(t *testing.T) {
		bindings := []*v1alpha1.VarroaRoleBinding{
			{ObjectMeta: metav1.ObjectMeta{Name: "sel1"}, Spec: v1alpha1.VarroaRoleBindingSpec{
				Subjects: subject, RoleRef: "viewer", Scope: selector}},
			{ObjectMeta: metav1.ObjectMeta{Name: "sel2"}, Spec: v1alpha1.VarroaRoleBindingSpec{
				Subjects: subject, RoleRef: "viewer2", Scope: selector}},
		}
		r := testResolver([]*v1alpha1.VarroaRole{viewer, viewer2}, bindings, nil, false)
		calls := 0
		target := ControllerTarget{Namespace: "ns", Name: "x", Labels: func() (map[string]string, error) {
			calls++
			return map[string]string{"tenant": "a"}, nil
		}}
		caps := r.EffectiveControllerCapabilities(claims, target)
		if !caps["controllers"]["read"] {
			t.Fatal("selector did not grant read on matching labels")
		}
		if calls != 1 {
			t.Fatalf("labels read %d times for two selector bindings, want 1", calls)
		}
	})
}

func TestEffectiveAPICapabilities_LocalTargetKeepsInformerMatch(t *testing.T) {
	roles, bindings, controllers := selectorTargetFixture()
	r := testResolver(roles, bindings, controllers, false)
	caps := r.EffectiveAPICapabilities(&auth.Claims{Subject: "u"}, "ns", "x")
	if !caps["controllers"]["read"] {
		t.Fatal("the local path lost the informer label match")
	}
}
