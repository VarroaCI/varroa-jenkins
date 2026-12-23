package agenttasks

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// TrustBundleName is the ClusterTrustBundle that the egress gateway of Agent
// Substrate reads for its token endpoint. Agent Substrate fixes the name.
const TrustBundleName = "atenet-token-exchange-ca"

// trustBundleVersions holds the API versions of ClusterTrustBundle, in the
// order of use. A cluster can serve only one of them.
var trustBundleVersions = []string{"v1", "v1beta1"}

// errVersionNotServed reports that the API server does not serve a version.
var errVersionNotServed = errors.New("the API server does not serve this version")

// ApplyTrustBundle makes the trust bundle hold the CA certificate caPEM. It
// writes only when the bundle is absent or holds other text. The bool is true
// after a write. The gateway reads the bundle at its start.
func ApplyTrustBundle(ctx context.Context, client dynamic.Interface, caPEM []byte) (bool, error) {
	for _, version := range trustBundleVersions {
		gvk := schema.GroupVersionKind{Group: "certificates.k8s.io", Version: version, Kind: "ClusterTrustBundle"}
		wrote, err := applyTrustBundle(ctx, client, gvk, string(caPEM))
		if errors.Is(err, errVersionNotServed) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("ClusterTrustBundle %s in %s: %w", TrustBundleName, gvk.GroupVersion(), err)
		}
		return wrote, nil
	}
	return false, fmt.Errorf("the API server serves no known version of ClusterTrustBundle in certificates.k8s.io: %v", trustBundleVersions)
}

func applyTrustBundle(ctx context.Context, client dynamic.Interface, gvk schema.GroupVersionKind, pem string) (bool, error) {
	bundles := client.Resource(gvk.GroupVersion().WithResource("clustertrustbundles"))
	got, err := bundles.Get(ctx, TrustBundleName, metav1.GetOptions{})
	switch {
	case objectNotFound(err):
		obj := &unstructured.Unstructured{Object: map[string]any{
			"metadata": map[string]any{"name": TrustBundleName},
			"spec":     map[string]any{"trustBundle": pem},
		}}
		obj.SetGroupVersionKind(gvk)
		if _, err := bundles.Create(ctx, obj, metav1.CreateOptions{}); err != nil {
			return false, fmt.Errorf("create: %w", err)
		}
		return true, nil
	case apierrors.IsNotFound(err):
		return false, errVersionNotServed
	case err != nil:
		return false, fmt.Errorf("read: %w", err)
	}
	if text, _, _ := unstructured.NestedString(got.Object, "spec", "trustBundle"); text == pem {
		return false, nil
	}
	if err := unstructured.SetNestedField(got.Object, pem, "spec", "trustBundle"); err != nil {
		return false, fmt.Errorf("set the text: %w", err)
	}
	if _, err := bundles.Update(ctx, got, metav1.UpdateOptions{}); err != nil {
		return false, fmt.Errorf("update: %w", err)
	}
	return true, nil
}

// objectNotFound reports whether the API server serves the resource and holds
// no trust bundle. A 404 for a version that is not served is also a NotFound
// error. It has no object name from the server, or client-go marks it as an
// unexpected response.
func objectNotFound(err error) bool {
	var status apierrors.APIStatus
	if !apierrors.IsNotFound(err) || !errors.As(err, &status) {
		return false
	}
	details := status.Status().Details
	return details != nil && details.Name == TrustBundleName &&
		!apierrors.HasStatusCause(err, metav1.CauseTypeUnexpectedServerResponse)
}
