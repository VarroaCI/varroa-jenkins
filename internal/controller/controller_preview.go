package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// controllerPreviewTimeout bounds one controllers.preview request. The BFF
// waits broodPreviewTimeout (10 s), so the reply must come first.
const controllerPreviewTimeout = 8 * time.Second

// previewNewUID replaces the UID of a Controller that does not exist yet. The
// real object names end with the first eight characters of the UID.
const previewNewUID = "xxxxxxxx"

// previewUnreadable is the message of an object whose read fails. It holds no
// Kubernetes error text. The operator logs the cause.
const previewUnreadable = "The operator cannot read the live object. The operator log gives the cause."

var (
	statefulSetGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}
	serviceGVR     = schema.GroupVersionResource{Version: "v1", Resource: "services"}
	ingressGVR     = schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"}
)

// HandlePreview handles operator.<cluster>.controllers.preview. It builds the
// StatefulSet, the Service, and the Ingress that the operator writes for the
// draft, and compares each one with the live object or with the base build. It
// writes nothing. The request carries no caller: the bus ACL is the trust
// boundary, and the core BFF checks the caller before it sends. The request
// names the UID that the BFF authorized, so a Controller that appears later
// under the same name never shows its live objects.
func (r *Reconciler) HandlePreview(data []byte) []byte {
	var req bus.ControllersPreviewRequest
	var draft v1alpha1.ControllerSpec
	if err := json.Unmarshal(data, &req); err != nil {
		return r.previewReply(bus.ControllersPreviewResponse{Error: "invalid request", Code: bus.CodeInvalid})
	}
	if err := json.Unmarshal(req.Draft, &draft); err != nil {
		return r.previewReply(bus.ControllersPreviewResponse{Error: "invalid draft", Code: bus.CodeInvalid})
	}
	if req.Namespace == "" || req.Name == "" {
		return r.previewReply(bus.ControllersPreviewResponse{Error: "namespace and name are required", Code: bus.CodeInvalid})
	}
	ctx, cancel := context.WithTimeout(context.Background(), controllerPreviewTimeout)
	defer cancel()

	saved := &v1alpha1.Controller{ObjectMeta: metav1.ObjectMeta{
		Name: req.Name, Namespace: req.Namespace, UID: types.UID(previewNewUID),
	}}
	if req.UID != "" {
		cr, err := crdstore.Get[v1alpha1.Controller](ctx, r.store, req.Name, req.Namespace)
		if err != nil && !k8serrors.IsNotFound(err) {
			return r.previewReply(bus.ControllersPreviewResponse{Error: "read controller: " + err.Error(), Code: bus.CodeInternal})
		}
		if err != nil || string(cr.UID) != req.UID {
			return r.previewReply(bus.ControllersPreviewResponse{Error: "controller not found", Code: bus.CodeNotFound})
		}
		saved = cr
	}
	p, err := r.newOverlayPreview(ctx, saved, draft, req.UID != "", req.Baseline)
	if err != nil {
		return r.previewReply(bus.ControllersPreviewResponse{Error: err.Error(), Code: bus.CodeInternal})
	}
	return r.previewReply(bus.ControllersPreviewResponse{Resources: p.resources(ctx)})
}

func (r *Reconciler) previewReply(resp bus.ControllersPreviewResponse) []byte {
	data, err := json.Marshal(resp)
	if err != nil {
		r.Logger.Error("preview reply marshal failed", "error", err)
		data, _ = json.Marshal(bus.ControllersPreviewResponse{Error: "internal marshal error", Code: bus.CodeInternal})
	}
	return data
}

// overlayPreview holds the inputs of one preview. The three Controllers differ
// only in podOverrides, probes, and resourceOverlay: saved is the stored
// object, draft holds the values of the request, and base is draft without
// podOverrides and resourceOverlay.
type overlayPreview struct {
	r                  *Reconciler
	saved, draft, base *v1alpha1.Controller
	// exists is false for a Controller that is not created yet.
	exists   bool
	baseline string
	class    *v1alpha1.ControllerClass
	classErr string
	defaults *v1alpha1.ProvisioningDefaults
	profile  *v1alpha1.JenkinsVersionProfile
	uc       *v1alpha1.UpdateCenter
}

