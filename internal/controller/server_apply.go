package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"sync"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/client-go/applyconfigurations"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
)

// The operator writes the Service and the Ingress of a controller with a
// server-side apply. The API server then records each field that the operator
// wrote, so a value that leaves the spec leaves the object, and a value of
// another client stays.

var (
	serviceGVK = corev1.SchemeGroupVersion.WithKind("Service")
	ingressGVK = networkingv1.SchemeGroupVersion.WithKind("Ingress")
)

// preApplyManager is the manager that the API server names for the fields of
// an object without managed fields, on its first apply.
const preApplyManager = "before-first-apply"

// applyTypes holds the field schema of each built-in kind. The parse of the
// schema takes some milliseconds, so it runs one time.
var applyTypes = sync.OnceValue(func() managedfields.TypeConverter {
	return applyconfigurations.NewTypeConverter(scheme.Scheme)
})

// applyObject is a typed object that the operator applies.
type applyObject interface {
	metav1.Object
	runtime.Object
}

// applyClient is the part of a typed client that an apply needs.
type applyClient[T applyObject] interface {
	Get(ctx context.Context, name string, opts metav1.GetOptions) (T, error)
	Patch(ctx context.Context, name string, pt types.PatchType, data []byte, opts metav1.PatchOptions, subresources ...string) (T, error)
}

// refusedUpdateError is an update of an existing object that the API server
// refuses because of its content. The live object stays as it was, and the
// same content fails again on each pass.
type refusedUpdateError struct{ err error }

func (e *refusedUpdateError) Error() string { return e.err.Error() }
func (e *refusedUpdateError) Unwrap() error { return e.err }

// noDefaults adds no API-server default to the result of a local merge.
type noDefaults struct{}

func (noDefaults) Default(runtime.Object) {}

// applyConfiguration returns the body of a server-side apply of obj.
func applyConfiguration(obj applyObject, gvk schema.GroupVersionKind) (*unstructured.Unstructured, error) {
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, fmt.Errorf("encode %s %s: %w", gvk.Kind, obj.GetName(), err)
	}
	delete(content, "status")
	unstructured.RemoveNestedField(content, "metadata", "creationTimestamp")
	// The API server removes a map together with the last value that the operator
	// owns in it, also when the map holds a value that no manager owns. An apply
	// that always names the map keeps such a value.
	for _, field := range []string{"annotations", "labels"} {
		if m, _, _ := unstructured.NestedMap(content, "metadata", field); len(m) == 0 {
			if err := unstructured.SetNestedMap(content, map[string]any{}, "metadata", field); err != nil {
				return nil, fmt.Errorf("encode %s %s: %w", gvk.Kind, obj.GetName(), err)
			}
		}
	}
	u := &unstructured.Unstructured{Object: content}
	u.SetGroupVersionKind(gvk)
	return u, nil
}

// nextApply returns the object that a server-side apply of desired makes from
// live. It runs the merge code of the API server on the managed fields of live.
// write is false when the apply changes no field and no field ownership. A
// converged object must give false, because each pass of each controller asks.
func nextApply[T applyObject](live, desired T, gvk schema.GroupVersionKind) (next T, write bool, err error) {
	config, err := applyConfiguration(desired, gvk)
	if err != nil {
		return next, false, err
	}
	fields, err := managedfields.NewDefaultFieldManager(applyTypes(), scheme.Scheme, noDefaults{}, scheme.Scheme, gvk, gvk.GroupVersion(), "", nil)
	if err != nil {
		return next, false, err
	}
	before := live.DeepCopyObject().(T)
	before.GetObjectKind().SetGroupVersionKind(gvk)
	merged, err := fields.Apply(before, config, operatorUserAgent, true)
	if err != nil {
		return next, false, err
	}
	next = merged.(T)
	next.GetObjectKind().SetGroupVersionKind(gvk)

	wasOwned, stale := operatorFields(before)
	owned, _ := operatorFields(next)
	entries := next.GetManagedFields()
	before.SetManagedFields(nil)
	next.SetManagedFields(nil)
	write = stale || !sameOwnership(wasOwned, owned) || !equality.Semantic.DeepEqual(before, next)
	next.SetManagedFields(entries)
	return next, write, nil
}

