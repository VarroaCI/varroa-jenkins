package lint

import (
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/jenkins/items"
)

func TestNoPollSCMRule_RejectsTriggerPollSCM(t *testing.T) {
	item := items.Item{
		Kind:     "pipeline",
		Name:     "job",
		Triggers: []items.Trigger{{PollSCM: &items.PollSCMTrigger{}}},
	}
	findings := NoPollSCMRule{}.Check(item, "tenant/job")
	if len(findings) != 1 {
		t.Fatalf("expected one finding, got %d: %+v", len(findings), findings)
	}
	if findings[0].Rule != "no-poll-scm" || findings[0].Path != "tenant/job" {
		t.Errorf("unexpected finding: %+v", findings[0])
	}
}

func TestNoPollSCMRule_RejectsPipelineTriggersProperty(t *testing.T) {
	item := items.Item{
		Kind: "pipeline",
		Name: "job",
		Properties: []items.Property{
			{PipelineTriggers: &items.PipelineTriggers{
				Triggers: []items.Trigger{{PollSCM: &items.PollSCMTrigger{}}},
			}},
		},
	}
	findings := NoPollSCMRule{}.Check(item, "tenant/job")
	if len(findings) != 1 {
		t.Fatalf("expected one finding, got %d: %+v", len(findings), findings)
	}
}

func TestNoPollSCMRule_AllowsCronTrigger(t *testing.T) {
	item := items.Item{
		Kind:     "pipeline",
		Name:     "job",
		Triggers: []items.Trigger{{Cron: &items.CronTrigger{Spec: "H * * * *"}}},
	}
	if findings := (NoPollSCMRule{}).Check(item, "tenant/job"); len(findings) != 0 {
		t.Errorf("expected no findings for a cron trigger, got %+v", findings)
	}
}

func TestNoGlobalCredentialsRule_RejectsCredentialOnNonFolderItem(t *testing.T) {
	item := items.Item{
		Kind: "pipeline",
		Name: "job",
		Properties: []items.Property{
			{FolderCredentialsProperty: &items.FolderCredentialsProperty{
				FolderCredentials: []items.FolderCredentialEntry{{
					Credentials: []items.FolderCredential{{SecretText: &items.SecretTextCredential{ID: "x", Scope: "GLOBAL", Secret: "s"}}},
				}},
			}},
		},
	}
	findings := NoGlobalCredentialsRule{}.Check(item, "tenant/job")
	if len(findings) != 1 {
		t.Fatalf("expected one finding, got %d: %+v", len(findings), findings)
	}
	if findings[0].Rule != "no-global-credentials" {
		t.Errorf("unexpected rule id: %q", findings[0].Rule)
	}
}

func TestNoGlobalCredentialsRule_RejectsNonGlobalScope(t *testing.T) {
	item := items.Item{
		Kind: "folder",
		Name: "tenant",
		Properties: []items.Property{
			{FolderCredentialsProperty: &items.FolderCredentialsProperty{
				FolderCredentials: []items.FolderCredentialEntry{{
					Credentials: []items.FolderCredential{{SecretText: &items.SecretTextCredential{ID: "x", Scope: "SYSTEM", Secret: "s"}}},
				}},
			}},
		},
	}
	findings := NoGlobalCredentialsRule{}.Check(item, "tenant")
	if len(findings) != 1 {
		t.Fatalf("expected one finding, got %d: %+v", len(findings), findings)
	}
}

func TestNoGlobalCredentialsRule_AllowsFolderGlobalScope(t *testing.T) {
	item := items.Item{
		Kind: "folder",
		Name: "tenant",
		Properties: []items.Property{
			{FolderCredentialsProperty: &items.FolderCredentialsProperty{
				FolderCredentials: []items.FolderCredentialEntry{{
					Credentials: []items.FolderCredential{
						{SecretText: &items.SecretTextCredential{ID: "x", Scope: "GLOBAL", Secret: "s"}},
						{UsernamePassword: &items.UsernamePasswordCredential{ID: "y", Username: "u", Password: "p"}},
					},
				}},
			}},
		},
	}
	if findings := (NoGlobalCredentialsRule{}).Check(item, "tenant"); len(findings) != 0 {
		t.Errorf("expected no findings for GLOBAL/unset scope on a folder, got %+v", findings)
	}
}

