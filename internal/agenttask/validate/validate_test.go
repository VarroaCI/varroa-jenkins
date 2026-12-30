package validate

import (
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

const allowedHost = "gateway.models.svc.cluster.local"

func testOptions() Options {
	return Options{
		MaxTimeout: 4 * time.Hour, MaxCPU: resource.MustParse("2"), MaxMemory: resource.MustParse("4Gi"),
		AllowedInternalHosts: []string{allowedHost, "db", "*.models.internal", "api.partner.example.com"}, DashboardHost: "varroa.example.com",
	}
}

func TestReachHost(t *testing.T) {
	cases := []struct {
		host string
		// want is the normalized host. An empty value means refused.
		want string
	}{
		{"api.example.com", "api.example.com"},
		{"EXAMPLE.com.", "example.com"},
		{"*.example.org", "*.example.org"},
		{"*.example.com", ""},
		{"*.EXAMPLE.com.", ""},
		{"*.com", ""},
		{"bucket.s3.amazonaws.com", "bucket.s3.amazonaws.com"},
		{"foo.github.io", "foo.github.io"},
		{allowedHost, allowedHost},
		{"Gateway.Models.svc.cluster.local.", allowedHost},
		{"db", "db"},
		{"localhost", ""},
		{"cache", ""},
		{"*.com.internal", ""},
		{"*." + allowedHost, ""},
		{"*.Models.internal.", "*.models.internal"},
		{"a.models.internal", ""},
		{"models.internal", ""},
		{"x.svc", ""},
		{"x.cluster.local", ""},
		{"vault.vault.svc.cluster.local", ""},
		{"x.internal", ""},
		{"x.lan", ""},
		{"10.0.0.1", ""},
		{"*.10.0.0.1", ""},
		{"127.1", ""},
		{"::1", ""},
		{"[::1]", ""},
		{"*", ""},
		{"*.*.example.com", ""},
		{"a.*.example.com", ""},
		{"*example.com", ""},
		{"varroa.example.com", ""},
		{"VARROA.example.com.", ""},
		{"*.varroa.example.com", "*.varroa.example.com"},
		{"", ""},
		{".", ""},
		{"a..example.com", ""},
		{"example.com/path", ""},
		{"example.com:443", ""},
	}
	for _, tc := range cases {
		got, err := ReachHost(tc.host, testOptions())
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("ReachHost(%q) = %q, %v; want %q", tc.host, got, err, tc.want)
		}
	}
}

// TestReachHostWildcardOverTheDashboard proves that the administrator list does
// not open the dashboard host, and that a wildcard matches one label only.
func TestReachHostWildcardOverTheDashboard(t *testing.T) {
	o := testOptions()
	o.DashboardHost = "varroa.corp.internal"
	o.AllowedInternalHosts = []string{"*.corp.internal", "*.internal"}
	if got, err := ReachHost("*.corp.internal", o); err == nil || !strings.Contains(err.Error(), "covers the dashboard host") {
		t.Errorf("ReachHost = %q, %v; want the dashboard error", got, err)
	}
	if got, err := ReachHost("*.internal", o); got != "*.internal" || err != nil {
		t.Errorf("ReachHost = %q, %v; want the wildcard of two levels above", got, err)
	}
	o.DashboardHost = ""
	if got, err := ReachHost("*.corp.internal", o); got != "*.corp.internal" || err != nil {
		t.Errorf("ReachHost without a dashboard host = %q, %v", got, err)
	}
}

