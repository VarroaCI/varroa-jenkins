package controller

import (
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// TestBuiltinRoles_AgentTaskVerbs proves that only the operator role names the
// agenttasks resource, with the one verb unattended. The admin role holds the
// verb through its wildcard and carries no entry of its own.
func TestBuiltinRoles_AgentTaskVerbs(t *testing.T) {
	seen := map[string]bool{}
	for _, role := range builtinRoles() {
		seen[role.Name] = true
		rule := findAPIRule(role.Spec.APIRules, "agenttasks")
		switch role.Name {
		case "operator":
			if rule == nil || !stringSlicesEqual(rule.Verbs, []string{"unattended"}) {
				t.Errorf("operator agenttasks rule = %+v, want [unattended]", rule)
			}
		case "admin":
			if rule != nil {
				t.Errorf("admin agenttasks rule = %+v, want none", rule)
			}
			if !hasWildcardRule(role) {
				t.Error("admin must hold the wildcard rule")
			}
		default:
			if rule != nil {
				t.Errorf("role %s agenttasks rule = %+v, want none", role.Name, rule)
			}
		}
	}
	for _, name := range []string{"admin", "operator", "developer", "viewer"} {
		if !seen[name] {
			t.Errorf("builtinRoles() misses the role %s", name)
		}
	}
}

func hasWildcardRule(role *v1alpha1.VarroaRole) bool {
	for _, r := range role.Spec.APIRules {
		if stringSlicesEqual(r.Resources, []string{"*"}) && stringSlicesEqual(r.Verbs, []string{"*"}) {
			return true
		}
	}
	return false
}
