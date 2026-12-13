package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/jenkins/items"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// branchContainerItemsYAML declares the multibranch item acme/mb, whose
// source is a GitHub repository, and the organization folder acme/org.
const branchContainerItemsYAML = `
items:
  - kind: folder
    name: acme
    items:
      - kind: multibranch
        name: mb
        sourcesList:
          - branchSource:
              source:
                github:
                  repositoryUrl: https://github.com/acme/svc
      - kind: organizationFolder
        name: org
        navigators:
          - giteaNavigator:
              serverUrl: https://git.example.org
              repoOwner: acme
`

// definitionRunTenantKey is the record-store key of the single-controller
// tenant ctrl-a in the fake reader.
const definitionRunTenantKey = "core/test-ns/ctrl-a"

// definitionRunServer builds a server over the single-controller tenant
// ctrl-a, whose bundle declares branchContainerItemsYAML through one git
// input.
func definitionRunServer(t *testing.T, reader *fakeRecordReader) *Server {
	t.Helper()
	client := newSingleControllerFixture(t)
	client.configMaps["bundle-a-content"] = map[string]string{"items.yaml": branchContainerItemsYAML}
	client.composedBundles["bundle-a"].Spec.Inputs = []v1alpha1.ComposedInput{
		{GitSource: &v1alpha1.GitBundleSource{RepoURL: "https://github.com/acme/bundles", Path: "tenant"}},
	}
	return pipelinesTestServer(client, pipelineGrantAuthorizer([]string{"read"}, "test-ns/ctrl-a"), reader, nil)
}

// definitionRunDetail issues one job-detail request for jobPath of tenant
// ctrl-a and decodes it.
func definitionRunDetail(t *testing.T, srv *Server, jobPath string) pipelineJobDetailJSON {
	t.Helper()
	var detail pipelineJobDetailJSON
	if err := json.Unmarshal([]byte(pipelinesJobDetailBody(t, srv, "ctrl-a", jobPath)), &detail); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return detail
}

// definitionRun builds one run of jobPath in tenant ctrl-a. The run
// records revision, the script path ci/Jenkinsfile, and, when scmURL is
// set, the repository it checked out.
func definitionRun(jobPath, runID, revision, scmURL string, created time.Time) recordstore.Run {
	run := recordstore.Run{
		RunID:       runID,
		CreatedAt:   created,
		Cluster:     "core",
		Tenant:      "test-ns/ctrl-a",
		JobPath:     jobPath,
		Status:      "COMPLETED",
		SCMRevision: &revision,
		Source:      json.RawMessage(`{"definition_path":"ci/Jenkinsfile"}`),
	}
	if scmURL != "" {
		run.Payload = json.RawMessage(`{"run.started":{"payload":{"scm_url":"` + scmURL + `","scm_forge":"gitea"}}}`)
	}
	return run
}

// seedContainer stores the inventory row of container with heads, and
// the runs in the fake reader.
func seedContainer(reader *fakeRecordReader, container string, heads []recordstore.JobBranchHead, runs ...recordstore.Run) {
	if reader.jobBranches == nil {
		reader.jobBranches = map[string]recordstore.JobBranchProject{}
	}
	reader.jobBranches[branchTestKey("core", "test-ns/ctrl-a", container)] = recordstore.JobBranchProject{
		JobPath: container, ObservedAt: time.Now().UTC(), Heads: heads,
	}
	reader.runsByTenant[definitionRunTenantKey] = append(reader.runsByTenant[definitionRunTenantKey], runs...)
}