func TestCron(t *testing.T) {
	cases := []struct {
		schedule, zone string
		ok             bool
	}{
		{"*/5 * * * *", "", true},
		{"0 6 * * 1-5", "Europe/Berlin", true},
		{"0 0 29 2 *", "UTC", true},
		{"0 0 6 * * 1", "", false},
		{"0 6 * *", "", false},
		{"@every 1m", "", false},
		{"@daily", "", false},
		{"61 * * * *", "", false},
		{"0 0 30 2 *", "", false},
		{"0 6 * * *", "Mars/Base", false},
		{"0 6 * * *", "Local", false},
		{"TZ=Europe/Berlin 0 6 * * *", "", false},
		{"CRON_TZ=UTC", "", false},
		{"TZ=UTC", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		sched, loc, err := Cron(tc.schedule, tc.zone)
		if (err == nil) != tc.ok || (sched != nil) != tc.ok || (loc != nil) != tc.ok {
			t.Errorf("Cron(%q, %q) = %v, %v, %v; want ok=%v", tc.schedule, tc.zone, sched, loc, err, tc.ok)
		}
	}
	if _, _, err := Cron("0 0 30 2 *", ""); err == nil || !strings.Contains(err.Error(), "no fire time in the next five years") {
		t.Errorf("error = %v, want one that names five years", err)
	}
}

// TestCronUsesTheZone proves that a time in UTC gives the fire time of the zone.
func TestCronUsesTheZone(t *testing.T) {
	sched, loc, err := Cron("0 6 * * *", "America/New_York")
	if err != nil || loc.String() != "America/New_York" {
		t.Fatalf("Cron = %v, %v", loc, err)
	}
	now := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	if got, want := sched.Next(now), time.Date(2026, 1, 10, 11, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("Next = %s, want %s", got.UTC(), want)
	}
	utc, _, err := Cron("0 6 * * *", "")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := utc.Next(now.In(loc)), time.Date(2026, 1, 10, 6, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("Next in UTC = %s, want %s", got.UTC(), want)
	}
}

func validSpec() *v1alpha1.AgentTaskSpec {
	return &v1alpha1.AgentTaskSpec{
		TenantRef: v1alpha1.AgentTaskTenantRef{Name: "tenant-a"},
		Image:     "registry.example.com/agent@sha256:" + strings.Repeat("a", 64),
		Command:   []string{"run"},
	}
}

// imageOf returns an image name of the given number of characters.
func imageOf(length int) string {
	digest := "@sha256:" + strings.Repeat("a", 64)
	return strings.Repeat("é", length-len(digest)) + digest
}

func TestSpec(t *testing.T) {
	// The parts keep a token shape out of this file.
	token := "gh" + "p_" + strings.Repeat("x", 36)
	secret := &v1alpha1.AgentTaskReachCredential{SecretRef: &v1alpha1.AgentTaskSecretRef{Name: "s", Key: "k"}}
	repo := &v1alpha1.AgentTaskWorkspace{Repository: "https://Git.example.com/acme/app.git"}
	limits := func(timeout time.Duration, cpu, memory string) *v1alpha1.AgentTaskLimits {
		return &v1alpha1.AgentTaskLimits{Timeout: &metav1.Duration{Duration: timeout}, CPU: resource.MustParse(cpu), Memory: resource.MustParse(memory)}
	}
	cases := []struct {
		name string
		edit func(s *v1alpha1.AgentTaskSpec)
		// want lists the fields of the problems.
		want []string
	}{
		{"valid", func(*v1alpha1.AgentTaskSpec) {}, nil},
		{"image with a tag", func(s *v1alpha1.AgentTaskSpec) { s.Image = "ghcr.io/acme/agent:latest" }, []string{"image"}},
		{"image with a short digest", func(s *v1alpha1.AgentTaskSpec) { s.Image = "ghcr.io/acme/agent@sha256:abc" }, []string{"image"}},
		{"image at the maximum length", func(s *v1alpha1.AgentTaskSpec) { s.Image = imageOf(512) }, nil},
		{"image above the maximum length", func(s *v1alpha1.AgentTaskSpec) { s.Image = imageOf(513) }, []string{"image"}},
		{"command item at the maximum length", func(s *v1alpha1.AgentTaskSpec) { s.Command = []string{strings.Repeat("é", 4096)} }, nil},
		{"command item above the maximum length", func(s *v1alpha1.AgentTaskSpec) {
			s.Command = []string{"run", strings.Repeat("é", 4097)}
		}, []string{"command[1]"}},
		{"env value at the maximum length", func(s *v1alpha1.AgentTaskSpec) {
			s.Env = []v1alpha1.AgentTaskEnv{{Name: "TEXT", Value: strings.Repeat("é", 32768)}}
		}, nil},
		{"env value above the maximum length", func(s *v1alpha1.AgentTaskSpec) {
			s.Env = []v1alpha1.AgentTaskEnv{{Name: "TEXT", Value: strings.Repeat("é", 32769)}}
		}, []string{"env[0].value"}},
		{"plain env", func(s *v1alpha1.AgentTaskSpec) { s.Env = []v1alpha1.AgentTaskEnv{{Name: "LEVEL", Value: "debug"}} }, nil},
		{"credential env", func(s *v1alpha1.AgentTaskSpec) {
			s.Env = []v1alpha1.AgentTaskEnv{{Name: "LEVEL"}, {Name: "KEY", Value: token}}
		}, []string{"env[1].value"}},
		{"reserved env", func(s *v1alpha1.AgentTaskSpec) {
			s.Env = []v1alpha1.AgentTaskEnv{{Name: "VARROA_RUN_ID", Value: "x"}}
		}, []string{"env[0].name"}},
		{"cron", func(s *v1alpha1.AgentTaskSpec) {
			s.Triggers = []v1alpha1.AgentTaskTrigger{{Type: "cron", Schedule: "0 6 * * *"}, {Type: "cron", Schedule: "@every 1m"}}
		}, []string{"triggers[1].schedule"}},
		{"forge events", func(s *v1alpha1.AgentTaskSpec) {
			s.Triggers = []v1alpha1.AgentTaskTrigger{{Type: "forge", Events: []string{
				"pull_request.opened", "pull_request.synchronize", "pull_request.reopened", "issue_comment.created", "push",
			}, Repository: "https://git.example.com/acme/app"}}
		}, nil},
		{"unknown forge event", func(s *v1alpha1.AgentTaskSpec) {
			s.Triggers = []v1alpha1.AgentTaskTrigger{{Type: "forge", Events: []string{"push", "pull_request.closed", "release"}, Repository: "https://git.example.com/acme/app"}}
		}, []string{"triggers[0].events", "triggers[0].events"}},
		{"forge repository with no host", func(s *v1alpha1.AgentTaskSpec) {
			s.Triggers = []v1alpha1.AgentTaskTrigger{{Type: "forge", Events: []string{"push"}, Repository: "https:///acme/app"}}
		}, []string{"triggers[0].repository"}},
		{"platform event names are not forge names", func(s *v1alpha1.AgentTaskSpec) {
			s.Triggers = []v1alpha1.AgentTaskTrigger{{Type: "platform", Events: []string{"run.failed"}}}
		}, nil},
		{"limits at the maximum", func(s *v1alpha1.AgentTaskSpec) { s.Limits = limits(4*time.Hour, "2", "4Gi") }, nil},
		{"limits above the maximum", func(s *v1alpha1.AgentTaskSpec) { s.Limits = limits(5*time.Hour, "2100m", "5Gi") },
			[]string{"limits.timeout", "limits.cpu", "limits.memory"}},
		{"negative limits", func(s *v1alpha1.AgentTaskSpec) { s.Limits = limits(-time.Hour, "-1", "-1Gi") }, []string{"limits.timeout", "limits.cpu", "limits.memory"}},
		{"workspace", func(s *v1alpha1.AgentTaskSpec) { s.Workspace = repo }, nil},
		{"workspace that is not a repository", func(s *v1alpha1.AgentTaskSpec) {
			s.Workspace = &v1alpha1.AgentTaskWorkspace{Repository: "https://git.example.com/acme"}
		}, []string{"workspace.repository"}},
		{"address", func(s *v1alpha1.AgentTaskSpec) {
			s.Reach = []v1alpha1.AgentTaskReach{{Host: "api.example.com"}, {Host: "10.0.0.5"}}
		}, []string{"reach[1].host"}},
		{"allowed host over http with a credential", func(s *v1alpha1.AgentTaskSpec) {
			s.Reach = []v1alpha1.AgentTaskReach{{Host: allowedHost, Port: 8080, Scheme: "http", Credential: secret}}
		}, nil},
		{"public host over http", func(s *v1alpha1.AgentTaskSpec) {
			s.Reach = []v1alpha1.AgentTaskReach{{Host: "api.example.com", Scheme: "http"}}
		}, []string{"reach[0].scheme"}},
		{"allowed wildcard over http", func(s *v1alpha1.AgentTaskSpec) {
			s.Reach = []v1alpha1.AgentTaskReach{{Host: "*.models.internal", Scheme: "http"}}
		}, nil},
		{"wildcard over http with an exact list entry", func(s *v1alpha1.AgentTaskSpec) {
			s.Reach = []v1alpha1.AgentTaskReach{{Host: "api.partner.example.com", Scheme: "http"}, {Host: "*.api.partner.example.com", Scheme: "http"}}
		}, []string{"reach[1].scheme"}},
		{"passthrough with a credential", func(s *v1alpha1.AgentTaskSpec) {
			s.Reach = []v1alpha1.AgentTaskReach{{Host: "api.example.com", Passthrough: true, Credential: secret}}
		}, []string{"reach[0].credential"}},
		{"a credential with a declaration", func(s *v1alpha1.AgentTaskSpec) {
			s.Reach = []v1alpha1.AgentTaskReach{{Host: "api.example.com", Credential: &v1alpha1.AgentTaskReachCredential{EngineCredential: "model"}}}
		}, nil},
		{"a credential with no source, and one with two", func(s *v1alpha1.AgentTaskSpec) {
			two := *secret
			two.EngineCredential = "model"
			s.Reach = []v1alpha1.AgentTaskReach{{Host: "api.example.com", Credential: &v1alpha1.AgentTaskReachCredential{}}, {Host: "b.example.com", Credential: &two}}
		}, []string{"reach[0].credential", "reach[1].credential"}},
		{"reserved reach env", func(s *v1alpha1.AgentTaskSpec) {
			s.Reach = []v1alpha1.AgentTaskReach{{Host: "api.example.com", Env: "VARROA_KEY"}}
		}, []string{"reach[0].env"}},
		{"repeated host, one with no port", func(s *v1alpha1.AgentTaskSpec) {
			s.Reach = []v1alpha1.AgentTaskReach{{Host: "api.example.com"}, {Host: "API.example.com.", Port: 443}}
		}, []string{"reach[1].host"}},
		{"one host on two ports", func(s *v1alpha1.AgentTaskSpec) {
			s.Reach = []v1alpha1.AgentTaskReach{{Host: "api.example.com"}, {Host: "api.example.com", Port: 8443}}
		}, nil},
		{"workspace on an address", workspaceOn("10.0.0.5"), []string{"workspace.repository"}},
		{"workspace on an IPv6 address", workspaceOn("[fd00::5]"), []string{"workspace.repository"}},
		{"workspace on one label", workspaceOn("forgejo"), []string{"workspace.repository"}},
		{"workspace on a wildcard", workspaceOn("*.example.com"), []string{"workspace.repository"}},
		{"workspace on a Service", workspaceOn("forgejo.forgejo.svc.cluster.local"), []string{"workspace.repository"}},
		{"forge host of the workspace, no port", func(s *v1alpha1.AgentTaskSpec) {
			s.Workspace = repo
			s.Reach = []v1alpha1.AgentTaskReach{{Host: "git.example.com"}}
		}, []string{"reach[0].host"}},
		{"forge host of the workspace, port 443", func(s *v1alpha1.AgentTaskSpec) {
			s.Workspace = repo
			s.Reach = []v1alpha1.AgentTaskReach{{Host: "git.example.com.", Port: 443}}
		}, []string{"reach[0].host"}},
		{"forge host of the workspace, other port", func(s *v1alpha1.AgentTaskSpec) {
			s.Workspace = repo
			s.Reach = []v1alpha1.AgentTaskReach{{Host: "git.example.com", Port: 8443}}
		}, nil},
		{"wildcard over the forge host, no port, and one below it", func(s *v1alpha1.AgentTaskSpec) {
			s.Workspace = &v1alpha1.AgentTaskWorkspace{Repository: "https://git.example.org/acme/app"}
			s.Reach = []v1alpha1.AgentTaskReach{{Host: "*.example.org"}, {Host: "*.git.example.org", Port: 443}}
		}, []string{"reach[0].host"}},
		{"wildcard over the forge host, port 443", func(s *v1alpha1.AgentTaskSpec) {
			s.Workspace = &v1alpha1.AgentTaskWorkspace{Repository: "https://git.example.org/acme/app"}
			s.Reach = []v1alpha1.AgentTaskReach{{Host: "*.Example.org.", Port: 443}}
		}, []string{"reach[0].host"}},
		{"wildcard over the forge host, other port", func(s *v1alpha1.AgentTaskSpec) {
			s.Workspace = &v1alpha1.AgentTaskWorkspace{Repository: "https://git.example.org/acme/app"}
			s.Reach = []v1alpha1.AgentTaskReach{{Host: "*.example.org", Port: 8443}}
		}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := validSpec()
			tc.edit(spec)
			problems := Spec(spec, testOptions())
			fields := make([]string, 0, len(problems))
			for _, p := range problems {
				fields = append(fields, p.Field)
				if strings.Contains(p.Message, token) {
					t.Errorf("the message of %s holds the env value", p.Field)
				}
			}
			if !slices.Equal(fields, tc.want) {
				t.Errorf("fields = %v, want %v", fields, tc.want)
			}
		})
	}
}

