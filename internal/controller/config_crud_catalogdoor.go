package controller

import (
	"context"
	"encoding/json"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// catalogDoorTimeout bounds one catalog.sourcedoor read. It stays below the
// BFF's configGetTimeout, so the operator answers before the BFF gives up.
const catalogDoorTimeout = 2 * time.Second

// HandleCatalogDoor handles operator.<cluster>.catalog.sourcedoor.
func (c *ConfigCRUD) HandleCatalogDoor(data []byte) []byte {
	var req bus.CatalogDoorRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return c.configReply(bus.CatalogDoorResponse{Code: bus.CodeInvalid, Error: "invalid request"})
	}
	refused := bus.CatalogDoorResponse{Code: bus.CodeNotFound, Error: "no catalog source holds this door token"}
	if len(validation.IsDNS1123Label(req.Namespace)) > 0 || len(validation.IsDNS1123Subdomain(req.Name)) > 0 {
		return c.configReply(refused)
	}
	ctx, cancel := context.WithTimeout(context.Background(), catalogDoorTimeout)
	defer cancel()

	labels, sec, _, secErr := c.Client.ReadSecretMeta(ctx, v1alpha1.CatalogWebhookSecretName(req.Name), req.Namespace)
	src, srcErr := crdstore.Get[v1alpha1.CatalogSource](ctx, c.Store, req.Name, req.Namespace)
	if apierrors.IsForbidden(secErr) || apierrors.IsForbidden(srcErr) {
		return c.configReply(refused)
	}
	if secErr != nil {
		c.Logger.Error("catalog.sourcedoor read secret", "namespace", req.Namespace, "name", req.Name, "error", secErr)
		return c.configReply(bus.CatalogDoorResponse{Code: bus.CodeInternal, Error: "read secret failed"})
	}
	if srcErr != nil && !apierrors.IsNotFound(srcErr) {
		c.Logger.Error("catalog.sourcedoor read source", "namespace", req.Namespace, "name", req.Name, "error", srcErr)
		return c.configReply(bus.CatalogDoorResponse{Code: bus.CodeInternal, Error: "read catalog source failed"})
	}
	match := doorTokenMatches(req.Token, string(sec[v1alpha1.CatalogWebhookTokenKey]))
	if srcErr != nil || !v1alpha1.CatalogWebhookEnabled(src) || !ownsWebhookSecret(labels, src) ||
		len(sec[v1alpha1.CatalogWebhookSecretKey]) == 0 || !match {
		return c.configReply(refused)
	}
	return c.configReply(bus.CatalogDoorResponse{
		Secret: string(sec[v1alpha1.CatalogWebhookSecretKey]), RepoURL: src.Spec.RepoURL, Revision: src.Spec.Revision,
	})
}
