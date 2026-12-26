package forgeops

import (
	"context"
	"sort"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

// chooseCredential returns the Tenant's tenant credentials that may reach host,
// sorted by id. A credential qualifies when it has a known kind, a token value,
// and a varroa.dev/allowed-hosts annotation that lists host. With the secrets
// engine on, each declaration for host takes its place by id, with no value yet.
func (o *Ops) chooseCredential(ctx context.Context, tenant, host string) ([]Credential, error) {
	t, err := crdstore.Get[v1alpha1.Tenant](ctx, o.store, tenant, "")
	if apierrors.IsNotFound(err) {
		return nil, replyErr(forgeapi.CodeNoMatchingCredential, "tenant %q has no pipelines agent namespace", tenant)
	}
	if err != nil {
		return nil, replyErr(forgeapi.CodeInternal, "read tenant %q failed", tenant)
	}
	if t.Spec.Pipelines == nil || t.Spec.Pipelines.AgentNamespace == "" {
		return nil, replyErr(forgeapi.CodeNoMatchingCredential, "tenant %q has no pipelines agent namespace", tenant)
	}
	ns := t.Spec.Pipelines.AgentNamespace

	records, err := o.secrets.ListSecrets(ctx, ns, v1alpha1.TenantCredentialSelector)
	if err != nil {
		return nil, replyErr(forgeapi.CodeInternal, "list tenant credentials of tenant %q failed", tenant)
	}
	var out []Credential
	for _, rec := range records {
		name := string(rec["_name"])
		if name == "" {
			continue
		}
		ann, err := o.secrets.GetSecretAnnotations(ctx, name, ns)
		if err != nil {
			continue
		}
		c, ok := credentialFrom(name, ann, rec, host)
		if ok {
			out = append(out, c)
		}
	}
	hint := ""
	if o.Engine != nil {
		out = withDeclared(out, o.Engine.declared(t, host))
		hint = ", and no declaration in spec.pipelines.secrets lists the host"
	}
	if len(out) == 0 {
		return nil, replyErr(forgeapi.CodeNoMatchingCredential,
			"no usernamePassword or secretText tenant credential of tenant %q has a %s annotation that lists host %q%s",
			tenant, bundle.AllowedHostsAnnotation, host, hint)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		return out[i].SecretName < out[j].SecretName
	})
	return out, nil
}

// credentialFrom applies the kind, token, and host rules to one Secret.
func credentialFrom(name string, ann map[string]string, data map[string][]byte, host string) (Credential, bool) {
	id := ann[v1alpha1.CredentialIDAnnotation]
	if id == "" {
		return Credential{}, false
	}
	var key string
	switch ann[v1alpha1.CredentialKindAnnotation] {
	case v1alpha1.CredentialKindUsernamePassword:
		key = "password"
	case v1alpha1.CredentialKindSecretText:
		key = "secret"
	default:
		return Credential{}, false
	}
	tok := data[key]
	if len(tok) == 0 {
		return Credential{}, false
	}
	if err := bundle.CheckHostAllowed(ann, host); err != nil {
		return Credential{}, false
	}
	return Credential{ID: id, SecretName: name, User: string(data["username"]), Token: forge.NewToken(tok)}, true
}