// operatorFields returns the tree of the fields that the operator owns through
// an apply, or nil when no apply wrote the object. stale reports an entry that
// staleEntry names.
func operatorFields(obj metav1.Object) (owned map[string]any, stale bool) {
	for _, e := range obj.GetManagedFields() {
		switch {
		case staleEntry(e):
			stale = true
		case e.Manager == operatorUserAgent && e.Operation == metav1.ManagedFieldsOperationApply && e.Subresource == "" && e.FieldsV1 != nil:
			// An entry that does not decode counts as no entry.
			_ = json.Unmarshal(e.FieldsV1.GetRawBytes(), &owned)
		}
	}
	return owned, stale
}

// sameOwnership compares two trees of operatorFields. The metadata compares
// exactly. An empty map and a map with one key differ there, and the operator
// removes a key later only when it owns the key.
func sameOwnership(was, now map[string]any) bool {
	return was != nil && equality.Semantic.DeepEqual(was["f:metadata"], now["f:metadata"]) && sameFields(was, now)
}

// sameFields compares two trees of owned fields. A leaf equals each subtree: a
// field can be one value in the schema of this binary and a group of fields in
// the schema of the API server, and each side records its own depth.
func sameFields(a, b map[string]any) bool {
	if len(a) == 0 || len(b) == 0 {
		return true
	}
	return maps.EqualFunc(a, b, func(x, y any) bool {
		xm, _ := x.(map[string]any)
		ym, _ := y.(map[string]any)
		return sameFields(xm, ym)
	})
}

// staleEntry reports an ownership entry that keeps a removed field on the
// object. An operator that wrote with create and update left such an entry, and
// the API server makes one on the first apply to an object without managed fields.
func staleEntry(e metav1.ManagedFieldsEntry) bool {
	return e.Operation == metav1.ManagedFieldsOperationUpdate && e.Subresource == "" &&
		(e.Manager == operatorUserAgent || e.Manager == preApplyManager)
}

// applyLive converges one object to desired. next says what the apply makes
// from the live object. The function sends no write for a converged object.
func applyLive[T applyObject](ctx context.Context, client applyClient[T], desired T, gvk schema.GroupVersionKind, next func(live, desired T) (T, bool, error)) error {
	live, err := client.Get(ctx, desired.GetName(), metav1.GetOptions{})
	exists := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("get live %s: %w", gvk.Kind, err)
	}
	if exists {
		_, write, err := next(live, desired)
		if err != nil {
			return &refusedUpdateError{err}
		}
		if !write {
			return nil
		}
	}
	config, err := applyConfiguration(desired, gvk)
	if err != nil {
		return err
	}
	body, err := json.Marshal(config)
	if err != nil {
		return fmt.Errorf("encode %s: %w", gvk.Kind, err)
	}
	applied, err := client.Patch(ctx, desired.GetName(), types.ApplyPatchType, body,
		metav1.PatchOptions{FieldManager: operatorUserAgent, Force: ptr.To(true)})
	if err != nil {
		if exists && (apierrors.IsInvalid(err) || apierrors.IsForbidden(err) || apierrors.IsBadRequest(err)) {
			return &refusedUpdateError{err}
		}
		return fmt.Errorf("apply %s: %w", gvk.Kind, err)
	}
	return dropStaleEntries(ctx, client, applied)
}

// dropStaleEntries removes the ownership entries that staleEntry names. It runs
// after the apply: the API server gives an object without entries a new entry
// that owns each field. The values of the removed entries stay on the object.
func dropStaleEntries[T applyObject](ctx context.Context, client applyClient[T], obj T) error {
	kept := make([]metav1.ManagedFieldsEntry, 0, len(obj.GetManagedFields()))
	for _, e := range obj.GetManagedFields() {
		if !staleEntry(e) {
			kept = append(kept, e)
		}
	}
	if len(kept) == len(obj.GetManagedFields()) {
		return nil
	}
	patch, err := json.Marshal([]map[string]any{
		{"op": "replace", "path": "/metadata/managedFields", "value": kept},
		{"op": "replace", "path": "/metadata/resourceVersion", "value": obj.GetResourceVersion()},
	})
	if err != nil {
		return fmt.Errorf("encode field ownership: %w", err)
	}
	_, err = client.Patch(ctx, obj.GetName(), types.JSONPatchType, patch, metav1.PatchOptions{FieldManager: operatorUserAgent})
	if apierrors.IsConflict(err) {
		// Another client wrote the object. The next pass finds the entry again.
		return nil
	}
	if err != nil {
		return fmt.Errorf("drop old field ownership: %w", err)
	}
	return nil
}

