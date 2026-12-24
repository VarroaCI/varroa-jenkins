package v1alpha1

import (
	"strings"
	"testing"
)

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

// TestCatalogWebhookPath checks the full path, the empty-argument refusal, and
// the escape of a slash in a part.
func TestCatalogWebhookPath(t *testing.T) {
	if got, want := CatalogWebhookPath("tok", "core", "tenant-a", "src"),
		"/hibernation/tok/clusters/core/ns/tenant-a/catalogsources/src"; got != want {
		t.Errorf("path = %q, want %q", got, want)
	}
	for _, args := range [][4]string{{"", "core", "tenant-a", "src"}, {"tok", "", "tenant-a", "src"}, {"tok", "core", "", "src"}, {"tok", "core", "tenant-a", ""}} {
		if got := CatalogWebhookPath(args[0], args[1], args[2], args[3]); got != "" {
			t.Errorf("path(%q) = %q, want empty", args, got)
		}
	}
	if got := CatalogWebhookPath("a/b", "core", "tenant-a", "src"); !strings.Contains(got, "/hibernation/a%2Fb/") {
		t.Errorf("path = %q, want the slash escaped", got)
	}
}
