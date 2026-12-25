package controller

import (
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// TestReconcileComposedBundle_RefusesAValueWithALineBreak pins that a value
// that the content key cannot hold gives an Invalid bundle with its last
// content, and never a changed value on a controller.
func TestReconcileComposedBundle_RefusesAValueWithALineBreak(t *testing.T) {
	for _, value := range []string{"one\ntwo", "x\nother: 2"} {
		t.Run(value, func(t *testing.T) {
			p := newPassBundle(t, v1alpha1.ComposedInput{ItemRef: &v1alpha1.ComposedItemRef{Name: "jcasc-1"}})
			p.tc.seedItem(jcascItem("jcasc-1", "jenkins:\n  systemMessage: \"${name} ${other}\"\n"))
			set := func(value string) v1alpha1.ComposedBundleStatus {
				cb := p.get()
				cb.Generation++
				cb.Spec.Variables = map[string]string{"name": value, "other": "1"}
				crdstore.MustSeed(p.tc.store, cb)
				return p.pass()
			}
			resolved := func() string {
				data := p.tc.configMapData["cb-content"]
				return bundle.ResolveVars(data["jenkins.yaml"], bundle.ParseVariables(data["variables.yaml"]))
			}

			good := set("good\n")
			if good.Phase != v1alpha1.ComposedBundleReady || !strings.Contains(resolved(), "systemMessage: good 1\n") {
				t.Fatalf("phase = %s, errors = %q, resolved = %q, want Ready with good", good.Phase, good.Errors, resolved())
			}

			st := set(value)
			if st.Phase != v1alpha1.ComposedBundleInvalid || len(st.Errors) != 1 || !strings.Contains(st.Errors[0], `variable "name"`) {
				t.Errorf("phase = %s, errors = %q, want Invalid for the variable", st.Phase, st.Errors)
			}
			if strings.Contains(st.Message, "two") || strings.Contains(st.Message, "other") {
				t.Errorf("message %q quotes the value", st.Message)
			}
			if st.ContentRef != "cb-content" || st.ResolvedHash != good.ResolvedHash || !strings.Contains(resolved(), "systemMessage: good 1\n") {
				t.Errorf("contentRef = %q, hash = %q, resolved = %q, want the last content", st.ContentRef, st.ResolvedHash, resolved())
			}
			p.checkSteady(st)

			if st = set("better"); st.Phase != v1alpha1.ComposedBundleReady || !strings.Contains(resolved(), "systemMessage: better 1\n") {
				t.Errorf("phase = %s, errors = %q, resolved = %q, want Ready after the repair", st.Phase, st.Errors, resolved())
			}
		})
	}
}