// nextService returns the Service that the next write makes from live, and
// reports whether the operator sends that write. The write path and the overlay
// preview both use it.
func nextService(live, desired *corev1.Service) (*corev1.Service, bool, error) {
	next, write, err := nextApply(live, desired, serviceGVK)
	if err == nil && write {
		settleService(&next.Spec, &live.Spec)
	}
	return next, write, err
}

// nextIngress is nextService for the Ingress. The API server fills no field of
// an Ingress.
func nextIngress(live, desired *networkingv1.Ingress) (*networkingv1.Ingress, bool, error) {
	return nextApply(live, desired, ingressGVK)
}

// settleService applies the rules of the API server that are not part of the
// merge. The API server keeps the values that it allocated for live, drops the
// fields that the type of the Service does not have, and fills each absent field
// that has a default. A value that it allocates for the first time stays absent.
func settleService(spec, live *corev1.ServiceSpec) {
	setDefault(&spec.Type, corev1.ServiceTypeClusterIP)
	balancer := spec.Type == corev1.ServiceTypeLoadBalancer
	external := balancer || spec.Type == corev1.ServiceTypeNodePort

	if spec.Type == corev1.ServiceTypeExternalName {
		spec.ClusterIP, spec.ClusterIPs, spec.IPFamilies, spec.IPFamilyPolicy = "", nil, nil, nil
		spec.InternalTrafficPolicy = nil
	} else {
		setDefault(&spec.ClusterIP, live.ClusterIP)
		setDefault(&spec.IPFamilyPolicy, live.IPFamilyPolicy)
		if len(spec.ClusterIPs) == 0 {
			spec.ClusterIPs = live.ClusterIPs
		}
		if len(spec.IPFamilies) == 0 {
			spec.IPFamilies = live.IPFamilies
		}
		setDefault(&spec.InternalTrafficPolicy, ptr.To(corev1.ServiceInternalTrafficPolicyCluster))
	}

	if external {
		setDefault(&spec.ExternalTrafficPolicy, corev1.ServiceExternalTrafficPolicyCluster)
	} else {
		spec.ExternalTrafficPolicy = ""
	}
	if balancer {
		setDefault(&spec.AllocateLoadBalancerNodePorts, ptr.To(true))
	} else {
		spec.AllocateLoadBalancerNodePorts = nil
		spec.LoadBalancerClass = nil
	}
	if balancer && spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyLocal {
		setDefault(&spec.HealthCheckNodePort, live.HealthCheckNodePort)
	} else {
		spec.HealthCheckNodePort = 0
	}

	nodePorts := map[string]int32{}
	if !balancer || *spec.AllocateLoadBalancerNodePorts {
		for _, p := range live.Ports {
			nodePorts[p.Name] = p.NodePort
		}
	}
	for i := range spec.Ports {
		p := &spec.Ports[i]
		setDefault(&p.Protocol, corev1.ProtocolTCP)
		if external {
			setDefault(&p.NodePort, nodePorts[p.Name])
		} else {
			p.NodePort = 0
		}
	}

	setDefault(&spec.SessionAffinity, corev1.ServiceAffinityNone)
	if spec.SessionAffinity == corev1.ServiceAffinityNone {
		spec.SessionAffinityConfig = nil
	} else {
		setDefault(&spec.SessionAffinityConfig, &corev1.SessionAffinityConfig{
			ClientIP: &corev1.ClientIPConfig{TimeoutSeconds: ptr.To(corev1.DefaultClientIPServiceAffinitySeconds)},
		})
	}
}

func setDefault[T comparable](field *T, value T) {
	var zero T
	if *field == zero {
		*field = value
	}
}
