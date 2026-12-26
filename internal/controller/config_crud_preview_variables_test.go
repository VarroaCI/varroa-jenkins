package controller

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// TestHandleBundlesPreview_ReportsOnlyAnUnsetVariable pins that the preview
// reads the variables of each source that the compose reads. The JCasC content
// and the items name each variable, because the two scans are separate.
func TestHandleBundlesPreview_ReportsOnlyAnUnsetVariable(t *testing.T) {
	ref := v1alpha1.ComposedInput{ItemRef: &v1alpha1.ComposedItemRef{Name: "theme", Variables: map[string]string{"ref": "x"}}}
	p := newPassBundle(t, ref)
	theme := jcascItem("theme", "jenkins:\n  systemMessage: \"${file} ${default} ${ref} ${bundle} ${unset_jcasc}\"\n")
	theme.Spec.Variables = []v1alpha1.CatalogVariable{{Name: "default", Default: "x"}}
	p.tc.seedItem(theme)

	repo := t.TempDir()
	gitCmd(t, repo, "init", "-b", "main")
	writeFile(t, filepath.Join(repo, "bundle.yaml"), "id: test\nversion: \"1\"\napiVersion: \"1\"\njcasc:\n  - jenkins.yaml\nitems:\n  - items.yaml\nvariables:\n  - vars.yaml\n")
	writeFile(t, filepath.Join(repo, "jenkins.yaml"), "unclassified: {}\n")
	writeFile(t, filepath.Join(repo, "items.yaml"), "items:\n  - kind: folder\n    name: f\n    description: \"${file} ${default} ${ref} ${bundle} ${unset_item}\"\n")
	writeFile(t, filepath.Join(repo, "vars.yaml"), "file: x\n")
	gitCmd(t, repo, "add", ".")
	gitCmd(t, repo, "commit", "-m", "v1")

	spec := v1alpha1.ComposedBundleSpec{
		Inputs: []v1alpha1.ComposedInput{
			ref,
			{GitSource: &v1alpha1.GitBundleSource{RepoURL: "file://" + repo, Path: ".", Revision: "main"}},
		},
		Variables: map[string]string{"bundle": "x"},
	}
	crud := &ConfigCRUD{
		Store: p.tc.store, Logger: discardLogger(),
		Composer: bundle.NewComposer(storeItemLookup{p.tc.store}, p.rec.resolver, t.TempDir(), ""),
	}
	var resp bus.BundleComposeResponse
	jsonUnmarshal(t, crud.HandleBundlesPreview(jsonMarshal(t, bus.BundleComposeRequest{Namespace: "ns", Spec: jsonMarshal(t, spec)})), &resp)
	if resp.Preview == nil {
		t.Fatalf("response = %+v, want a preview", resp)
	}
	if want := []string{"unset_item", "unset_jcasc"}; !slices.Equal(resp.Preview.UnresolvedVariables, want) {
		t.Errorf("unresolvedVariables = %q, want %q (errors = %q)", resp.Preview.UnresolvedVariables, want, resp.Preview.Errors)
	}
}