// newOverlayPreview reads the shared inputs of the builders. A failed read
// other than not-found fails the preview, because a build without that input
// shows changes that the operator never writes.
func (r *Reconciler) newOverlayPreview(ctx context.Context, saved *v1alpha1.Controller, draft v1alpha1.ControllerSpec, exists bool, baseline string) (*overlayPreview, error) {
	p := &overlayPreview{r: r, saved: saved, exists: exists, baseline: baseline}
	p.draft = saved.DeepCopy()
	p.draft.Spec.PodOverrides = draft.PodOverrides
	p.draft.Spec.ResourceOverlay = draft.ResourceOverlay
	if draft.Probes != nil {
		p.draft.Spec.Probes = draft.Probes
	}
	p.base = p.draft.DeepCopy()
	p.base.Spec.PodOverrides = nil
	p.base.Spec.ResourceOverlay = nil

	defaults, err := crdstore.Get[v1alpha1.ProvisioningDefaults](ctx, r.store, provisioningDefaultsName, "")
	if err != nil && !k8serrors.IsNotFound(err) {
		return nil, fmt.Errorf("read provisioning defaults: %w", err)
	}
	if err == nil {
		p.defaults = defaults
	}
	if name := saved.Spec.ClassName; name != "" {
		class, err := crdstore.Get[v1alpha1.ControllerClass](ctx, r.store, name, "")
		switch {
		case err == nil:
			p.class = class
		case k8serrors.IsNotFound(err):
			p.classErr = fmt.Sprintf("ControllerClass %q not found", name)
		default:
			return nil, fmt.Errorf("read controller class: %w", err)
		}
	}
	profiles, err := crdstore.List[v1alpha1.JenkinsVersionProfile](ctx, r.store, "", "")
	if err != nil {
		return nil, fmt.Errorf("list version profiles: %w", err)
	}
	p.profile, _ = ResolveProfile(saved.Spec.Version, profiles)
	if r.ucBaseURL != "" {
		uc, err := crdstore.Get[v1alpha1.UpdateCenter](ctx, r.store, "varroa-update-center", "")
		if err != nil && !k8serrors.IsNotFound(err) {
			return nil, fmt.Errorf("read update center: %w", err)
		}
		if err == nil {
			p.uc = uc
		}
	}
	return p, nil
}

func (p *overlayPreview) resources(ctx context.Context) map[string]bus.PreviewedResource {
	out := map[string]bus.PreviewedResource{
		bus.PreviewStatefulSet: p.statefulSet(ctx),
		bus.PreviewService:     p.service(ctx),
	}
	if ing, ok := p.ingress(ctx); ok {
		out[bus.PreviewIngress] = ing
	}
	return out
}

// live reads the live object, unless the request asks for the base baseline or
// the Controller does not exist. A nil object with the state base means that
// there is nothing to compare with.
func (p *overlayPreview) live(ctx context.Context, gvr schema.GroupVersionResource, name string) (obj *unstructured.Unstructured, state, msg string) {
	if !p.exists || p.baseline == bus.PreviewBaselineBase {
		return nil, bus.PreviewStateBase, ""
	}
	obj, err := p.r.client.GetLiveResource(ctx, gvr, name, p.saved.Namespace)
	if err != nil {
		p.r.Logger.Warn("overlay preview could not read a live object",
			"controller", p.saved.Namespace+"/"+p.saved.Name, "resource", gvr.Resource, "error", err)
		return nil, bus.PreviewStateUnreadable, previewUnreadable
	}
	if obj == nil {
		return nil, bus.PreviewStateBase, ""
	}
	return obj, bus.PreviewStateLive, ""
}

func notBuilt(reason string) bus.PreviewedResource {
	return bus.PreviewedResource{State: bus.PreviewStateNotBuilt, Message: reason}
}

// previewed renders the two sides of one object.
func previewed(state, msg string, before, after any) bus.PreviewedResource {
	b, err := previewYAML(before)
	if err != nil {
		return notBuilt(err.Error())
	}
	a, err := previewYAML(after)
	if err != nil {
		return notBuilt(err.Error())
	}
	return bus.PreviewedResource{State: state, Message: msg, Before: b, After: a}
}

