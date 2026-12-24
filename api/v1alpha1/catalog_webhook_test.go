package v1alpha1

import "testing"

// TestCatalogSourceDeepCopyCopiesWebhook checks that the copy of the webhook
// switch does not share memory with the original.
func TestCatalogSourceDeepCopyCopiesWebhook(t *testing.T) {
	orig := &CatalogSource{Spec: CatalogSourceSpec{
		RepoURL: "https://example.com/catalog.git",
		Webhook: &CatalogSourceWebhookSpec{Enabled: true},
	}}
	cp := orig.DeepCopy()
	if cp.Spec.Webhook == nil || !cp.Spec.Webhook.Enabled {
		t.Fatalf("copy lost the webhook switch: %+v", cp.Spec.Webhook)
	}
	cp.Spec.Webhook.Enabled = false
	if !orig.Spec.Webhook.Enabled {
		t.Fatal("changing the copy changed the original")
	}
}
