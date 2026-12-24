package v1alpha1

import "net/url"

// CatalogWebhookSecretName returns the name of the Secret that holds the door
// token and the signing secret of a CatalogSource.
func CatalogWebhookSecretName(source string) string {
	return source + "-catalog-webhook"
}

// The keys and the owner label of the webhook Secret.
const (
	CatalogWebhookTokenKey  = "token"
	CatalogWebhookSecretKey = "secret"
	CatalogWebhookUIDLabel  = "varroa.dev/catalog-source-uid"
)

// CatalogWebhookEnabled reports whether the webhook switch of src is on.
func CatalogWebhookEnabled(src *CatalogSource) bool {
	return src != nil && src.Spec.Webhook != nil && src.Spec.Webhook.Enabled
}

// CatalogWebhookPath returns the host-root path of the webhook endpoint of a
// CatalogSource. It returns "" when any argument is empty.
//
// This is the single place that builds this path.
func CatalogWebhookPath(token, cluster, namespace, name string) string {
	if token == "" || cluster == "" || namespace == "" || name == "" {
		return ""
	}
	return "/hibernation/" + url.PathEscape(token) + "/clusters/" + url.PathEscape(cluster) +
		"/ns/" + url.PathEscape(namespace) + "/catalogsources/" + url.PathEscape(name)
}
