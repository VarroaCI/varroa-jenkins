package controller

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// TestReconcileComposedBundle_RefusesAValueThatNamesAVariable pins that the
// catalog pass and the preview refuse such a value from each source of a
// variable, and that the bundle keeps its last content.
func TestReconcileComposedBundle_RefusesAValueThatNamesAVariable(t *testing.T) {
	const want = `variable "a": the value names the variable "b"; a value cannot name a variable`
	item := func(def string) *v1alpha1.CatalogItem {
		it := jcascItem("jcasc-1", "jenkins:\n  systemMessage: \"${a}\"\n")
		it.Spec.Variables = []v1alpha1.CatalogVariable{{Name: "a", Default: def}}
		return it
	}
	for name, set := range map[string]func(*testing.T, *passBundle, *v1alpha1.ComposedBundleSpec){
		"bundle": func(_ *testing.T, _ *passBundle, spec *v1alpha1.ComposedBundleSpec) {
			spec.Variables["a"] = "${b}"
		},
		"itemRef": func(_ *testing.T, _ *passBundle, spec *v1alpha1.ComposedBundleSpec) {
			spec.Inputs[0].ItemRef.Variables = map[string]string{"a": "${b}"}
		},
		"item default": func(_ *testing.T, p *passBundle, _ *v1alpha1.ComposedBundleSpec) {
			p.tc.seedItem(item("${b}"))
		},
		"variable file": func(t *testing.T, p *passBundle, spec *v1alpha1.ComposedBundleSpec) {
			noDefault := item("")
			noDefault.Spec.Variables = nil
			p.tc.seedItem(noDefault)
			repo := t.TempDir()
			gitCmd(t, repo, "init", "-b", "main")
			writeFile(t, filepath.Join(repo, "bundle.yaml"), "id: test\nversion: \"1\"\napiVersion: \"1\"\njcasc:\n  - jenkins.yaml\nvariables:\n  - vars.yaml\n")
			writeFile(t, filepath.Join(repo, "jenkins.yaml"), "unclassified: {}\n")
			writeFile(t, filepath.Join(repo, "vars.yaml"), "a: ${b}\n")
			gitCmd(t, repo, "add", ".")
			gitCmd(t, repo, "commit", "-m", "v1")
			spec.Inputs = append(spec.Inputs, v1alpha1.ComposedInput{GitSource: &v1alpha1.GitBundleSource{
				RepoURL: "file://" + repo, Path: ".", Revision: "main",
			}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPassBundle(t, v1alpha1.ComposedInput{ItemRef: &v1alpha1.ComposedItemRef{Name: "jcasc-1"}})
			p.tc.seedItem(item("good"))
			cb := p.get()
			cb.Spec.Variables = map[string]string{"b": "x"}
			crdstore.MustSeed(p.tc.store, cb)
			good := p.pass()
			if good.Phase != v1alpha1.ComposedBundleReady {
				t.Fatalf("phase = %s, errors = %q, want Ready", good.Phase, good.Errors)
			}

			cb = p.get()
			cb.Generation++
			set(t, p, &cb.Spec)
			crdstore.MustSeed(p.tc.store, cb)
			st := p.pass()
			if st.Phase != v1alpha1.ComposedBundleInvalid || len(st.Errors) != 1 || st.Errors[0] != want {
				t.Errorf("phase = %s, errors = %q, want Invalid with %q", st.Phase, st.Errors, want)
			}
			data := p.tc.configMapData["cb-content"]
			resolved := bundle.ResolveVars(data["jenkins.yaml"], bundle.ParseVariables(data["variables.yaml"]))
			if st.ContentRef != "cb-content" || st.ResolvedHash != good.ResolvedHash || !strings.Contains(resolved, "systemMessage: good\n") {
				t.Errorf("contentRef = %q, hash = %q, resolved = %q, want the last content", st.ContentRef, st.ResolvedHash, resolved)
			}

			crud := &ConfigCRUD{
				Store: p.tc.store, Logger: discardLogger(),
				Composer: bundle.NewComposer(storeItemLookup{p.tc.store}, p.rec.resolver, t.TempDir(), ""),
			}
			var resp bus.BundleComposeResponse
			jsonUnmarshal(t, crud.HandleBundlesPreview(jsonMarshal(t, bus.BundleComposeRequest{Namespace: "ns", Spec: jsonMarshal(t, cb.Spec)})), &resp)
			if resp.Preview == nil || len(resp.Preview.Errors) != 1 || resp.Preview.Errors[0] != want {
				t.Errorf("preview = %+v, want the error %q", resp.Preview, want)
			}
		})
	}
}