// TestGeneratingItem asserts which declared item generates a job path.
func TestGeneratingItem(t *testing.T) {
	byPath := map[string]items.ItemPath{
		"acme":     {Path: "acme", Item: items.Item{Kind: "folder"}},
		"acme/mb":  {Path: "acme/mb", Item: items.Item{Kind: "multibranch"}},
		"acme/org": {Path: "acme/org", Item: items.Item{Kind: "organizationFolder"}},
		"acme/app": {Path: "acme/app", Item: items.Item{Kind: "pipeline"}},
	}
	cases := []struct {
		jobPath string
		want    string
	}{
		{"acme/mb/main", "acme/mb"},
		{"acme/mb/PR-7", "acme/mb"},
		{"acme/org/svc", "acme/org"},
		{"acme/org/svc/main", "acme/org"},
		{"acme/mb/main/x", ""},
		{"acme/app/x", ""},
		{"acme/other", ""},
		{"top", ""},
	}
	for _, tc := range cases {
		got, ok := generatingItem(byPath, tc.jobPath)
		if tc.want == "" {
			if ok {
				t.Errorf("generatingItem(%q) = %q, want none", tc.jobPath, got.Path)
			}
			continue
		}
		if !ok || got.Path != tc.want {
			t.Errorf("generatingItem(%q) = %q/%v, want %q", tc.jobPath, got.Path, ok, tc.want)
		}
	}
}

// TestPickDefinitionRun asserts the primary run wins, and that without one
// the newest run wins, with the greater run id on a tie.
func TestPickDefinitionRun(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	runs := map[string]recordstore.Run{
		"mb/main":    {RunID: "a", JobPath: "mb/main", CreatedAt: base},
		"mb/feature": {RunID: "b", JobPath: "mb/feature", CreatedAt: base.Add(time.Hour)},
		"mb/fix":     {RunID: "c", JobPath: "mb/fix", CreatedAt: base.Add(time.Hour)},
	}
	if got := pickDefinitionRun(runs, "mb/main"); got == nil || got.RunID != "a" {
		t.Errorf("primary pick = %+v, want run a of the primary branch", got)
	}
	if got := pickDefinitionRun(runs, "mb/gone"); got == nil || got.RunID != "c" {
		t.Errorf("fallback pick = %+v, want run c: newest, then greater run id", got)
	}
	if got := pickDefinitionRun(runs, ""); got == nil || got.RunID != "c" {
		t.Errorf("no-primary pick = %+v, want run c", got)
	}
	if got := pickDefinitionRun(map[string]recordstore.Run{}, "mb/main"); got != nil {
		t.Errorf("empty pick = %+v, want nil", got)
	}
}

// TestHandleGetPipelineJob_MultibranchItemReadsDefaultBranchRun asserts the
// item row reads the newest run of the default branch, though a feature
// branch and a change request ran later.
func TestHandleGetPipelineJob_MultibranchItemReadsDefaultBranchRun(t *testing.T) {
	base := time.Now().UTC().Add(-time.Hour)
	reader := newFakeRecordReader()
	seedContainer(reader, "acme/mb", []recordstore.JobBranchHead{
		{Name: "main", JobPath: "acme/mb/main", Kind: "branch", Primary: true},
		{Name: "feature", JobPath: "acme/mb/feature", Kind: "branch"},
		{Name: "PR-7", JobPath: "acme/mb/PR-7", Kind: "changeRequest"},
	},
		definitionRun("acme/mb/main", "r1", "sha-main", "", base),
		definitionRun("acme/mb/feature", "r2", "sha-feature", "", base.Add(time.Minute)),
		definitionRun("acme/mb/PR-7", "r3", "sha-pr", "", base.Add(2*time.Minute)),
	)
	srv := definitionRunServer(t, reader)

	detail := definitionRunDetail(t, srv, "acme/mb")
	def := detail.Definition
	if def == nil || def.JenkinsfileRepo != "https://github.com/acme/svc" {
		t.Fatalf("definition = %+v, want the item's repository", def)
	}
	if def.JenkinsfileCommit != "sha-main" || def.DefinitionPath != "ci/Jenkinsfile" {
		t.Errorf("commit/path = %q/%q, want the default branch run's", def.JenkinsfileCommit, def.DefinitionPath)
	}
	if def.JenkinsfileForge != "github" {
		t.Errorf("forge = %q, want github from the declared source", def.JenkinsfileForge)
	}
	if def.DeclaredItem != "" {
		t.Errorf("declaredItem = %q, want it absent for the declared item itself", def.DeclaredItem)
	}
	if detail.Kind != "multibranch" {
		t.Errorf("kind = %q, want multibranch", detail.Kind)
	}
}