func (p *overlayPreview) statefulSet(ctx context.Context) bus.PreviewedResource {
	if p.classErr != "" {
		return notBuilt(p.classErr)
	}
	liveObj, state, msg := p.live(ctx, statefulSetGVR, controllerPrefix(p.saved))
	desired, err := p.buildSTS(p.draft, liveObj)
	if err != nil {
		return notBuilt(err.Error())
	}
	if liveObj == nil {
		base, err := p.buildSTS(p.base, nil)
		if err != nil {
			return notBuilt(err.Error())
		}
		return previewed(state, msg, base, desired)
	}
	live, err := typedStatefulSet(liveObj)
	if err != nil {
		return notBuilt(err.Error())
	}
	saved, err := p.buildSTS(p.saved, liveObj)
	if err != nil {
		// The saved overlay does not build, so the operator never applied it.
		saved = desired
	}
	after := desired.DeepCopy()
	keepServerFields(&after.Spec, &saved.Spec, &live.Spec)
	// The API server mirrors serviceAccountName into serviceAccount. It adds
	// no rollingUpdate block to an OnDelete strategy.
	if after.Spec.Template.Spec.DeprecatedServiceAccount != "" {
		after.Spec.Template.Spec.DeprecatedServiceAccount = after.Spec.Template.Spec.ServiceAccountName
	}
	if after.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		after.Spec.UpdateStrategy.RollingUpdate = desired.Spec.UpdateStrategy.RollingUpdate
	}
	return previewed(state, msg, live, after)
}

// buildSTS renders the StatefulSet of cr through the builders of the
// provisioning pass. live is nil when there is no live object to update.
func (p *overlayPreview) buildSTS(cr *v1alpha1.Controller, live *unstructured.Unstructured) (*appsv1.StatefulSet, error) {
	spec := p.r.buildStatefulSetSpec(cr, p.class, p.defaults, p.profile, p.stsInputs(cr, live))
	gate := resolveUpdateCenterGate(p.defaults, p.uc, p.r.ucBaseURL)
	spec.PluginUpdateCenterURL = gate.URL
	spec.PluginUpdateCenterDownloadURL = gate.DownloadURL
	spec.PluginInfoURL = gate.PluginInfoURL
	sts, err := renderStatefulSet(spec)
	if err != nil {
		return nil, err
	}
	if live != nil {
		if err := adoptLiveStatefulSet(sts, live); err != nil {
			return nil, err
		}
	}
	return typedStatefulSet(sts)
}

// stsInputs returns the names and hashes that a provisioning pass computes
// from the bundle, the plugins, and the Secrets. No overlay changes them, so
// the preview takes the hashes and the Secret names from the live object. It
// resolves no bundle and writes no Secret.
func (p *overlayPreview) stsInputs(cr *v1alpha1.Controller, live *unstructured.Unstructured) stsBuildInputs {
	pre := controllerPrefix(cr)
	in := stsBuildInputs{
		Name:             pre,
		BootstrapSecret:  pre + "-bootstrap",
		InitConfigMap:    pre + "-init",
		CascConfigMap:    cascConfigMapName(pre),
		PluginsConfigMap: pre + "-plugins",
		Policy:           p.r.effectivePolicy(cr),
	}
	if live == nil {
		return in
	}
	anns, _, _ := unstructured.NestedStringMap(live.Object, "spec", "template", "metadata", "annotations")
	in.PluginsChecksum = anns["varroa.dev/plugins-checksum"]
	in.CascContentHash = anns[cascContentHashAnnotation]
	in.ArtifactSecretHash = anns[artifactSecretHashAnnotation]
	in.ArtifactSecretName = stsVolumeSecretName(live, artifactSecretVolumeName)
	in.ArtifactSharedCredentials = in.ArtifactSecretName != "" && p.r.artifactSTS.Enabled()
	in.CellSecretsName = stsVolumeSecretName(live, cellSecretsVolumeName)
	return in
}

// stsVolumeSecretName returns the Secret of the named pod volume, or "".
func stsVolumeSecretName(sts *unstructured.Unstructured, volume string) string {
	vols, _, _ := unstructured.NestedSlice(sts.Object, "spec", "template", "spec", "volumes")
	for _, v := range vols {
		vm, ok := v.(map[string]interface{})
		if !ok || vm["name"] != volume {
			continue
		}
		name, _, _ := unstructured.NestedString(vm, "secret", "secretName")
		return name
	}
	return ""
}

