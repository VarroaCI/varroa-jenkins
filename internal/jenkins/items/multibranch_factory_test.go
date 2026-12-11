package items

import (
	"strings"
	"testing"
)

const branchFactoryClass = `<factory class="org.jenkinsci.plugins.workflow.multibranch.WorkflowBranchProjectFactory">`

func multibranchWithGit(pf *ProjectFactory) Item {
	return Item{
		Kind: "multibranch",
		Name: "service",
		SourcesList: []BranchSourceEntry{{BranchSource: BranchSource{Source: BranchSourceConfig{
			Git: &GitSCMSource{Remote: "https://git.example.org/acme/service.git"},
		}}}},
		ProjectFactory: pf,
	}
}

func renderMultibranch(t *testing.T, item Item) string {
	t.Helper()
	xml, err := GenerateConfigXML(item)
	if err != nil {
		t.Fatalf("GenerateConfigXML: %v", err)
	}
	return xml
}

func TestMultibranchConfigXMLRendersBranchFactoryScriptPath(t *testing.T) {
	cases := map[string]*ProjectFactory{
		"workflowBranchProjectFactory": {WorkflowBranch: &WorkflowBranchProjectFactory{ScriptPath: "fixtures/cache-probe/Jenkinsfile"}},
		"multiBranchProjectFactory":    {MultiBranch: &MultiBranchProjectFactory{ScriptPath: "fixtures/cache-probe/Jenkinsfile"}},
	}
	for name, pf := range cases {
		t.Run(name, func(t *testing.T) {
			xml := renderMultibranch(t, multibranchWithGit(pf))
			if !strings.Contains(xml, branchFactoryClass) {
				t.Fatalf("branch project factory class missing:\n%s", xml)
			}
			if strings.Contains(xml, "WorkflowMultiBranchProjectFactory") {
				t.Fatalf("multibranch item rendered the organization folder factory:\n%s", xml)
			}
			if !strings.Contains(xml, "<scriptPath>fixtures/cache-probe/Jenkinsfile</scriptPath>") {
				t.Fatalf("declared scriptPath missing:\n%s", xml)
			}
		})
	}
}

func TestMultibranchConfigXMLOmitsFactoryWithoutScriptPath(t *testing.T) {
	cases := map[string]*ProjectFactory{
		"no projectFactory":    nil,
		"empty projectFactory": {},
		"empty scriptPath":     {WorkflowBranch: &WorkflowBranchProjectFactory{}},
	}
	for name, pf := range cases {
		t.Run(name, func(t *testing.T) {
			xml := renderMultibranch(t, multibranchWithGit(pf))
			if strings.Contains(xml, "<factory") {
				t.Fatalf("want no factory element, so Jenkins uses its default:\n%s", xml)
			}
		})
	}
}

func TestMultibranchConfigXMLParsesDeclaredScriptPath(t *testing.T) {
	const yamlContent = `items:
  - kind: multibranch
    name: cache-probe
    sourcesList:
      - branchSource:
          source:
            github:
              repoOwner: acme
              repository: probe
              credentialsId: github-token
    projectFactory:
      workflowBranchProjectFactory:
        scriptPath: fixtures/cache-probe/Jenkinsfile
`
	m, err := ParseStrict(yamlContent)
	if err != nil {
		t.Fatalf("ParseStrict: %v", err)
	}
	xml := renderMultibranch(t, m.Items[0])
	want := branchFactoryClass + "\n    <scriptPath>fixtures/cache-probe/Jenkinsfile</scriptPath>\n  </factory>"
	if !strings.Contains(xml, want) {
		t.Fatalf("want factory block\n%s\ngot:\n%s", want, xml)
	}
}

func TestMultibranchValidateRejectsTwoFactoryKeys(t *testing.T) {
	cases := map[string]*ProjectFactory{
		"marker and workflow branch": {
			VarroaMarker:   &VarroaMarkerProjectFactory{},
			WorkflowBranch: &WorkflowBranchProjectFactory{ScriptPath: "ci/Jenkinsfile"},
		},
		"workflow branch and multibranch": {
			WorkflowBranch: &WorkflowBranchProjectFactory{ScriptPath: "ci/Jenkinsfile"},
			MultiBranch:    &MultiBranchProjectFactory{ScriptPath: "Jenkinsfile"},
		},
	}
	for name, pf := range cases {
		t.Run(name, func(t *testing.T) {
			item := multibranchWithGit(pf)
			err := item.Validate()
			if err == nil || !strings.Contains(err.Error(), "projectFactory must set at most one") {
				t.Fatalf("want at-most-one error, got %v", err)
			}
		})
	}
}

func TestMultibranchValidateAcceptsOneFactoryKey(t *testing.T) {
	cases := map[string]*ProjectFactory{
		"none":            nil,
		"empty":           {},
		"workflow branch": {WorkflowBranch: &WorkflowBranchProjectFactory{ScriptPath: "ci/Jenkinsfile"}},
		"multibranch":     {MultiBranch: &MultiBranchProjectFactory{ScriptPath: "ci/Jenkinsfile"}},
		"marker":          {VarroaMarker: &VarroaMarkerProjectFactory{}},
	}
	for name, pf := range cases {
		t.Run(name, func(t *testing.T) {
			item := multibranchWithGit(pf)
			if err := item.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
		})
	}
}
