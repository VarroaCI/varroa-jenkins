package api

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// TenantDoor sends the door token of a webhook URL to the member operator of
// cluster. The member compares the token and answers the webhook secret only
// on a match. The local cluster refuses here, because the caller reads its own
// Tenants on its own store.
func (f *busConfigBrood) TenantDoor(ctx context.Context, cluster, tenant, token string) (bus.TenantDoorResponse, error) {
	if f.isLocal(cluster) {
		return bus.TenantDoorResponse{}, &BroodError{Code: bus.CodeInternal, Msg: "the local cluster's tenant door is read on the local store"}
	}
	respData, err := f.readTo(ctx, bus.OperatorTenantsSubject(cluster, "door"), bus.TenantDoorRequest{Tenant: tenant, Token: token}, configGetTimeout)
	if err != nil {
		return bus.TenantDoorResponse{}, err
	}
	var resp bus.TenantDoorResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return bus.TenantDoorResponse{}, fmt.Errorf("tenant door decode: %w", err)
	}
	if resp.Code != "" {
		return bus.TenantDoorResponse{}, f.codeToErr(resp.Code, resp.Error)
	}
	return resp, nil
}