// TestHandleGetPipelineJob_MultibranchItemFallsBackToNewestBranchRun asserts
// the item row reads the newest run of any live branch when the default
// branch has no run. An orphaned branch and a change request never count.
func TestHandleGetPipelineJob_MultibranchItemFallsBackToNewestBranchRun(t *testing.T) {
	base := time.Now().UTC().Add(-time.Hour)
	reader := newFakeRecordReader()
	seedContainer(reader, "acme/mb", []recordstore.JobBranchHead{
		{Name: "main", JobPath: "acme/mb/main", Kind: "branch", Primary: true},
		{Name: "feature", JobPath: "acme/mb/feature", Kind: "branch"},
		{Name: "old", JobPath: "acme/mb/old", Kind: "branch", Orphaned: true},
		{Name: "PR-7", JobPath: "acme/mb/PR-7", Kind: "changeRequest"},
	},
		definitionRun("acme/mb/feature", "r2", "sha-feature", "", base),
		definitionRun("acme/mb/old", "r3", "sha-old", "", base.Add(time.Minute)),
		definitionRun("acme/mb/PR-7", "r4", "sha-pr", "", base.Add(2*time.Minute)),
	)
	srv := definitionRunServer(t, reader)

	def := definitionRunDetail(t, srv, "acme/mb").Definition
	if def == nil || def.JenkinsfileCommit != "sha-feature" || def.DefinitionPath != "ci/Jenkinsfile" {
		t.Fatalf("definition = %+v, want the feature branch run's commit and path", def)
	}
}

// TestHandleGetPipelineJob_MultibranchItemWithNoRunHasNoLink asserts the
// item row names the repository alone when no branch has run.
func TestHandleGetPipelineJob_MultibranchItemWithNoRunHasNoLink(t *testing.T) {
	reader := newFakeRecordReader()
	seedContainer(reader, "acme/mb", []recordstore.JobBranchHead{
		{Name: "main", JobPath: "acme/mb/main", Kind: "branch", Primary: true},
	})
	srv := definitionRunServer(t, reader)

	body := pipelinesJobDetailBody(t, srv, "ctrl-a", "acme/mb")
	if !strings.Contains(body, `"jenkinsfileRepo":"https://github.com/acme/svc"`) {
		t.Fatalf("body = %s, want the item's repository", body)
	}
	if strings.Contains(body, "jenkinsfileCommit") || strings.Contains(body, "definitionPath") {
		t.Errorf("body = %s, want no commit and no script path without a run", body)
	}
}

// TestHandleGetPipelineJob_GeneratedBranchJobNamesItsItem asserts a branch,
// a change request, and a tag job each name the multibranch item that
// generates them, and read the commit and the path from their own last run.
func TestHandleGetPipelineJob_GeneratedBranchJobNamesItsItem(t *testing.T) {
	for _, jobPath := range []string{"acme/mb/feature", "acme/mb/PR-7", "acme/mb/v1.0"} {
		t.Run(jobPath, func(t *testing.T) {
			run := definitionRun(jobPath, "r1", "sha-own", "", time.Now().UTC())
			reader := newFakeRecordReader()
			reader.jobSummaries[definitionRunTenantKey] = []recordstore.JobSummary{{JobPath: jobPath, LastRun: &run}}
			srv := definitionRunServer(t, reader)

			detail := definitionRunDetail(t, srv, jobPath)
			def := detail.Definition
			if def == nil {
				t.Fatal("definition is nil, want the item's definition")
			}
			if def.DeclaredItem != "acme/mb" {
				t.Errorf("declaredItem = %q, want acme/mb", def.DeclaredItem)
			}
			if def.JenkinsfileRepo != "https://github.com/acme/svc" || def.JenkinsfileCommit != "sha-own" || def.DefinitionPath != "ci/Jenkinsfile" {
				t.Errorf("definition = %+v, want the item's repository and the job's own run", def)
			}
			if def.DeclaredBy == nil || def.DeclaredBy.Kind != "gitSource" {
				t.Errorf("declaredBy = %+v, want the bundle's git input", def.DeclaredBy)
			}
			if detail.Kind != "branch" {
				t.Errorf("kind = %q, want branch", detail.Kind)
			}
			if detail.Triggers != nil || detail.Parameters != nil {
				t.Errorf("triggers/parameters = %+v/%+v, want none from the item", detail.Triggers, detail.Parameters)
			}
		})
	}
}

