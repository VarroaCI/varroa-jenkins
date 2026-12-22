package api

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// agentTaskAuthorizer binds the subject to one role at the given scope. The
// rules mirror the built-in roles. The controller test
// TestBuiltinRoles_AgentTaskVerbs keeps the two in step.
func agentTaskAuthorizer(role, subject string, scope *v1alpha1.VarroaRoleBindingScope) *Authorizer {
	rules := map[string][]v1alpha1.APIRule{
		"admin":     {{Resources: []string{"*"}, Verbs: []string{"*"}}},
		"operator":  {{Resources: []string{"agenttasks"}, Verbs: []string{"unattended"}}, {Resources: []string{"agentsessions"}, Verbs: []string{"read"}}},
		"developer": {{Resources: []string{"pipelines"}, Verbs: []string{"read", "write"}}},
		"viewer":    {{Resources: []string{"pipelines"}, Verbs: []string{"read"}}},
	}
	return NewAuthorizer(testResolver(
		[]*v1alpha1.VarroaRole{{ObjectMeta: metav1.ObjectMeta{Name: role}, Spec: v1alpha1.VarroaRoleSpec{APIRules: rules[role]}}},
		[]*v1alpha1.VarroaRoleBinding{{
			ObjectMeta: metav1.ObjectMeta{Name: role + "-binding"},
			Spec: v1alpha1.VarroaRoleBindingSpec{
				Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: subject}}, RoleRef: role, Scope: scope,
			},
		}},
	), false)
}

// TestCanGrantTaskUnattended_Matrix proves that only a cluster-wide operator or
// admin holds the task grant, and that a task principal cannot grant itself.
func TestCanGrantTaskUnattended_Matrix(t *testing.T) {
	const principal = "agent:ns-a/tenant-a/tasks/review"
	namespaced := &v1alpha1.VarroaRoleBindingScope{Namespaces: []string{"ns-a"}}
	tenantScoped := &v1alpha1.VarroaRoleBindingScope{Tenants: []v1alpha1.TenantScope{{Name: "tenant-a"}}}
	cases := []struct {
		name, role, subject string
		scope               *v1alpha1.VarroaRoleBindingScope
		want                bool
	}{
		{"operator", "operator", "alice", nil, true},
		{"admin", "admin", "alice", nil, true},
		{"developer", "developer", "alice", nil, false},
		{"viewer", "viewer", "alice", nil, false},
		{"namespace-scoped operator", "operator", "alice", namespaced, false},
		{"task principal", "developer", principal, tenantScoped, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := agentTaskAuthorizer(c.role, c.subject, c.scope)
			claims := &auth.Claims{Subject: c.subject}
			if got := a.CanGrantTaskUnattended(claims); got != c.want {
				t.Errorf("CanGrantTaskUnattended = %v, want %v", got, c.want)
			}
			if got := a.CanReadAgentSessions(claims); got != c.want {
				t.Errorf("CanReadAgentSessions = %v, want %v", got, c.want)
			}
			if a.CanGrantTaskUnattended(nil) {
				t.Error("a nil identity must hold no task grant")
			}
		})
	}
}
