package validate

import (
	"errors"
	"fmt"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// Declaration returns the declaration of the Tenant that an engineCredential
// names, or an error when no task can use it. The error names no part of the
// reference.
func Declaration(tenant *v1alpha1.Tenant, id string) (v1alpha1.EngineCredential, error) {
	if p := tenant.Spec.Pipelines; p != nil && p.Secrets != nil {
		for _, d := range p.Secrets.Credentials {
			switch {
			case d.ID != id:
				continue
			case d.Use != v1alpha1.EngineCredentialUseAgentTask:
				return v1alpha1.EngineCredential{}, errors.New("the declaration is for pipelines, and a task needs one with use: agentTask")
			// A header carries one text. Each other kind is a file, a key, or a
			// value with a user name.
			case d.Kind != v1alpha1.EngineCredentialSecretText:
				return v1alpha1.EngineCredential{}, errors.New("a task can use only a declaration of the kind secretText")
			}
			return d, nil
		}
	}
	return v1alpha1.EngineCredential{}, errors.New("the Tenant has no declaration with this id")
}

// Declarations returns a problem for each engineCredential of a spec that the
// Tenant does not declare for its tasks. Spec cannot do this, because it gets no
// Tenant.
func Declarations(spec *v1alpha1.AgentTaskSpec, tenant *v1alpha1.Tenant) []Problem {
	var out []Problem
	for i, r := range spec.Reach {
		if r.Credential == nil || r.Credential.EngineCredential == "" {
			continue
		}
		id := r.Credential.EngineCredential
		if _, err := Declaration(tenant, id); err != nil {
			out = append(out, Problem{
				Field:   fmt.Sprintf("reach[%d].credential.engineCredential", i),
				Message: fmt.Sprintf("the reach entry %q names %q: %v", r.Host, id, err),
			})
		}
	}
	return out
}
