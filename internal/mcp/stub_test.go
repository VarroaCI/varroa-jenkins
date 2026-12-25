package mcp

import (
	"context"
	"io"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller"
)

type stubClient struct{}

func (s *stubClient) CreateService(ctx context.Context, name, namespace string, port int32, overlayYAML string) error {
	return nil
}
func (s *stubClient) CreateServiceAccount(ctx context.Context, name, namespace string) error {
	return nil
}
func (s *stubClient) CreateAgentRBAC(ctx context.Context, name, namespace string) error { return nil }
func (s *stubClient) CreateOrUpdateContentReadGrant(ctx context.Context, g controller.ContentReadGrant) error {
	return nil
}
func (s *stubClient) CreateStatefulSet(ctx context.Context, spec controller.StatefulSetSpec, _ func(context.Context) error) error {
	return nil
}
func (s *stubClient) UpdateStatefulSetOIDCEnv(ctx context.Context, name, namespace string, authEnv controller.JenkinsAuthEnv) error {
	return nil
}
func (s *stubClient) EnsureStatefulSetPodLabel(ctx context.Context, namespace, stsName, key, value string) (bool, error) {
	return false, nil
}
func (s *stubClient) IsStatefulSetReady(ctx context.Context, name, namespace string) (bool, error) {
	return false, nil
}
func (s *stubClient) ScaleStatefulSetToZero(ctx context.Context, name, namespace string, fence func(context.Context) error) error {
	return nil
}
func (s *stubClient) StartStatefulSet(ctx context.Context, name, namespace string, fence func(context.Context) error) (bool, error) {
	return false, nil
}
func (s *stubClient) CreateSecret(ctx context.Context, name, namespace string, labels map[string]string, data map[string][]byte) error {
	return nil
}
func (s *stubClient) CreateSecretExclusive(ctx context.Context, name, namespace string, labels map[string]string, data map[string][]byte) error {
	return nil
}
func (s *stubClient) CreateOrUpdateSecret(ctx context.Context, name, namespace string, data map[string][]byte) error {
	return nil
}
func (s *stubClient) PatchSecretData(ctx context.Context, name, namespace string, data map[string][]byte) error {
	return nil
}
func (s *stubClient) GetSecret(ctx context.Context, name, namespace string) (map[string][]byte, error) {
	return nil, nil
}
func (s *stubClient) GetSecretAnnotations(ctx context.Context, name, namespace string) (map[string]string, error) {
	return nil, nil
}
func (s *stubClient) ListSecrets(ctx context.Context, namespace, labelSelector string) ([]map[string][]byte, error) {
	return nil, nil
}
func (s *stubClient) CopyImagePullSecret(ctx context.Context, srcNamespace, dstNamespace, name string) error {
	return nil
}
func (s *stubClient) CreateIngress(ctx context.Context, name, namespace, host, pathPrefix, tlsSecret, ingressClass string, annotations map[string]string, overlayYAML string) error {
	return nil
}
func (s *stubClient) CreateOrUpdateConfigMap(ctx context.Context, name, namespace string, data map[string]string, owners ...metav1.OwnerReference) error {
	return nil
}
func (s *stubClient) GetConfigMap(ctx context.Context, name, namespace string) (map[string]string, error) {
	return nil, nil
}
func (s *stubClient) RemoveConfigMapLabel(ctx context.Context, name, namespace, labelKey string) error {
	return nil
}
func (s *stubClient) UpdateConfigMapData(ctx context.Context, name, namespace string, data map[string]string) error {
	return nil
}
func (s *stubClient) DeleteResource(ctx context.Context, kind, name, namespace string) error {
	return nil
}
func (s *stubClient) DeleteSecret(ctx context.Context, name, namespace string) error { return nil }
func (s *stubClient) DeleteCellNetworkPolicy(ctx context.Context, name, namespace string) error {
	return nil
}
func (s *stubClient) CreateCellNetworkPolicy(ctx context.Context, spec controller.CellPolicySpec) error {
	return nil
}
func (s *stubClient) ApplyControllerSpecSSA(_ context.Context, _, _ string, _ map[string]any, _ string, _ bool) (*v1alpha1.Controller, []bus.UnappliedRemoval, error) {
	return nil, nil, nil
}
func (s *stubClient) ApplyControllerSpecSSAIfExists(_ context.Context, _, _ string, _ map[string]any, _ string, _ bool) (*v1alpha1.Controller, []bus.UnappliedRemoval, error) {
	return nil, nil, nil
}
func (s *stubClient) SetHibernated(_ context.Context, _, _ string, _ bool) (bool, error) {
	return false, nil
}
func (s *stubClient) SetHibernatedAt(_ context.Context, _, _, rv string, _ bool) (string, error) {
	return rv, nil
}
func (s *stubClient) PatchControllerStatus(_ context.Context, _, _, rv string, _ *v1alpha1.ControllerStatus) (string, error) {
	return rv, nil
}
func (s *stubClient) PatchControllerCellStatus(ctx context.Context, name, namespace string, cell *v1alpha1.CellStatus) error {
	return nil
}
func (s *stubClient) ClearUserPassword(ctx context.Context, name, namespace string) error { return nil }
func (s *stubClient) StreamPodLogs(ctx context.Context, namespace, podName string, opts corev1.PodLogOptions) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}
func (s *stubClient) DeleteControllerPod(ctx context.Context, namespace, name string) error {
	return nil
}
func (s *stubClient) DeleteControllerPodUID(_ context.Context, _, _ string, _ types.UID, _ int64) (bool, error) {
	return false, nil
}
func (s *stubClient) ListResourceQuotas(ctx context.Context, namespace string) ([]corev1.ResourceQuota, error) {
	return nil, nil
}
func (s *stubClient) ListIngressHosts(ctx context.Context) (map[string][]string, error) {
	return nil, nil
}
func (s *stubClient) GetStatefulSetPluginsChecksum(_ context.Context, _, _ string) (string, error) {
	return "", nil
}
func (s *stubClient) GetStatefulSetRollout(_ context.Context, _, _ string) (controller.StatefulSetRollout, error) {
	return controller.StatefulSetRollout{}, nil
}
func (s *stubClient) GetStatefulSetImages(_ context.Context, _, _ string) (map[string]string, map[string]string, error) {
	return nil, nil, nil
}
func (s *stubClient) GetStatefulSetContainerEnv(_ context.Context, _, _, _ string) (map[string]string, bool, error) {
	return nil, false, nil
}
func (s *stubClient) GetStatefulSetContainerSpecs(_ context.Context, _, _ string) (string, string, *corev1.ResourceRequirements, *corev1.ResourceRequirements, string, map[string]string, bool, error) {
	return "", "", nil, nil, "", nil, false, nil
}
func (s *stubClient) ListPodPhases(_ context.Context, _ string) (map[types.UID]corev1.PodPhase, error) {
	return nil, nil
}

func (s *stubClient) GetControllerPod(_ context.Context, _, _ string) (*corev1.Pod, error) {
	return nil, nil
}

func (s *stubClient) GetNamespace(_ context.Context, name string) (*corev1.Namespace, error) {
	return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, name)
}

func (s *stubClient) GetLiveResource(_ context.Context, _ schema.GroupVersionResource, _, _ string) (*unstructured.Unstructured, error) {
	return nil, nil
}

func (s *stubClient) CreateOrUpdateConfigMapWithOwner(_ context.Context, _, _ string, _ map[string]string, _ metav1.OwnerReference) error {
	return nil
}

func (s *stubClient) CreateOrUpdateOwnedConfigMap(_ context.Context, _, _ string, _ map[string]string, _ map[string]string) error {
	return nil
}

func (s *stubClient) EnsureWakeEndpointSlice(_ context.Context, _, _ string, _ []string, _ int32) error {
	return nil
}

func (s *stubClient) DeleteWakeEndpointSlice(_ context.Context, _, _ string) error {
	return nil
}

func (s *stubClient) ListOperatorPodIPs(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}

func (s *stubClient) GetPVC(_ context.Context, _, _ string) (*corev1.PersistentVolumeClaim, error) {
	return nil, nil
}