// TestSpecRefusesPipelineTrigger holds the cases of the CRD for a pipeline trigger, so
// the write routes and the API server give one answer.
func TestSpecRefusesPipelineTrigger(t *testing.T) {
	pipeline := func(jobs ...string) v1alpha1.AgentTaskTrigger {
		return v1alpha1.AgentTaskTrigger{Type: v1alpha1.AgentTaskTriggerPipeline, Jobs: jobs}
	}
	for _, tc := range []struct {
		name     string
		triggers []v1alpha1.AgentTaskTrigger
		want     []Problem
	}{
		{"no jobs", []v1alpha1.AgentTaskTrigger{pipeline()}, nil},
		{"32 jobs", []v1alpha1.AgentTaskTrigger{pipeline(slices.Repeat([]string{"app/main"}, 32)...)}, nil},
		{"a folder, and a * in the middle", []v1alpha1.AgentTaskTrigger{pipeline("app/*", "deploy/*/prod")}, nil},
		{"beside another type", []v1alpha1.AgentTaskTrigger{{Type: "manual"}, pipeline("app/main")}, nil},
		{"two pipeline triggers", []v1alpha1.AgentTaskTrigger{pipeline(), pipeline("app/main")},
			[]Problem{{Field: "triggers[1].type", Message: "at most one trigger can have the type pipeline"}}},
		{"33 jobs", []v1alpha1.AgentTaskTrigger{pipeline(slices.Repeat([]string{"app/main"}, 33)...)},
			[]Problem{{Field: "triggers[0].jobs", Message: "the list holds 33 jobs, above the maximum 32"}}},
		{"empty entries", []v1alpha1.AgentTaskTrigger{pipeline("app/main", "", "")},
			[]Problem{{Field: "triggers[0].jobs[1]", Message: "the job path is empty"}}},
		{"jobs on a cron trigger", []v1alpha1.AgentTaskTrigger{{Type: "cron", Schedule: "0 6 * * *", Jobs: []string{"app/main"}}},
			[]Problem{{Field: "triggers[0].jobs", Message: "jobs is allowed only on a pipeline trigger"}}},
	} {
		spec := validSpec()
		spec.Triggers = tc.triggers
		if got := Spec(spec, testOptions()); !slices.Equal(got, tc.want) {
			t.Errorf("%s: problems = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// workspaceOn returns an edit that sets a workspace on a forge host.
func workspaceOn(host string) func(*v1alpha1.AgentTaskSpec) {
	return func(s *v1alpha1.AgentTaskSpec) {
		s.Workspace = &v1alpha1.AgentTaskWorkspace{Repository: "https://" + host + "/acme/app"}
	}
}

// TestWorkspaceHostAllowed proves that the administrator list opens a Service
// name and no address.
func TestWorkspaceHostAllowed(t *testing.T) {
	o := testOptions()
	o.AllowedInternalHosts = []string{"forgejo.forgejo.svc.cluster.local", "10.0.0.5"}
	for host, want := range map[string]int{
		"Forgejo.forgejo.svc.cluster.local.": 0,
		"gitea.forgejo.svc.cluster.local":    1,
		"10.0.0.5":                           1,
		"git.example.com":                    0,
	} {
		spec := validSpec()
		workspaceOn(host)(spec)
		if got := Spec(spec, o); len(got) != want {
			t.Errorf("%s: problems = %v, want %d", host, got, want)
		}
	}
}

func TestClamp(t *testing.T) {
	o := testOptions()
	in := v1alpha1.AgentTaskLimits{
		Timeout: &metav1.Duration{Duration: 9 * time.Hour}, CPU: resource.MustParse("8"), Memory: resource.MustParse("1Gi"), RunsPerDay: 7,
	}
	got := Clamp(in, o)
	if got.Timeout.Duration != o.MaxTimeout || got.CPU.Cmp(o.MaxCPU) != 0 || got.Memory.Cmp(in.Memory) != 0 || got.RunsPerDay != 7 {
		t.Errorf("Clamp = %+v", got)
	}
	if in.Timeout.Duration != 9*time.Hour {
		t.Error("Clamp changed its argument")
	}
	low := o
	low.MaxTimeout = time.Minute
	for name, tc := range map[string]struct {
		in      v1alpha1.AgentTaskLimits
		o       Options
		timeout time.Duration
	}{
		"no limits": {v1alpha1.AgentTaskLimits{}, o, 30 * time.Minute},
		"zero":      {v1alpha1.AgentTaskLimits{Timeout: &metav1.Duration{}, CPU: resource.MustParse("0"), Memory: resource.MustParse("0")}, o, 30 * time.Minute},
		"negative": {v1alpha1.AgentTaskLimits{
			Timeout: &metav1.Duration{Duration: -time.Hour}, CPU: resource.MustParse("-1"), Memory: resource.MustParse("-1Gi"),
		}, o, 30 * time.Minute},
		"a maximum below the default": {v1alpha1.AgentTaskLimits{}, low, time.Minute},
	} {
		got := Clamp(tc.in, tc.o)
		if got.Timeout.Duration != tc.timeout || got.CPU.Cmp(resource.MustParse("1")) != 0 || got.Memory.Cmp(resource.MustParse("1Gi")) != 0 {
			t.Errorf("%s: Clamp = %+v", name, got)
		}
	}
}

func TestOptionsFromEnv(t *testing.T) {
	clearEnv := func(t *testing.T) {
		for _, name := range []string{EnvMaxTimeout, EnvMaxCPU, EnvMaxMemory, EnvAllowedInternalHosts, EnvDashboardURL} {
			t.Setenv(name, "")
		}
	}
	t.Run("defaults", func(t *testing.T) {
		clearEnv(t)
		o, err := OptionsFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		if o.MaxTimeout != 4*time.Hour || o.MaxCPU.String() != "2" || o.MaxMemory.String() != "4Gi" || len(o.AllowedInternalHosts) != 0 || o.DashboardHost != "" {
			t.Errorf("options = %+v", o)
		}
	})
	t.Run("values", func(t *testing.T) {
		clearEnv(t)
		t.Setenv(EnvMaxTimeout, "90m")
		t.Setenv(EnvMaxCPU, "500m")
		t.Setenv(EnvMaxMemory, "2Gi")
		t.Setenv(EnvAllowedInternalHosts, "Models.svc., db,")
		t.Setenv(EnvDashboardURL, "https://Varroa.example.com:8443/ui")
		o, err := OptionsFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		if o.MaxTimeout != 90*time.Minute || o.MaxCPU.String() != "500m" || o.MaxMemory.String() != "2Gi" ||
			!slices.Equal(o.AllowedInternalHosts, []string{"models.svc", "db"}) || o.DashboardHost != "varroa.example.com" {
			t.Errorf("options = %+v", o)
		}
	})
	for name, bad := range map[string][]string{
		EnvMaxTimeout: {"4", "0s", "-1h"}, EnvMaxCPU: {"two", "0"}, EnvMaxMemory: {"4GG", "-1Gi"}, EnvDashboardURL: {"http://[::1"},
	} {
		for _, v := range bad {
			t.Run(name+"="+v, func(t *testing.T) {
				clearEnv(t)
				t.Setenv(name, v)
				if _, err := OptionsFromEnv(); err == nil || !strings.Contains(err.Error(), name) {
					t.Errorf("error = %v, want one that names %s", err, name)
				}
			})
		}
	}
}

// TestValidateDeclarations proves that a task can use only a secretText declaration
// for tasks, and that no problem names a part of the reference.
func TestValidateDeclarations(t *testing.T) {
	declare := func(id, kind, use string) v1alpha1.EngineCredential {
		return v1alpha1.EngineCredential{ID: id, Kind: kind, Use: use, From: v1alpha1.EngineRef{Role: "the-role", Path: "kv/the-path"}}
	}
	tenant := &v1alpha1.Tenant{Spec: v1alpha1.TenantSpec{Pipelines: &v1alpha1.TenantPipelinesSpec{Secrets: &v1alpha1.TenantSecretsSpec{
		Credentials: []v1alpha1.EngineCredential{
			declare("model", v1alpha1.EngineCredentialSecretText, v1alpha1.EngineCredentialUseAgentTask),
			declare("build", v1alpha1.EngineCredentialSecretText, v1alpha1.EngineCredentialUsePipeline),
			declare("no-use", v1alpha1.EngineCredentialSecretText, ""),
			declare("login", v1alpha1.EngineCredentialUsernamePassword, v1alpha1.EngineCredentialUseAgentTask),
		}}}}}
	spec := &v1alpha1.AgentTaskSpec{Reach: []v1alpha1.AgentTaskReach{
		{Host: "open.example.com"},
		{Host: "s.example.com", Credential: &v1alpha1.AgentTaskReachCredential{SecretRef: &v1alpha1.AgentTaskSecretRef{Name: "build", Key: "k"}}},
	}}
	for _, id := range []string{"model", "build", "no-use", "login", "absent"} {
		spec.Reach = append(spec.Reach, v1alpha1.AgentTaskReach{Host: id + ".example.com", Credential: &v1alpha1.AgentTaskReachCredential{EngineCredential: id}})
	}
	text := func(problems []Problem) string {
		var b strings.Builder
		for _, p := range problems {
			b.WriteString(p.Field + ": " + p.Message + "\n")
		}
		return b.String()
	}
	const forPipelines = "the declaration is for pipelines, and a task needs one with use: agentTask\n"
	want := `reach[3].credential.engineCredential: the reach entry "build.example.com" names "build": ` + forPipelines +
		`reach[4].credential.engineCredential: the reach entry "no-use.example.com" names "no-use": ` + forPipelines +
		`reach[5].credential.engineCredential: the reach entry "login.example.com" names "login": a task can use only a declaration of the kind secretText` + "\n" +
		`reach[6].credential.engineCredential: the reach entry "absent.example.com" names "absent": the Tenant has no declaration with this id` + "\n"
	if got := text(Declarations(spec, tenant)); got != want {
		t.Errorf("problems\n%swant\n%s", got, want)
	}
	for name, pipelines := range map[string]*v1alpha1.TenantPipelinesSpec{"no pipelines": nil, "no secrets": {}} {
		if got := Declarations(spec, &v1alpha1.Tenant{Spec: v1alpha1.TenantSpec{Pipelines: pipelines}}); len(got) != 5 {
			t.Errorf("%s: %d problems, want five", name, len(got))
		}
	}
}
