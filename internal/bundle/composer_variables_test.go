package bundle

import (
	"testing"

	"go.opentelemetry.io/otel/metric/noop"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// TestCompose_VariableOrder pins which value wins when two sources set one
// name. The kind of the source decides first, and then the order of the inputs.
func TestCompose_VariableOrder(t *testing.T) {
	files := func(value string) map[string]string {
		return map[string]string{
			"jenkins.yaml": "unclassified: {}\n",
			"vars.yaml":    "color: " + value + "\n",
			"bundle.yaml":  "id: b\nversion: \"1\"\napiVersion: \"1\"\njcasc:\n  - jenkins.yaml\nvariables:\n  - vars.yaml\n",
		}
	}
	repoURL, commit := newBareFixture(t)
	for name, content := range files("git") {
		commit(name, content)
	}
	registry := newLyingRegistry(t, tarGzFiles(t, files("oci")))

	git := v1alpha1.ComposedInput{GitSource: &v1alpha1.GitBundleSource{RepoURL: repoURL, Path: ".", Revision: "main"}}
	oci := v1alpha1.ComposedInput{OCISource: &v1alpha1.OCIBundleSource{Ref: registry.host + "/repo:v1"}}
	lookup := &fakeItemLookup{items: map[string]*v1alpha1.CatalogItem{}}
	for _, name := range []string{"one", "two"} {
		lookup.items["ns/"+name] = &v1alpha1.CatalogItem{
			Spec: v1alpha1.CatalogItemSpec{
				Type:      v1alpha1.CatalogItemJCasC,
				Variables: []v1alpha1.CatalogVariable{{Name: "color", Default: "default-" + name}},
			},
			Status: v1alpha1.CatalogItemStatus{Content: "unclassified: {}\n", Valid: true},
		}
	}
	withValue := func(name string) v1alpha1.ComposedInput {
		input := itemRef(name)
		input.ItemRef.Variables = map[string]string{"color": "ref-" + name}
		return input
	}
	bundleValue := map[string]string{"color": "bundle"}

	for name, tt := range map[string]struct {
		inputs []v1alpha1.ComposedInput
		vars   map[string]string
		want   string
	}{
		"first default":                {[]v1alpha1.ComposedInput{itemRef("one"), itemRef("two")}, nil, "default-one"},
		"file over an earlier default": {[]v1alpha1.ComposedInput{itemRef("one"), git}, nil, "git"},
		"file over a later default":    {[]v1alpha1.ComposedInput{oci, itemRef("one")}, nil, "oci"},
		"last file, OCI":               {[]v1alpha1.ComposedInput{git, oci}, nil, "oci"},
		"last file, git":               {[]v1alpha1.ComposedInput{oci, git}, nil, "git"},
		"bundle over a git file":       {[]v1alpha1.ComposedInput{git}, bundleValue, "bundle"},
		"bundle over an OCI file":      {[]v1alpha1.ComposedInput{oci}, bundleValue, "bundle"},
		"empty bundle value":           {[]v1alpha1.ComposedInput{git}, map[string]string{"color": ""}, ""},
		"itemRef over the bundle":      {[]v1alpha1.ComposedInput{withValue("one"), itemRef("two")}, bundleValue, "ref-one"},
		"itemRef over a later file":    {[]v1alpha1.ComposedInput{withValue("one"), git, oci}, bundleValue, "ref-one"},
		"last itemRef":                 {[]v1alpha1.ComposedInput{withValue("one"), withValue("two"), git}, bundleValue, "ref-two"},
	} {
		t.Run(name, func(t *testing.T) {
			resolver := NewResolver(noop.NewMeterProvider(), t.TempDir())
			resolver.cloner.AllowLocalTransportForTest()
			spec := &v1alpha1.ComposedBundleSpec{Inputs: tt.inputs, Variables: tt.vars}
			result, err := NewComposer(lookup, resolver, t.TempDir(), "").Compose(t.Context(), "ns", spec, nil, nil)
			must(t, err)
			if len(result.Errors)+len(result.Faults)+len(result.Missing) != 0 {
				t.Fatalf("errors = %q, faults = %q, missing = %q", result.Errors, result.Faults, result.Missing)
			}
			got, ok := ParseVariables(FormatVariables(result.Materialized.Variables))["color"]
			if !ok || got != tt.want {
				t.Errorf("color = %q (set = %t), want %q", got, ok, tt.want)
			}
		})
	}
}