func (p *overlayPreview) service(ctx context.Context) bus.PreviewedResource {
	name := controllerPrefix(p.saved) + "-svc"
	build := func(cr *v1alpha1.Controller) (*corev1.Service, error) {
		svc, err := desiredService(name, cr.Namespace, controllerServicePort, resourceOverlayService(cr))
		if err != nil {
			return nil, err
		}
		svc.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Service"}
		// The API server reads an unset target port as the port.
		for i := range svc.Spec.Ports {
			if sp := &svc.Spec.Ports[i]; sp.TargetPort == (intstr.IntOrString{}) {
				sp.TargetPort = intstr.FromInt32(sp.Port)
			}
		}
		return svc, nil
	}
	desired, err := build(p.draft)
	if err != nil {
		return notBuilt(err.Error())
	}
	liveObj, state, msg := p.live(ctx, serviceGVR, name)
	if liveObj == nil {
		base, err := build(p.base)
		if err != nil {
			return notBuilt(err.Error())
		}
		return previewed(state, msg, base, desired)
	}
	live := &corev1.Service{}
	if err := decodeLive(liveObj, live); err != nil {
		return notBuilt(err.Error())
	}
	saved, err := build(p.saved)
	if err != nil {
		saved = desired
	}
	after := live.DeepCopy()
	if convergeService(after, desired.DeepCopy()) {
		keepServerFields(&after.Spec, &saved.Spec, &live.Spec)
		if after.Spec.Type == corev1.ServiceTypeClusterIP {
			dropExternalFields(&after.Spec, &desired.Spec)
		}
	}
	return previewed(state, msg, live, after)
}

// dropExternalFields resets the fields that a ClusterIP Service does not have.
// The API server drops them when a Service changes to that type.
func dropExternalFields(after, desired *corev1.ServiceSpec) {
	after.ExternalTrafficPolicy = desired.ExternalTrafficPolicy
	after.AllocateLoadBalancerNodePorts = desired.AllocateLoadBalancerNodePorts
	after.HealthCheckNodePort = desired.HealthCheckNodePort
	for i := range after.Ports {
		after.Ports[i].NodePort = desired.Ports[i].NodePort
	}
}

// ingress reports false when the operator writes no Ingress for the controller
// and the draft overlays none.
func (p *overlayPreview) ingress(ctx context.Context) (bus.PreviewedResource, bool) {
	overlaid := resourceOverlayIngress(p.draft) != ""
	if v1alpha1.IsHeadless(p.saved) {
		return notBuilt("A headless controller has no Ingress."), overlaid
	}
	rootDomain := ""
	if p.defaults != nil {
		rootDomain = p.defaults.Spec.RootDomain
	}
	host := v1alpha1.ResolveHost(p.saved, rootDomain)
	// The host of a Controller that does not exist yet is not in the request.
	if host == "" && p.exists {
		return notBuilt("No ingress host resolves for this controller."), overlaid
	}
	name := IngressName(p.saved)
	in := deriveIngressInputs(p.saved, p.class, p.defaults)
	build := func(cr *v1alpha1.Controller) (*networkingv1.Ingress, error) {
		ing, err := desiredIngress(name, cr.Namespace, host, in.pathPrefix, in.tlsSecretName, in.ingressClass, in.annotations, resourceOverlayIngress(cr))
		if err != nil {
			return nil, err
		}
		ing.TypeMeta = metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "Ingress"}
		return ing, nil
	}
	desired, err := build(p.draft)
	if err != nil {
		return notBuilt(err.Error()), true
	}
	liveObj, state, msg := p.live(ctx, ingressGVR, name)
	if liveObj == nil {
		base, err := build(p.base)
		if err != nil {
			return notBuilt(err.Error()), true
		}
		return previewed(state, msg, base, desired), true
	}
	live := &networkingv1.Ingress{}
	if err := decodeLive(liveObj, live); err != nil {
		return notBuilt(err.Error()), true
	}
	after := live.DeepCopy()
	convergeIngress(after, desired)
	return previewed(state, msg, live, after), true
}

func typedStatefulSet(obj *unstructured.Unstructured) (*appsv1.StatefulSet, error) {
	sts := &appsv1.StatefulSet{}
	return sts, decodeLive(obj, sts)
}

// decodeLive decodes obj into a typed object. The decode gives each quantity
// its canonical form and drops the fields that the type does not know, as the
// API server does.
func decodeLive(obj *unstructured.Unstructured, into any) error {
	raw, err := json.Marshal(obj.Object)
	if err != nil {
		return fmt.Errorf("encode %s: %w", obj.GetKind(), err)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("decode %s: %w", obj.GetKind(), err)
	}
	return nil
}

