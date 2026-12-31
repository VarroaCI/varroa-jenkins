package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/providers"
)

// tenantSecretsTimeout bounds one tenants.secrets read. It stays below the 2
// seconds that the BFF waits, so the operator answers before the BFF gives up.
const tenantSecretsTimeout = 1500 * time.Millisecond

// defaultSecretsEngineName is the CRD default of a reference with no engine name.
const defaultSecretsEngineName = "main"

// HandleTenantSecrets handles operator.<cluster>.tenants.secrets. It answers the
// engine state and the declarations of a Tenant of this cluster, with no
// reference.
func (c *ConfigCRUD) HandleTenantSecrets(data []byte) []byte {
	var req bus.TenantSecretsRequest
	if err := json.Unmarshal(data, &req); err != nil || req.Tenant == "" {
		return c.configReply(bus.TenantSecretsResponse{Code: bus.CodeInvalid, Error: "invalid request"})
	}
	ctx, cancel := context.WithTimeout(context.Background(), tenantSecretsTimeout)
	defer cancel()
	tenant, err := crdstore.Get[v1alpha1.Tenant](ctx, c.Store, req.Tenant, "")
	if apierrors.IsNotFound(err) || (err == nil && tenant.Spec.Pipelines == nil) {
		return c.configReply(bus.TenantSecretsResponse{Code: bus.CodeNotFound, Error: "tenant not found"})
	}
	if err != nil {
		c.Logger.Error("tenants.secrets read tenant", "tenant", req.Tenant, "error", err)
		return c.configReply(bus.TenantSecretsResponse{Code: bus.CodeInternal, Error: "read tenant failed"})
	}
	engines, err := crdstore.List[v1alpha1.SecretsEngine](ctx, c.Store, "", "")
	if err != nil {
		c.Logger.Error("tenants.secrets list engines", "tenant", req.Tenant, "error", err)
		return c.configReply(bus.TenantSecretsResponse{Code: bus.CodeInternal, Error: "read the secrets engine failed"})
	}
	return c.configReply(TenantSecretsView(engines, tenant))
}

// TenantSecretsView returns the engine state of a cluster and the declarations of
// one of its Tenants. engines holds the SecretsEngine objects of that cluster. It
// makes no call to the engine. The operator answers a member read with it, and the
// BFF answers a read of its own cluster with it.
func TenantSecretsView(engines []*v1alpha1.SecretsEngine, tenant *v1alpha1.Tenant) bus.TenantSecretsResponse {
	engine := v1alpha1.OldestSecretsEngine(engines)
	out := bus.TenantSecretsResponse{Engine: tenantEngineState(engine)}
	var provider secrets.Provider
	if engine != nil {
		if p, err := providers.Open(engine.Spec); err == nil {
			provider = p
		} else if out.Engine == bus.TenantEngineReady {
			// The conditions are older than the spec, so no reference has a validation.
			out.Engine = bus.TenantEngineNotReady
		}
	}
	if tenant.Spec.Pipelines == nil || tenant.Spec.Pipelines.Secrets == nil {
		return out
	}
	for _, d := range tenant.Spec.Pipelines.Secrets.Credentials {
		out.Declarations = append(out.Declarations, bus.TenantDeclaration{
			ID: d.ID, Kind: d.Kind, Use: cmp.Or(d.Use, v1alpha1.EngineCredentialUsePipeline),
			ReferenceValid: provider != nil && cmp.Or(d.From.Engine, defaultSecretsEngineName) == engine.Name &&
				provider.Validate(d.From.Role, d.From.Path) == nil,
		})
	}
	return out
}

// tenantEngineState returns the state of engine. The first match wins: the reason
// EngineLocked, then both conditions True, then not ready. A missing object is the
// state off of a member cluster. The BFF answers not ready for its own cluster.
func tenantEngineState(engine *v1alpha1.SecretsEngine) string {
	if engine == nil {
		return bus.TenantEngineOff
	}
	conditions := engine.Status.Conditions
	ready := meta.FindStatusCondition(conditions, v1alpha1.SecretsEngineCondReady)
	switch {
	case ready != nil && ready.Reason == v1alpha1.SecretsEngineReasonEngineLocked:
		return bus.TenantEngineLocked
	case meta.IsStatusConditionTrue(conditions, v1alpha1.SecretsEngineCondReady) &&
		meta.IsStatusConditionTrue(conditions, v1alpha1.SecretsEngineCondIdentityReady):
		return bus.TenantEngineReady
	default:
		return bus.TenantEngineNotReady
	}
}
