package controller

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// tenantDoorTimeout bounds one tenants.door read. It stays below the BFF's
// configGetTimeout, so the operator answers before the BFF gives up.
const tenantDoorTimeout = 2 * time.Second

// HandleTenantDoor handles operator.<cluster>.tenants.door. It compares the
// door token of a webhook URL with the token of the Tenant that this cluster
// holds. The webhook secret leaves this cluster only after the token matches.
// An unknown Tenant, a Tenant with no door token, and a wrong token all
// answer the same reply.
func (c *ConfigCRUD) HandleTenantDoor(data []byte) []byte {
	var req bus.TenantDoorRequest
	if err := json.Unmarshal(data, &req); err != nil || req.Tenant == "" {
		return c.configReply(bus.TenantDoorResponse{Code: bus.CodeInvalid, Error: "invalid request"})
	}
	refused := bus.TenantDoorResponse{Code: bus.CodeNotFound, Error: "no tenant holds this door token"}

	ctx, cancel := context.WithTimeout(context.Background(), tenantDoorTimeout)
	defer cancel()
	tm, err := crdstore.Get[v1alpha1.Tenant](ctx, c.Store, req.Tenant, "")
	if err != nil {
		if apierrors.IsNotFound(err) {
			return c.configReply(refused)
		}
		c.Logger.Error("tenants.door read tenant", "tenant", req.Tenant, "error", err)
		return c.configReply(bus.TenantDoorResponse{Code: bus.CodeInternal, Error: "read tenant failed"})
	}
	if tm.Status.Pipelines == nil || !doorTokenMatches(req.Token, tm.Status.Pipelines.WebhookToken) {
		return c.configReply(refused)
	}

	resp := bus.TenantDoorResponse{WebhookSecret: tm.Status.Pipelines.WebhookSecret}
	if p := tm.Status.Placement; p != nil {
		resp.CellNamespace, resp.Cell = p.CellNamespace, p.Cell
	}
	if p := tm.Spec.Pipelines; p != nil && p.Triggers != nil {
		resp.CommentPattern, resp.ChecksRerun = p.Triggers.CommentPattern, p.Triggers.ChecksRerun
	}
	return c.configReply(resp)
}

// doorTokenMatches compares two door tokens in constant time. It hashes both
// first, so the compare time does not show the length. An empty stored token
// never matches.
func doorTokenMatches(got, stored string) bool {
	if stored == "" {
		return false
	}
	g, s := sha256.Sum256([]byte(got)), sha256.Sum256([]byte(stored))
	return subtle.ConstantTimeCompare(g[:], s[:]) == 1
}