func sshCredentialTenantFolder(scope string) items.Item {
	return items.Item{
		Kind: "folder",
		Name: "tenant",
		Properties: []items.Property{
			{FolderCredentialsProperty: &items.FolderCredentialsProperty{
				FolderCredentials: []items.FolderCredentialEntry{{
					Credentials: []items.FolderCredential{{BasicSSHUserPrivateKey: &items.BasicSSHUserPrivateKeyCredential{
						ID:       "deploy-key",
						Scope:    scope,
						Username: "git",
						PrivateKeySource: items.PrivateKeySource{
							DirectEntry: &items.DirectEntryPrivateKeySource{PrivateKey: "k"},
						},
					}}},
				}},
			}},
		},
	}
}

func TestNoGlobalCredentialsRule_AllowsSSHPrivateKeyGlobalScope(t *testing.T) {
	if findings := (NoGlobalCredentialsRule{}).Check(sshCredentialTenantFolder("GLOBAL"), "tenant"); len(findings) != 0 {
		t.Errorf("expected no findings for a GLOBAL SSH credential on a folder, got %+v", findings)
	}
}

func TestNoGlobalCredentialsRule_RejectsSSHPrivateKeySystemScope(t *testing.T) {
	findings := NoGlobalCredentialsRule{}.Check(sshCredentialTenantFolder("SYSTEM"), "tenant")
	if len(findings) != 1 {
		t.Fatalf("expected one finding, got %d: %+v", len(findings), findings)
	}
	if findings[0].Rule != "no-global-credentials" {
		t.Errorf("unexpected rule id: %q", findings[0].Rule)
	}
}

func TestNoControllerConfigDependencyRule_AllowsEveryAllowListedField(t *testing.T) {
	item := items.Item{
		Kind: "folder",
		Name: "tenant",
		Properties: []items.Property{
			{BuildDiscarder: &items.BuildDiscarderProperty{}},
			{DisableConcurrentBuilds: &items.DisableConcurrentBuilds{}},
			{DisableResume: &items.DisableResume{}},
			{Parameters: &items.ParametersProperty{}},
			{GithubProjectProperty: &items.GithubProjectProperty{ProjectURLStr: "https://example.com"}},
			{DurabilityHint: &items.DurabilityHint{Hint: "PERFORMANCE_OPTIMIZED"}},
			{PreserveStashes: &items.PreserveStashes{}},
			{RateLimitBuilds: &items.RateLimitBuilds{}},
			{PipelineTriggers: &items.PipelineTriggers{}},
			{EnvVars: &items.EnvVarsProperty{}},
			{FolderLibraries: &items.FolderLibrariesProperty{}},
			{ItemRestrictions: &items.ItemRestrictionsProperty{}},
		},
	}
	if findings := (NoControllerConfigDependencyRule{}).Check(item, "tenant"); len(findings) != 0 {
		t.Errorf("expected every allow-listed property to pass, got %+v", findings)
	}
}

// TestCellRules_RefuseKubernetesPropertyAtAnyDepth asserts that no item of a
// tenant can grant a cloud: not a top-level folder, a nested folder, a
// multibranch project, an organization folder, or a job. An empty or own-cloud
// grant is refused too.
func TestCellRules_RefuseKubernetesPropertyAtAnyDepth(t *testing.T) {
	grant := func(clouds ...string) []items.Property {
		return []items.Property{{Kubernetes: &items.KubernetesFolderProperty{PermittedClouds: clouds}}}
	}
	m := &items.Manifest{Items: []items.Item{{
		Kind:       "folder",
		Name:       "payments",
		Properties: grant("search"),
		Items: []items.Item{
			{Kind: "folder", Name: "one", Properties: grant("search"), Items: []items.Item{
				{Kind: "folder", Name: "two", Properties: grant("payments")},
			}},
			{Kind: "multibranch", Name: "mb", Properties: grant("search")},
			{Kind: "organizationFolder", Name: "org", Properties: grant()},
			{Kind: "pipeline", Name: "job", Properties: grant("search")},
			{Kind: "folder", Name: "clean"},
		},
	}}}
	want := []string{"payments", "payments/one", "payments/one/two", "payments/mb", "payments/org", "payments/job"}
	findings := Run(m, CellRules())
	if len(findings) != len(want) {
		t.Fatalf("got %d findings, want %d: %+v", len(findings), len(want), findings)
	}
	for i, path := range want {
		f := findings[i]
		if f.Rule != "no-controller-config-dependency" || f.Path != path || f.Message != `property "kubernetes" is not permitted on a tenant item` {
			t.Errorf("finding %d = %+v, want the kubernetes property refused at %q", i, f, path)
		}
	}
}