// TestHandleBundlesPreview_SecretSourceReference pins that a secret-source
// reference counts as unresolved only in the sections that JCasC does not read.
func TestHandleBundlesPreview_SecretSourceReference(t *testing.T) {
	jcasc := []string{
		"file:/run/s", "readFile:/run/s", "ReadFile:/run/s", "fileBase64:/run/s", "readFileBase64:/run/s",
		"base64:cw==", "decodeBase64:cw==", "json:key:doc", "sysProp:key", "trim:s",
	}
	message := "${unset}"
	for _, ref := range jcasc {
		message += " ${" + ref + "}"
	}
	// jcascSections holds no fault but ${unset}.
	jcascSections := map[v1alpha1.CatalogItemType]string{
		v1alpha1.CatalogItemJCasC: "jenkins:\n  systemMessage: \"" + message + "\"\n",
		v1alpha1.CatalogItemRBAC:  "roles:\n  dev:\n    description: \"" + message + "\"\n",
	}
	for name, tt := range map[string]struct {
		extra map[v1alpha1.CatalogItemType]string
		want  []string
	}{
		"jenkins and rbac": {nil, []string{"unset"}},
		"items": {map[v1alpha1.CatalogItemType]string{
			v1alpha1.CatalogItemItem: "items:\n  - kind: folder\n    name: f\n    description: \"${readFile:/run/s}\"\n",
		}, []string{"readFile:/run/s", "unset"}},
		"plugins": {map[v1alpha1.CatalogItemType]string{
			v1alpha1.CatalogItemPlugin: "plugins:\n  - artifactId: git\n    version: \"${readFile:/run/s}\"\n",
		}, []string{"readFile:/run/s", "unset"}},
	} {
		t.Run(name, func(t *testing.T) {
			store := crdstore.NewFake()
			var spec v1alpha1.ComposedBundleSpec
			for _, sections := range []map[v1alpha1.CatalogItemType]string{jcascSections, tt.extra} {
				for kind, content := range sections {
					item := jcascItem("section-"+string(kind), content)
					item.Spec.Type = kind
					crdstore.MustSeed(store, item)
					spec.Inputs = append(spec.Inputs, v1alpha1.ComposedInput{ItemRef: &v1alpha1.ComposedItemRef{Name: item.Name}})
				}
			}
			crud, _ := newTestConfigCRUD(newFakeClient(), "", bundle.NewComposer(storeItemLookup{store}, nil, t.TempDir(), ""))
			var resp bus.BundleComposeResponse
			jsonUnmarshal(t, crud.HandleBundlesPreview(jsonMarshal(t, bus.BundleComposeRequest{Namespace: "ns", Spec: jsonMarshal(t, spec)})), &resp)
			if resp.Preview == nil {
				t.Fatalf("response = %+v, want a preview", resp)
			}
			if !slices.Equal(resp.Preview.UnresolvedVariables, tt.want) {
				t.Errorf("unresolvedVariables = %q, want %q", resp.Preview.UnresolvedVariables, tt.want)
			}
			// The compose checks the same sections, so its errors name the same references.
			var wantErrors []string
			for _, ref := range tt.want {
				wantErrors = append(wantErrors, "unresolved variable: ${"+ref+"}")
			}
			if got := slices.Sorted(slices.Values(resp.Preview.Errors)); !slices.Equal(got, wantErrors) {
				t.Errorf("errors = %q, want %q", got, wantErrors)
			}
			if resp.Preview.JenkinsYAML == "" || resp.Preview.RbacYAML == "" {
				t.Errorf("jenkins = %q, rbac = %q, want both sections", resp.Preview.JenkinsYAML, resp.Preview.RbacYAML)
			}
		})
	}
}