// previewYAML renders obj without its status and without the metadata that
// the API server owns.
func previewYAML(obj any) (string, error) {
	u, err := toUnstructured(obj)
	if err != nil {
		return "", err
	}
	delete(u.Object, "status")
	for _, f := range []string{"managedFields", "resourceVersion", "uid", "generation", "creationTimestamp"} {
		unstructured.RemoveNestedField(u.Object, "metadata", f)
	}
	raw, err := yaml.Marshal(u.Object)
	if err != nil {
		return "", fmt.Errorf("marshal yaml: %w", err)
	}
	return string(raw), nil
}

// serverBlocks names the nested blocks that the API server adds to an object
// that omits them. It adds each other default as a plain value.
var serverBlocks = map[string]bool{
	"RollingUpdate":                        true,
	"PersistentVolumeClaimRetentionPolicy": true,
}

// keepServerFields copies into desired the plain values that only live holds:
// the defaults that the API server fills on each write. saved is the build of
// the stored spec. A value that saved sets and desired omits is a removal, so
// it is not copied. The operator writes maps and lists whole, so a map key or
// a list item that only live holds is a removal too.
//
// Accepted limit: a plain value that live holds, and that neither saved nor
// desired sets, counts as a default. An overlay value that a user removed from
// the spec before the present edit, and that no pass wrote yet, is such a value.
func keepServerFields[T any](desired, saved, live *T) {
	keepServerStruct(reflect.ValueOf(desired).Elem(), reflect.ValueOf(saved).Elem(), reflect.ValueOf(live).Elem())
}

func keepServerStruct(desired, saved, live reflect.Value) {
	for i := range desired.NumField() {
		f := desired.Type().Field(i)
		d, s, l := desired.Field(i), saved.Field(i), live.Field(i)
		if !f.IsExported() || l.IsZero() {
			continue
		}
		switch d.Kind() {
		case reflect.Map, reflect.Bool:
		case reflect.Slice:
			if isPlainStruct(d.Type().Elem()) {
				keepServerItems(f, d, s, l)
			}
		case reflect.Pointer:
			block := isPlainStruct(d.Type().Elem())
			switch {
			case d.IsNil() && s.IsNil() && (!block || serverBlocks[f.Name]):
				d.Set(l)
			case !d.IsNil() && block:
				keepServerStruct(d.Elem(), orZero(s, d.Type().Elem()), l.Elem())
			}
		case reflect.Struct:
			if isPlainStruct(d.Type()) {
				keepServerStruct(d, s, l)
			} else if d.IsZero() && s.IsZero() {
				d.Set(l)
			}
		default:
			if d.IsZero() && s.IsZero() {
				d.Set(l)
			}
		}
	}
}

// keepServerItems pairs the items of a list by the merge key of the field, or
// by position when the field has no merge key.
func keepServerItems(f reflect.StructField, desired, saved, live reflect.Value) {
	item := desired.Type().Elem()
	keyField := -1
	if key := f.Tag.Get("patchMergeKey"); key != "" {
		for i := range item.NumField() {
			if name, _, _ := strings.Cut(item.Field(i).Tag.Get("json"), ","); name == key {
				keyField = i
			}
		}
	}
	find := func(list reflect.Value, i int) (reflect.Value, bool) {
		if keyField < 0 {
			if i < list.Len() {
				return list.Index(i), true
			}
			return reflect.Value{}, false
		}
		want := desired.Index(i).Field(keyField)
		for j := range list.Len() {
			if list.Index(j).Field(keyField).Equal(want) {
				return list.Index(j), true
			}
		}
		return reflect.Value{}, false
	}
	for i := range desired.Len() {
		l, ok := find(live, i)
		if !ok {
			continue
		}
		s, ok := find(saved, i)
		if !ok {
			s = reflect.Zero(item)
		}
		keepServerStruct(desired.Index(i), s, l)
	}
}

// orZero returns the value that p points to, or a zero value of t.
func orZero(p reflect.Value, t reflect.Type) reflect.Value {
	if p.IsNil() {
		return reflect.Zero(t)
	}
	return p.Elem()
}

// isPlainStruct reports whether t is a struct with fields of its own. A type
// with its own JSON form, such as a quantity, is one value.
func isPlainStruct(t reflect.Type) bool {
	return t.Kind() == reflect.Struct && !reflect.PointerTo(t).Implements(reflect.TypeFor[json.Unmarshaler]())
}
