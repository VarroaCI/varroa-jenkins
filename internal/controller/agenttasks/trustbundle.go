package agenttasks

import (
	"context"
	"fmt"

	certificatesv1beta1 "k8s.io/api/certificates/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// TrustBundleName is the ClusterTrustBundle that the egress gateway of Agent
// Substrate reads for its token endpoint. Agent Substrate fixes the name.
const TrustBundleName = "atenet-token-exchange-ca"

// ApplyTrustBundle makes the trust bundle hold the CA certificate caPEM. It
// writes only when the bundle is absent or holds other text. The bool is true
// after a write. The gateway reads the bundle at its start.
func ApplyTrustBundle(ctx context.Context, client kubernetes.Interface, caPEM []byte) (bool, error) {
	bundles := client.CertificatesV1beta1().ClusterTrustBundles()
	got, err := bundles.Get(ctx, TrustBundleName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = bundles.Create(ctx, &certificatesv1beta1.ClusterTrustBundle{
			ObjectMeta: metav1.ObjectMeta{Name: TrustBundleName},
			Spec:       certificatesv1beta1.ClusterTrustBundleSpec{TrustBundle: string(caPEM)},
		}, metav1.CreateOptions{})
		if err != nil {
			return false, fmt.Errorf("create the ClusterTrustBundle %s: %w", TrustBundleName, err)
		}
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the ClusterTrustBundle %s: %w", TrustBundleName, err)
	}
	if got.Spec.TrustBundle == string(caPEM) {
		return false, nil
	}
	got.Spec.TrustBundle = string(caPEM)
	if _, err := bundles.Update(ctx, got, metav1.UpdateOptions{}); err != nil {
		return false, fmt.Errorf("update the ClusterTrustBundle %s: %w", TrustBundleName, err)
	}
	return true, nil
}
