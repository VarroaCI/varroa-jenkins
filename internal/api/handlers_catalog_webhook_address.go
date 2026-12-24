package api

import (
	"context"
	"strings"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// CatalogSourceWebhook is the address of the webhook of one CatalogSource. It
// names the Secret of the signing secret and never holds the value.
type CatalogSourceWebhook struct {
	Enabled    bool   `json:"enabled"`
	Ready      bool   `json:"ready"`
	Path       string `json:"path,omitempty"`
	URL        string `json:"url,omitempty"`
	SecretName string `json:"secretName,omitempty"`
	SecretKey  string `json:"secretKey,omitempty"`
}

// CatalogSourceWebhookAddress reads the webhook address of a source. The caller
// applies the gate catalogsources:update first, because the address holds the
// door token.
func CatalogSourceWebhookAddress(ctx context.Context, deps *Dependencies, cluster, ns, name string) (*CatalogSourceWebhook, error) {
	resp, err := deps.ConfigBrood.CatalogWebhook(ctx, cluster, ns, name)
	if err != nil {
		return nil, err
	}
	out := &CatalogSourceWebhook{Enabled: resp.Enabled, Ready: resp.Ready}
	if resp.Enabled {
		out.SecretName, out.SecretKey = resp.SecretName, v1alpha1.CatalogWebhookSecretKey
	}
	if resp.Ready {
		out.Path = v1alpha1.CatalogWebhookPath(resp.Token, cluster, ns, name)
		if deps.DashboardURL != "" {
			out.URL = strings.TrimRight(deps.DashboardURL, "/") + out.Path
		}
	}
	return out, nil
}