// TestDisallowedFieldNames_RejectsASyntheticName exercises the allow-list
// check directly with a name that items.Property does not carry. It proves
// that the rule refuses a new property that the allow-list does not name.
func TestDisallowedFieldNames_RejectsASyntheticName(t *testing.T) {
	got := disallowedFieldNames([]string{"envVars", "somethingNew"})
	if len(got) != 1 || got[0] != "somethingNew" {
		t.Fatalf("expected only the synthetic unknown name to be rejected, got %+v", got)
	}
}

func TestDisallowedFieldNames_AllowsEveryAllowListedName(t *testing.T) {
	names := make([]string, 0, len(allowedPropertyFields))
	for name := range allowedPropertyFields {
		names = append(names, name)
	}
	if got := disallowedFieldNames(names); len(got) != 0 {
		t.Errorf("expected every allow-listed name to pass, got %+v", got)
	}
}

func fileCertificateTenantFolder(scope string) items.Item {
	return items.Item{
		Kind: "folder",
		Name: "tenant",
		Properties: []items.Property{
			{FolderCredentialsProperty: &items.FolderCredentialsProperty{
				FolderCredentials: []items.FolderCredentialEntry{{
					Credentials: []items.FolderCredential{
						{File: &items.FileCredential{ID: "kubeconfig", Scope: scope, FileName: "kubeconfig", SecretBytes: "RklMRQ=="}},
						{Certificate: &items.CertificateCredential{
							ID:             "signing",
							Scope:          scope,
							KeyStoreSource: items.KeyStoreSource{Uploaded: &items.UploadedKeyStoreSource{UploadedKeystore: "MIIBAv8="}},
						}},
					},
				}},
			}},
		},
	}
}

func TestNoGlobalCredentialsRule_RejectsFileAndCertificateSystemScope(t *testing.T) {
	findings := NoGlobalCredentialsRule{}.Check(fileCertificateTenantFolder("SYSTEM"), "tenant")
	if len(findings) != 2 {
		t.Fatalf("expected one finding per credential, got %d: %+v", len(findings), findings)
	}
	for _, f := range findings {
		if f.Rule != "no-global-credentials" {
			t.Errorf("unexpected rule id: %q", f.Rule)
		}
	}
}

func TestNoGlobalCredentialsRule_AllowsFileAndCertificateGlobalScope(t *testing.T) {
	if findings := (NoGlobalCredentialsRule{}).Check(fileCertificateTenantFolder("GLOBAL"), "tenant"); len(findings) != 0 {
		t.Errorf("expected no findings for GLOBAL file and certificate credentials, got %+v", findings)
	}
}

func jobDSLPipeline(script string) items.Item {
	return items.Item{
		Kind:       "pipeline",
		Name:       "seed",
		Definition: &items.PipelineDefinition{Script: script},
	}
}

func TestNoJobDSLRule_RejectsNamedArgumentStep(t *testing.T) {
	findings := NoJobDSLRule{}.Check(jobDSLPipeline("jobDsl targets: 'jobs/*.groovy'"), "tenant/seed")
	if len(findings) != 1 {
		t.Fatalf("expected one finding, got %d: %+v", len(findings), findings)
	}
	if findings[0].Rule != "no-job-dsl" || findings[0].Path != "tenant/seed" {
		t.Errorf("unexpected finding: %+v", findings[0])
	}
}

func TestNoJobDSLRule_RejectsParenthesizedStep(t *testing.T) {
	findings := NoJobDSLRule{}.Check(jobDSLPipeline(`jobDsl(scriptText: "job('x')")`), "tenant/seed")
	if len(findings) != 1 {
		t.Fatalf("expected one finding, got %d: %+v", len(findings), findings)
	}
}

