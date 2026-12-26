package agenttasks

import (
	"reflect"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/sandboxapi"
	v2 "github.com/varroaci/varroa-jenkins/internal/agent/sandbox/v2"
)

var ruleOptions = RuleOptions{
	DashboardHost:        "varroa.example.com",
	AllowedInternalHosts: []string{"models.gateway.svc"},
}

// TestBuildRules checks each row of the rule table.
func TestBuildRules(t *testing.T) {
	t.Parallel()

	dashboard := v2.Rule{Host: "varroa.example.com", Port: 443, Scheme: "https", Inject: &v2.Injection{Audience: "varroa", Header: "Authorization", Prefix: "Bearer "}}
	reach := []sandboxapi.Reach{
		{Host: "API.Example.com.", SecretName: "model", Header: "X-Api-Key"},
		{Host: "*.example.org", Port: 8443, Scheme: "https"},
		{Host: "pinned.example.com", Passthrough: true, SecretName: "ignored", Header: "Authorization"},
		{Host: "models.gateway.svc", Port: 8080, Scheme: "http", SecretName: "internal", Header: "Authorization", Prefix: "Bearer ", AllowForks: true},
	}
	model := v2.Rule{Host: "api.example.com", Port: 443, Scheme: "https", Inject: &v2.Injection{Audience: "reach/0", Header: "X-Api-Key"}}
	modelNoKey := v2.Rule{Host: "api.example.com", Port: 443, Scheme: "https"}
	rest := []v2.Rule{
		{Host: "*.example.org", Port: 8443, Scheme: "https"},
		{Host: "pinned.example.com", Port: 443, Scheme: "https", Passthrough: true},
		{Host: "models.gateway.svc", Port: 8080, Scheme: "http", Inject: &v2.Injection{Audience: "reach/3", Header: "Authorization", Prefix: "Bearer "}},
	}
	for name, tc := range map[string]struct {
		req  sandboxapi.StartRequest
		want []v2.Rule
	}{
		"dashboard only": {sandboxapi.StartRequest{}, []v2.Rule{dashboard}},
		"workspace": {
			sandboxapi.StartRequest{Workspace: &sandboxapi.Workspace{Repository: "https://Git.example.com/a/b.git"}},
			[]v2.Rule{dashboard, {Host: "git.example.com", Port: 443, Scheme: "https", Inject: &v2.Injection{Audience: "workspace", Header: "Authorization", Prefix: "Basic "}}},
		},
		"reach": {sandboxapi.StartRequest{Reach: reach}, append([]v2.Rule{dashboard, model}, rest...)},
		"fork":  {sandboxapi.StartRequest{Reach: reach, Fork: true}, append([]v2.Rule{dashboard, modelNoKey}, rest...)},
	} {
		got, err := BuildRules(tc.req, ruleOptions)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: BuildRules = %+v, %v; want %+v", name, got, err, tc.want)
		}
	}
}

