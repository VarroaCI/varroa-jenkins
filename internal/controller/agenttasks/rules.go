package agenttasks

import (
	"errors"
	"fmt"
	"slices"

	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/sandboxapi"
	v2 "github.com/varroaci/varroa-jenkins/internal/agent/sandbox/v2"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
)

const (
	schemeHTTP  = "http"
	schemeHTTPS = "https"

	defaultRulePort = 443

	headerAuthorization = "Authorization"

	// The audiences that the token endpoint answers.
	audienceVarroa    = "varroa"
	audienceWorkspace = "workspace"
	audienceReach     = "reach/%d"
)

// RuleOptions holds the settings of the install that the rules need.
type RuleOptions struct {
	// DashboardHost is the host of the dashboard address, with no port.
	DashboardHost string
	// AllowedInternalHosts is the administrator list, in the form of
	// validate.OptionsFromEnv.
	AllowedInternalHosts []string
}

func (o RuleOptions) validateOptions() validate.Options {
	return validate.Options{DashboardHost: o.DashboardHost, AllowedInternalHosts: o.AllowedInternalHosts}
}

// BuildRules returns the egress rules of one run: the dashboard, the forge host
// of the workspace, and one rule for each reach entry. A rule names the
// audience of a token and holds no credential value. The function checks the
// forge host and each reach entry again, because a request is not a validated
// object.
func BuildRules(req sandboxapi.StartRequest, o RuleOptions) ([]v2.Rule, error) {
	if o.DashboardHost == "" {
		return nil, errors.New("the install has no dashboard host")
	}
	rules := []v2.Rule{{
		Host: o.DashboardHost, Port: defaultRulePort, Scheme: schemeHTTPS,
		Inject: &v2.Injection{Audience: audienceVarroa, Header: headerAuthorization, Prefix: "Bearer "},
	}}
	workspaceHost := ""
	if req.Workspace != nil {
		repo, err := forgeurl.NormalizeRepoURL(req.Workspace.Repository)
		if err != nil {
			return nil, fmt.Errorf("the workspace repository: %w", err)
		}
		if workspaceHost, err = validate.WorkspaceHost(repo.Host, o.validateOptions()); err != nil {
			return nil, fmt.Errorf("the workspace repository: the forge host %s: %w", repo.Host, err)
		}
		rules = append(rules, v2.Rule{
			Host: workspaceHost, Port: defaultRulePort, Scheme: schemeHTTPS,
			Inject: &v2.Injection{Audience: audienceWorkspace, Header: headerAuthorization, Prefix: "Basic "},
		})
	}
	for i, r := range req.Reach {
		rule, err := reachRule(i, r, req.Fork, o)
		if err != nil {
			return nil, fmt.Errorf("reach[%d] (%s): %w", i, r.Host, err)
		}
		rules = append(rules, rule)
	}

	type target struct {
		host string
		port int
	}
	seen := map[target]bool{}
	for _, r := range rules {
		key := target{r.Host, r.Port}
		if seen[key] {
			return nil, fmt.Errorf("two rules name the host %s and the port %d", r.Host, r.Port)
		}
		seen[key] = true
		// The match order of an exact rule and a wildcard rule is no contract of
		// Agent Substrate, so no wildcard may cover the workspace rule.
		if r.Port == defaultRulePort && validate.WildcardCovers(r.Host, workspaceHost) {
			return nil, fmt.Errorf("the wildcard %s covers the forge host %s of the workspace", r.Host, workspaceHost)
		}
	}
	return rules, nil
}

func reachRule(i int, r sandboxapi.Reach, fork bool, o RuleOptions) (v2.Rule, error) {
	host, err := validate.ReachHost(r.Host, o.validateOptions())
	if err != nil {
		return v2.Rule{}, err
	}
	rule := v2.Rule{Host: host, Port: r.Port, Scheme: r.Scheme, Passthrough: r.Passthrough}
	if rule.Port == 0 {
		rule.Port = defaultRulePort
	}
	switch rule.Scheme {
	case "":
		rule.Scheme = schemeHTTPS
	case schemeHTTPS:
	case schemeHTTP:
		if !slices.Contains(o.AllowedInternalHosts, host) {
			return v2.Rule{}, errors.New("http needs a host of the administrator list")
		}
	default:
		return v2.Rule{}, errors.New("the scheme is not http or https")
	}
	if r.SecretName == "" || r.Passthrough || (fork && !r.AllowForks) {
		return rule, nil
	}
	if r.Header == "" {
		return v2.Rule{}, errors.New("the entry has a credential and no header")
	}
	rule.Inject = &v2.Injection{Audience: fmt.Sprintf(audienceReach, i), Header: r.Header, Prefix: r.Prefix}
	return rule, nil
}
