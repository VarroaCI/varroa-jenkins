package controller

import (
	"context"
	"encoding/json"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// HandleCatalogWebhook handles operator.<cluster>.catalog.sourcewebhook.
func (c *ConfigCRUD) HandleCatalogWebhook(data []byte) []byte {
	var req bus.CatalogWebhookRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return c.configReply(bus.CatalogWebhookResponse{Code: bus.CodeInvalid, Error: "invalid request"})
	}
	ctx, cancel := context.WithTimeout(context.Background(), catalogDoorTimeout)
	defer cancel()
	src, err := crdstore.Get[v1alpha1.CatalogSource](ctx, c.Store, req.Name, req.Namespace)
	if apierrors.IsNotFound(err) {
		return c.configReply(bus.CatalogWebhookResponse{Code: bus.CodeNotFound, Error: "catalogsource not found"})
	}
	if err != nil {
		c.Logger.Error("catalog.sourcewebhook read source", "namespace", req.Namespace, "name", req.Name, "error", err)
		return c.configReply(bus.CatalogWebhookResponse{Code: bus.CodeInternal, Error: "read catalog source failed"})
	}
	if !v1alpha1.CatalogWebhookEnabled(src) {
		return c.configReply(bus.CatalogWebhookResponse{})
	}
	resp := bus.CatalogWebhookResponse{Enabled: true, SecretName: v1alpha1.CatalogWebhookSecretName(src.Name)}
	labels, sec, _, err := c.Client.ReadSecretMeta(ctx, resp.SecretName, src.Namespace)
	if err != nil && !apierrors.IsForbidden(err) {
		c.Logger.Error("catalog.sourcewebhook read secret", "namespace", req.Namespace, "name", req.Name, "error", err)
		return c.configReply(bus.CatalogWebhookResponse{Code: bus.CodeInternal, Error: "read secret failed"})
	}
	token := string(sec[v1alpha1.CatalogWebhookTokenKey])
	if ownsWebhookSecret(labels, src) && token != "" && len(sec[v1alpha1.CatalogWebhookSecretKey]) > 0 {
		resp.Ready, resp.Token = true, token
	}
	return c.configReply(resp)
}