// TestBuildRulesRefuses checks each request that gives no policy.
func TestBuildRulesRefuses(t *testing.T) {
	t.Parallel()

	workspace := &sandboxapi.Workspace{Repository: "https://git.example.com/a/b"}
	const serviceRepo = "https://forgejo.forgejo.svc.cluster.local/a/b"
	// The dashboard is not below example.org, so a wildcard there passes ReachHost.
	orgWorkspace := &sandboxapi.Workspace{Repository: "https://git.example.org/a/b"}
	for name, tc := range map[string]struct {
		req  sandboxapi.StartRequest
		want string
	}{
		"repository":                    {sandboxapi.StartRequest{Workspace: &sandboxapi.Workspace{Repository: "http://git.example.com/a/b"}}, "workspace repository"},
		"workspace host in reach":       {sandboxapi.StartRequest{Workspace: workspace, Reach: []sandboxapi.Reach{{Host: "git.example.com"}}}, "two rules name the host git.example.com"},
		"workspace wildcard":            {sandboxapi.StartRequest{Workspace: orgWorkspace, Reach: []sandboxapi.Reach{{Host: "*.Example.org", Port: 443}}}, "covers the forge host git.example.org"},
		"workspace wildcard, no port":   {sandboxapi.StartRequest{Workspace: orgWorkspace, Reach: []sandboxapi.Reach{{Host: "*.example.org"}}}, "covers the forge host git.example.org"},
		"workspace with a trailing dot": {sandboxapi.StartRequest{Workspace: &sandboxapi.Workspace{Repository: "https://git.example.org./a/b"}, Reach: []sandboxapi.Reach{{Host: "git.example.org"}}}, "two rules"},
		"workspace on an address":       {sandboxapi.StartRequest{Workspace: &sandboxapi.Workspace{Repository: "https://10.0.0.5/a/b"}}, "10.0.0.5: an address is refused"},
		"workspace on a Service":        {sandboxapi.StartRequest{Workspace: &sandboxapi.Workspace{Repository: serviceRepo}}, "no public suffix"},
		"two equal entries":             {sandboxapi.StartRequest{Reach: []sandboxapi.Reach{{Host: "a.example.com"}, {Host: "A.example.com", Port: 443}}}, "two rules"},
		"forge on the dashboard":        {sandboxapi.StartRequest{Workspace: &sandboxapi.Workspace{Repository: "https://varroa.example.com/a/b"}}, "two rules"},
		"dashboard host":                {sandboxapi.StartRequest{Reach: []sandboxapi.Reach{{Host: "varroa.example.com"}}}, "reach[0] (varroa.example.com)"},
		"internal host":                 {sandboxapi.StartRequest{Reach: []sandboxapi.Reach{{Host: "a.example.com"}, {Host: "db.data.svc"}}}, "reach[1] (db.data.svc)"},
		"bare wildcard":                 {sandboxapi.StartRequest{Reach: []sandboxapi.Reach{{Host: "*"}}}, "reach[0]"},
		"http to a public host":         {sandboxapi.StartRequest{Reach: []sandboxapi.Reach{{Host: "a.example.com", Scheme: "http"}}}, "administrator list"},
		"other scheme":                  {sandboxapi.StartRequest{Reach: []sandboxapi.Reach{{Host: "a.example.com", Scheme: "ftp"}}}, "scheme"},
		"credential, no header":         {sandboxapi.StartRequest{Reach: []sandboxapi.Reach{{Host: "a.example.com", SecretName: "model"}}}, "no header"},
	} {
		if rules, err := BuildRules(tc.req, ruleOptions); err == nil || rules != nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: BuildRules = %v, %v; want an error with %q", name, rules, err, tc.want)
		}
	}
	if _, err := BuildRules(sandboxapi.StartRequest{}, RuleOptions{}); err == nil {
		t.Error("BuildRules with no dashboard host gave no error")
	}
	allowed := RuleOptions{DashboardHost: "varroa.example.com", AllowedInternalHosts: []string{"forgejo.forgejo.svc.cluster.local"}}
	rules, err := BuildRules(sandboxapi.StartRequest{Workspace: &sandboxapi.Workspace{Repository: serviceRepo}}, allowed)
	if err != nil || len(rules) != 2 || rules[1].Host != "forgejo.forgejo.svc.cluster.local" {
		t.Errorf("a Service of the administrator list: %v, %v", rules, err)
	}
	// An entry on another port of the forge host has its own rule.
	for _, host := range []string{"git.example.org", "*.example.org"} {
		req := sandboxapi.StartRequest{Workspace: orgWorkspace, Reach: []sandboxapi.Reach{{Host: host, Port: 8443}}}
		if rules, err := BuildRules(req, ruleOptions); err != nil || len(rules) != 3 {
			t.Errorf("%s on another port: %v, %v", host, rules, err)
		}
	}
	// With no workspace, a wildcard on port 443 covers no other rule.
	if _, err := BuildRules(sandboxapi.StartRequest{Reach: []sandboxapi.Reach{{Host: "*.example.org"}}}, ruleOptions); err != nil {
		t.Errorf("a wildcard with no workspace: %v", err)
	}
}

// TestRuleForEngineCredential proves that an entry with a declaration gets the rule of
// an entry with a Secret, also for a fork.
func TestRuleForEngineCredential(t *testing.T) {
	t.Parallel()

	entry := sandboxapi.Reach{Host: "api.example.com", Header: "X-Api-Key", Prefix: "Key "}
	for name, edit := range map[string]func(r *sandboxapi.StartRequest){
		"run":             func(*sandboxapi.StartRequest) {},
		"fork":            func(r *sandboxapi.StartRequest) { r.Fork = true },
		"fork, allowed":   func(r *sandboxapi.StartRequest) { r.Fork, r.Reach[0].AllowForks = true, true },
		"passthrough set": func(r *sandboxapi.StartRequest) { r.Reach[0].Passthrough = true },
	} {
		build := func(source func(r *sandboxapi.Reach)) []v2.Rule {
			t.Helper()
			req := sandboxapi.StartRequest{Reach: []sandboxapi.Reach{entry}}
			source(&req.Reach[0])
			edit(&req)
			rules, err := BuildRules(req, ruleOptions)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			return rules
		}
		want := build(func(r *sandboxapi.Reach) { r.SecretName = "model" })
		if got := build(func(r *sandboxapi.Reach) { r.Declaration = "model" }); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: rules = %+v, want %+v", name, got, want)
		}
		if injected := want[1].Inject != nil; injected != (name == "run" || name == "fork, allowed") {
			t.Errorf("%s: injected = %v", name, injected)
		}
	}
}