func TestNoJobDSLRule_RejectsExecuteDslScriptsStep(t *testing.T) {
	findings := NoJobDSLRule{}.Check(jobDSLPipeline("step([$class: 'ExecuteDslScripts', targets: 'x'])"), "tenant/seed")
	if len(findings) != 1 {
		t.Fatalf("expected one finding, got %d: %+v", len(findings), findings)
	}
}

func TestNoJobDSLRule_AllowsUnrelatedIdentifier(t *testing.T) {
	for _, script := range []string{
		"def myjobDsl = 1",
		"echo 'jobDslHelper'",
		"def opts = [jobDslVersion: '1']",
		"sh 'gradle test -Pdeps=javaposse.jobdsl:job-dsl-core'",
	} {
		if findings := (NoJobDSLRule{}).Check(jobDSLPipeline(script), "tenant/seed"); len(findings) != 0 {
			t.Errorf("script %q: expected no findings, got %+v", script, findings)
		}
	}
}

func TestNoJobDSLRule_IgnoresSCMDefinition(t *testing.T) {
	item := items.Item{
		Kind: "pipeline",
		Name: "seed",
		Definition: &items.PipelineDefinition{
			CpsScmFlowDefinition: &items.CpsScmFlowDefinition{ScriptPath: "Jenkinsfile"},
		},
	}
	if findings := (NoJobDSLRule{}).Check(item, "tenant/seed"); len(findings) != 0 {
		t.Errorf("expected no findings for an SCM definition, got %+v", findings)
	}
}

func TestNoJobDSLRule_IgnoresItemWithoutDefinition(t *testing.T) {
	item := items.Item{Kind: "folder", Name: "tenant"}
	if findings := (NoJobDSLRule{}).Check(item, "tenant"); len(findings) != 0 {
		t.Errorf("expected no findings for an item without a definition, got %+v", findings)
	}
}

func gitHubAppFolderWithScope(scope string) items.Item {
	return items.Item{
		Kind: "folder",
		Name: "tenant",
		Properties: []items.Property{
			{FolderCredentialsProperty: &items.FolderCredentialsProperty{
				FolderCredentials: []items.FolderCredentialEntry{{
					Credentials: []items.FolderCredential{{GitHubApp: &items.GitHubAppCredential{
						ID: "github-app", Scope: scope, AppID: "42", PrivateKey: "-----BEGIN PRIVATE KEY-----\nFAKE\n-----END PRIVATE KEY-----\n",
					}}},
				}},
			}},
		},
	}
}

func TestNoGlobalCredentialsRule_RejectsGitHubAppSystemScope(t *testing.T) {
	findings := NoGlobalCredentialsRule{}.Check(gitHubAppFolderWithScope("SYSTEM"), "tenant")
	if len(findings) != 1 {
		t.Fatalf("expected one finding, got %d: %+v", len(findings), findings)
	}
}

func TestNoGlobalCredentialsRule_AllowsGitHubAppGlobalScope(t *testing.T) {
	findings := NoGlobalCredentialsRule{}.Check(gitHubAppFolderWithScope("GLOBAL"), "tenant")
	if len(findings) != 0 {
		t.Fatalf("expected no findings, got %+v", findings)
	}
}

func TestNoJobDSLRule_CheckScriptRejectsStep(t *testing.T) {
	findings := NoJobDSLRule{}.CheckScript("jobDsl targets: 'jobs/*.groovy'", "pipeline template seed-tmpl@1.0.0")
	if len(findings) != 1 {
		t.Fatalf("expected one finding, got %d: %+v", len(findings), findings)
	}
	if findings[0].Rule != "no-job-dsl" || findings[0].Path != "pipeline template seed-tmpl@1.0.0" {
		t.Errorf("unexpected finding: %+v", findings[0])
	}
}

func TestNoJobDSLRule_CheckScriptAllowsCleanBody(t *testing.T) {
	if findings := (NoJobDSLRule{}).CheckScript("pipeline { stages { stage('build') { steps { echo 'hi' } } } }", "pipeline template go-build@1.0.0"); len(findings) != 0 {
		t.Errorf("expected no findings, got %+v", findings)
	}
}