// TestHandleGetPipelineJob_RepositoryProjectReadsRunRepository asserts a
// repository project of an organization folder, and its branch job, name
// the folder and read the repository from the run.
func TestHandleGetPipelineJob_RepositoryProjectReadsRunRepository(t *testing.T) {
	const repo = "https://git.example.org/acme/svc.git"
	run := definitionRun("acme/org/svc/main", "r1", "sha-main", repo, time.Now().UTC())
	reader := newFakeRecordReader()
	seedContainer(reader, "acme/org/svc", []recordstore.JobBranchHead{
		{Name: "main", JobPath: "acme/org/svc/main", Kind: "branch", Primary: true},
	}, run)
	reader.jobSummaries[definitionRunTenantKey] = []recordstore.JobSummary{{JobPath: "acme/org/svc/main", LastRun: &run}}
	srv := definitionRunServer(t, reader)

	for _, jobPath := range []string{"acme/org/svc", "acme/org/svc/main"} {
		def := definitionRunDetail(t, srv, jobPath).Definition
		if def == nil {
			t.Fatalf("%s: definition is nil, want the folder's definition", jobPath)
		}
		if def.Source != "jenkinsfile" || def.DeclaredItem != "acme/org" {
			t.Errorf("%s: source/declaredItem = %q/%q, want jenkinsfile and acme/org", jobPath, def.Source, def.DeclaredItem)
		}
		if def.JenkinsfileRepo != repo || def.JenkinsfileCommit != "sha-main" || def.DefinitionPath != "ci/Jenkinsfile" {
			t.Errorf("%s: definition = %+v, want the run's repository, commit, and path", jobPath, def)
		}
		if def.JenkinsfileForge != "gitea" {
			t.Errorf("%s: forge = %q, want gitea from the run", jobPath, def.JenkinsfileForge)
		}
	}
}

// TestHandleGetPipelineJob_OrganizationFolderKeepsNoDefinition asserts the
// declared organization folder itself still answers no definition.
func TestHandleGetPipelineJob_OrganizationFolderKeepsNoDefinition(t *testing.T) {
	reader := newFakeRecordReader()
	seedContainer(reader, "acme/org", []recordstore.JobBranchHead{
		{Name: "svc", JobPath: "acme/org/svc", Kind: "repository"},
	})
	srv := definitionRunServer(t, reader)

	if def := definitionRunDetail(t, srv, "acme/org").Definition; def != nil {
		t.Fatalf("definition = %+v, want none for the organization folder", def)
	}
}

// TestContainerDefinitionRunSkipsUnreadableHead asserts a branch the caller
// may not read never supplies the definition run, though it ran later.
func TestContainerDefinitionRunSkipsUnreadableHead(t *testing.T) {
	base := time.Now().UTC().Add(-time.Hour)
	authz := NewAuthorizer(testResolver(pipelinesRoles(), []*v1alpha1.VarroaRoleBinding{
		branchTestBinding("mb", "mb/main"),
	}), false)
	reader := newFakeRecordReader()
	reader.runsByTenant["core/payments"] = []recordstore.Run{
		{RunID: "r1", JobPath: "payments/mb/main", CreatedAt: base},
		{RunID: "r2", JobPath: "payments/mb/secret", CreatedAt: base.Add(time.Minute)},
	}
	srv := pipelinesTestServer(newFakeResourceClient(), authz, reader, nil)
	project := recordstore.JobBranchProject{JobPath: "payments/mb", Heads: []recordstore.JobBranchHead{
		{Name: "main", JobPath: "payments/mb/main", Kind: "branch"},
		{Name: "secret", JobPath: "payments/mb/secret", Kind: "branch"},
	}}

	run, err := srv.containerDefinitionRun(context.Background(), testClaims(),
		TenantRef{Cluster: "core", Tenant: "payments", Folder: "payments"}, project)
	if err != nil {
		t.Fatalf("containerDefinitionRun: %v", err)
	}
	if run == nil || run.RunID != "r1" {
		t.Fatalf("run = %+v, want r1 of the readable branch", run)
	}
}