// TestHandleBundlesPreview_ReportsWhatTheResolveLeaves pins that the preview
// makes the substitution pass of the controller and then scans each section
// alone, so the list names each reference that blocks the controller.
func TestHandleBundlesPreview_ReportsWhatTheResolveLeaves(t *testing.T) {
	const message = "jenkins:\n  systemMessage: \"${message}\"\n"
	const itemMessage = "items:\n  - kind: folder\n    name: f\n    description: \"${message}\"\n"
	for name, tt := range map[string]struct {
		sections map[v1alpha1.CatalogItemType]string
		value    string
		want     []string
	}{
		"value names an unset variable": {
			map[v1alpha1.CatalogItemType]string{v1alpha1.CatalogItemJCasC: message}, "${missing}", []string{"missing"}},
		"value is escaped": {
			map[v1alpha1.CatalogItemType]string{v1alpha1.CatalogItemJCasC: message}, "^${missing}", nil},
		"secret source in jenkins": {
			map[v1alpha1.CatalogItemType]string{v1alpha1.CatalogItemJCasC: message}, "${readFile:/run/s}", nil},
		"secret source in items": {
			map[v1alpha1.CatalogItemType]string{v1alpha1.CatalogItemItem: itemMessage}, "${readFile:/run/s}", []string{"readFile:/run/s"}},
		"value ends with a space": {
			map[v1alpha1.CatalogItemType]string{v1alpha1.CatalogItemJCasC: "jenkins:\n  systemMessage: \"${message}{missing}\"\n"}, "$ ", []string{"missing"}},
		"value starts with a space": {
			map[v1alpha1.CatalogItemType]string{v1alpha1.CatalogItemJCasC: "jenkins:\n  systemMessage: \"^${message}\"\n"}, " ${missing}", nil},
		"unclosed token in another section": {
			map[v1alpha1.CatalogItemType]string{
				v1alpha1.CatalogItemJCasC: "jenkins:\n  systemMessage: \"${message} ^${\"\n",
				v1alpha1.CatalogItemRBAC:  "roles:\n  dev:\n    description: \"${missing}\"\n",
			}, "x", []string{"missing"}},
		"injected variable": {
			map[v1alpha1.CatalogItemType]string{v1alpha1.CatalogItemJCasC: "jenkins:\n  systemMessage: \"${message} ${varroa_oidc_issuer}\"\n"}, "x", nil},
	} {
		for _, source := range []string{"variable file", "spec.variables"} {
			t.Run(name+"/"+source, func(t *testing.T) {
				var spec v1alpha1.ComposedBundleSpec
				p := newPassBundle(t, v1alpha1.ComposedInput{})
				for kind, content := range tt.sections {
					item := jcascItem("section-"+string(kind), content)
					item.Spec.Type = kind
					p.tc.seedItem(item)
					spec.Inputs = append(spec.Inputs, v1alpha1.ComposedInput{ItemRef: &v1alpha1.ComposedItemRef{Name: item.Name}})
				}
				if source == "spec.variables" {
					spec.Variables = map[string]string{"message": tt.value}
				} else {
					repo := t.TempDir()
					gitCmd(t, repo, "init", "-b", "main")
					writeFile(t, filepath.Join(repo, "bundle.yaml"), "id: test\nversion: \"1\"\napiVersion: \"1\"\njcasc:\n  - jenkins.yaml\nvariables:\n  - vars.yaml\n")
					writeFile(t, filepath.Join(repo, "jenkins.yaml"), "unclassified:\n  location:\n    adminAddress: a@example.com\n")
					writeFile(t, filepath.Join(repo, "vars.yaml"), "message: "+tt.value+"\n")
					gitCmd(t, repo, "add", ".")
					gitCmd(t, repo, "commit", "-m", "v1")
					spec.Inputs = append(spec.Inputs, v1alpha1.ComposedInput{GitSource: &v1alpha1.GitBundleSource{RepoURL: "file://" + repo, Path: ".", Revision: "main"}})
				}
				crud := &ConfigCRUD{
					Store: p.tc.store, Logger: discardLogger(),
					Composer: bundle.NewComposer(storeItemLookup{p.tc.store}, p.rec.resolver, t.TempDir(), ""),
				}
				var resp bus.BundleComposeResponse
				jsonUnmarshal(t, crud.HandleBundlesPreview(jsonMarshal(t, bus.BundleComposeRequest{Namespace: "ns", Spec: jsonMarshal(t, spec)})), &resp)
				if resp.Preview == nil || len(resp.Preview.Errors) != 0 {
					t.Fatalf("preview = %+v, want no error", resp.Preview)
				}
				if !slices.Equal(resp.Preview.UnresolvedVariables, tt.want) {
					t.Errorf("unresolvedVariables = %q, want %q", resp.Preview.UnresolvedVariables, tt.want)
				}
			})
		}
	}
}
