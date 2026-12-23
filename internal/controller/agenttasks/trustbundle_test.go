package agenttasks

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestApplyTrustBundle(t *testing.T) {
	ctx := context.Background()
	client := fake.NewClientset()
	for _, tc := range []struct {
		name, pem string
		wrote     bool
	}{
		{"create", "first", true},
		{"same text", "first", false},
		{"other text", "second", true},
	} {
		wrote, err := ApplyTrustBundle(ctx, client, []byte(tc.pem))
		if err != nil || wrote != tc.wrote {
			t.Fatalf("%s: ApplyTrustBundle = %v, %v", tc.name, wrote, err)
		}
		got, err := client.CertificatesV1beta1().ClusterTrustBundles().Get(ctx, "atenet-token-exchange-ca", metav1.GetOptions{})
		if err != nil || got.Spec.TrustBundle != tc.pem || got.Spec.SignerName != "" {
			t.Errorf("%s: bundle = %+v, %v", tc.name, got, err)
		}
	}
}
