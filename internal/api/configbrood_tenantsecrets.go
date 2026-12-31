package api

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// tenantSecretsTimeout bounds the whole ask to a member, the probe included.
const tenantSecretsTimeout = 2 * time.Second

// TenantSecrets asks the operator of a member cluster for the engine state and the
// declarations of tenant. A member that does not answer gives the state no_answer
// with a nil error, so a page shows the last uses without it. The local cluster
// refuses here, because the caller reads its own objects.
func (f *busConfigBrood) TenantSecrets(ctx context.Context, cluster, tenant string) (bus.TenantSecretsResponse, error) {
	if f.isLocal(cluster) {
		return bus.TenantSecretsResponse{}, &BroodError{Code: bus.CodeInternal, Msg: "the local cluster's tenant secrets are read on the local store"}
	}
	bounded, cancel := context.WithTimeout(ctx, tenantSecretsTimeout)
	defer cancel()
	data, err := f.readTo(bounded, bus.OperatorTenantsSubject(cluster, "secrets"), bus.TenantSecretsRequest{Tenant: tenant}, tenantSecretsTimeout)
	if err != nil {
		if ctx.Err() != nil {
			return bus.TenantSecretsResponse{}, ctx.Err()
		}
		if bus.IsNoResponder(err) && f.operatorAnswers(bounded, cluster) {
			return bus.TenantSecretsResponse{Engine: bus.TenantEngineOff}, nil
		}
		f.logger.Warn("a member cluster does not answer tenants.secrets", "cluster", cluster, "tenant", tenant, "error", err)
		return bus.TenantSecretsResponse{Engine: bus.TenantEngineNoAnswer}, nil
	}
	var resp bus.TenantSecretsResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return bus.TenantSecretsResponse{}, fmt.Errorf("tenant secrets decode: %w", err)
	}
	if resp.Code == bus.CodeNotFound {
		return bus.TenantSecretsResponse{}, f.codeToErr(resp.Code, resp.Error)
	}
	if resp.Code != "" {
		f.logger.Warn("a member cluster failed tenants.secrets", "cluster", cluster, "tenant", tenant, "code", resp.Code)
		return bus.TenantSecretsResponse{Engine: bus.TenantEngineNoAnswer}, nil
	}
	return resp, nil
}

// operatorAnswers reports whether the operator of cluster serves requests. An
// operator with the secrets engine off has no tenants.secrets responder, and
// neither has an operator that is down. Every leader serves tenants.door, and it
// refuses an empty request before any read.
func (f *busConfigBrood) operatorAnswers(ctx context.Context, cluster string) bool {
	_, err := f.readTo(ctx, bus.OperatorTenantsSubject(cluster, "door"), bus.TenantDoorRequest{}, tenantSecretsTimeout)
	return err == nil
}
