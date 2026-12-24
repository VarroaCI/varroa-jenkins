package controller

import (
	"encoding/json"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// askCatalogWebhook sends one sourcewebhook request and returns the raw reply
// and its decoded form.
func askCatalogWebhook(t *testing.T, cc *ConfigCRUD, ns, name string) ([]byte, bus.CatalogWebhookResponse) {
	t.Helper()
	req, err := json.Marshal(bus.CatalogWebhookRequest{Namespace: ns, Name: name})
	if err != nil {
		t.Fatal(err)
	}
	raw := cc.HandleCatalogWebhook(req)
	var resp bus.CatalogWebhookResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("reply is not JSON: %v", err)
	}
	return raw, resp
}

// TestHandleCatalogWebhook pins the answer of each state of a source. No reply
// holds the signing secret.
func TestHandleCatalogWebhook(t *testing.T) {
	key := doorTestNS + "/" + doorTestSecret
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, doorTestSecret, nil)
	cases := []struct {
		name       string
		source     string
		mutate     func(fc *fakeConfigCRUDClient, src *v1alpha1.CatalogSource)
		wantCode   string
		wantEnable bool
		wantReady  bool
		wantToken  string
	}{
		{name: "webhook off", source: doorTestSource,
			mutate: func(_ *fakeConfigCRUDClient, src *v1alpha1.CatalogSource) { src.Spec.Webhook.Enabled = false }},
		{name: "no secret", source: doorTestSource, wantEnable: true,
			mutate: func(fc *fakeConfigCRUDClient, _ *v1alpha1.CatalogSource) { delete(fc.secrets, key) }},
		{name: "own secret", source: doorTestSource, wantEnable: true, wantReady: true, wantToken: doorTestToken},
		{name: "secret without the owner label", source: doorTestSource, wantEnable: true,
			mutate: func(fc *fakeConfigCRUDClient, _ *v1alpha1.CatalogSource) { fc.secretLabels = nil }},
		{name: "forbidden secret read", source: doorTestSource, wantEnable: true,
			mutate: func(fc *fakeConfigCRUDClient, _ *v1alpha1.CatalogSource) { fc.secretMetaErr = forbidden }},
		{name: "unknown source", source: "absent", wantCode: bus.CodeNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cc, _, _ := catalogDoorCRUD(t, tc.mutate)
			raw, resp := askCatalogWebhook(t, cc, doorTestNS, tc.source)
			if resp.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q", resp.Code, tc.wantCode)
			}
			if resp.Enabled != tc.wantEnable || resp.Ready != tc.wantReady {
				t.Errorf("enabled=%t ready=%t, want enabled=%t ready=%t",
					resp.Enabled, resp.Ready, tc.wantEnable, tc.wantReady)
			}
			if resp.Token != tc.wantToken {
				t.Errorf("token differs from the expected state")
			}
			if tc.wantEnable && resp.SecretName != doorTestSecret {
				t.Errorf("secret name = %q, want %q", resp.SecretName, doorTestSecret)
			}
			if strings.Contains(string(raw), doorTestSigning) {
				t.Errorf("reply holds the signing secret")
			}
		})
	}
}
