package controller

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// previewHarness is a Reconciler over a fake API server that holds the live
// StatefulSet, Service, and Ingress of one Controller.
type previewHarness struct {
	t   *testing.T
	rec *Reconciler
	dyn *dynamicfake.FakeDynamicClient
	cr  *v1alpha1.Controller
}

// newPreviewHarness stores cr and the ProvisioningDefaults with a root domain.
// It then writes the live objects of applied, with the defaults that a real API
// server fills. applied is the spec that the last pass wrote, so it can differ
// from the stored cr.
func newPreviewHarness(t *testing.T, cr, applied *v1alpha1.Controller) *previewHarness {
	t.Helper()
	client := newTestClient()
	client.provisioningDefaults = &v1alpha1.ProvisioningDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: provisioningDefaultsName},
		Spec:       v1alpha1.ProvisioningDefaultsSpec{RootDomain: "example.test", IngressClassName: "nginx"},
	}
	rec := newTestReconciler(client)
	crdstore.MustSeed(client.store, cr.DeepCopy())

	dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	h := &previewHarness{t: t, rec: rec, dyn: dyn, cr: cr}
	rec.client = &ClientsetClient{clientset: k8sfake.NewClientset(), dynamic: dyn}
	if applied != nil {
		h.apply(applied)
	}
	return h
}

// apply writes the three objects of cr as a provisioning pass does.
func (h *previewHarness) apply(cr *v1alpha1.Controller) {
	h.t.Helper()
	p, err := h.rec.newOverlayPreview(context.Background(), cr, cr.Spec, false, bus.PreviewBaselineBase)
	if err != nil {
		h.t.Fatal(err)
	}
	in := p.stsInputs(cr, nil)
	in.PluginsChecksum, in.CascContentHash = "plugins-1", "casc-1"
	unst, err := renderStatefulSet(h.rec.buildStatefulSetSpec(cr, p.class, p.defaults, p.profile, in))
	if err != nil {
		h.t.Fatal(err)
	}
	sts, err := typedStatefulSet(unst)
	if err != nil {
		h.t.Fatal(err)
	}
	defaultStatefulSet(sts)
	h.seed(statefulSetGVR, sts)

	svc, err := desiredService(controllerPrefix(cr)+"-svc", cr.Namespace, controllerServicePort, resourceOverlayService(cr))
	if err != nil {
		h.t.Fatal(err)
	}
	if svc, _, err = nextService(&corev1.Service{}, svc); err != nil {
		h.t.Fatal(err)
	}
	svc.Spec.ClusterIP, svc.Spec.ClusterIPs = "10.0.0.7", []string{"10.0.0.7"}
	h.seed(serviceGVR, svc)

	in2 := deriveIngressInputs(cr, p.class, p.defaults)
	ing, err := desiredIngress(IngressName(cr), cr.Namespace, v1alpha1.ResolveHost(cr, "example.test"),
		in2.pathPrefix, in2.tlsSecretName, in2.ingressClass, in2.annotations, resourceOverlayIngress(cr))
	if err != nil {
		h.t.Fatal(err)
	}
	if ing, _, err = nextIngress(&networkingv1.Ingress{}, ing); err != nil {
		h.t.Fatal(err)
	}
	h.seed(ingressGVR, ing)
}

func (h *previewHarness) seed(gvr schema.GroupVersionResource, obj metav1.Object) {
	h.t.Helper()
	obj.SetUID("live-uid")
	obj.SetResourceVersion("42")
	obj.SetGeneration(3)
	if obj.GetManagedFields() == nil {
		obj.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "varroa"}})
	}
	u, err := toUnstructured(obj)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := h.dyn.Tracker().Create(gvr, u, obj.GetNamespace()); err != nil {
		h.t.Fatal(err)
	}
}

// edit decodes the named live object into obj, runs change, and stores obj.
func (h *previewHarness) edit(gvr schema.GroupVersionResource, name string, obj any, change func()) {
	h.t.Helper()
	live, err := h.dyn.Tracker().Get(gvr, h.cr.Namespace, name)
	if err != nil {
		h.t.Fatal(err)
	}
	raw, err := json.Marshal(live)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := json.Unmarshal(raw, obj); err != nil {
		h.t.Fatal(err)
	}
	change()
	u, err := toUnstructured(obj)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := h.dyn.Tracker().Update(gvr, u, h.cr.Namespace); err != nil {
		h.t.Fatal(err)
	}
}

// defaultStatefulSet fills the defaults of a real API server that the operator
// build omits.
func defaultStatefulSet(sts *appsv1.StatefulSet) {
	sts.Spec.PodManagementPolicy = appsv1.OrderedReadyPodManagement
	sts.Spec.RevisionHistoryLimit = ptr.To(int32(10))
	sts.Spec.PersistentVolumeClaimRetentionPolicy = &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
		WhenDeleted: appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
		WhenScaled:  appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
	}
	if sts.Spec.UpdateStrategy.Type == "" {
		sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
			Type:          appsv1.RollingUpdateStatefulSetStrategyType,
			RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(int32(0))},
		}
	}
	pod := &sts.Spec.Template.Spec
	pod.RestartPolicy = corev1.RestartPolicyAlways
	pod.DNSPolicy = corev1.DNSClusterFirst
	pod.SchedulerName = corev1.DefaultSchedulerName
	pod.DeprecatedServiceAccount = pod.ServiceAccountName
	for _, list := range [][]corev1.Container{pod.InitContainers, pod.Containers} {
		for i := range list {
			c := &list[i]
			c.TerminationMessagePath = corev1.TerminationMessagePathDefault
			c.TerminationMessagePolicy = corev1.TerminationMessageReadFile
			if c.ImagePullPolicy == "" {
				c.ImagePullPolicy = corev1.PullIfNotPresent
			}
			for j := range c.Ports {
				c.Ports[j].Protocol = corev1.ProtocolTCP
			}
			for j := range c.Env {
				if vf := c.Env[j].ValueFrom; vf != nil && vf.FieldRef != nil {
					vf.FieldRef.APIVersion = "v1"
				}
			}
		}
	}
	for i := range pod.Volumes {
		if s := pod.Volumes[i].Secret; s != nil {
			s.DefaultMode = ptr.To(int32(420))
		}
		if c := pod.Volumes[i].ConfigMap; c != nil {
			c.DefaultMode = ptr.To(int32(420))
		}
	}
	sts.Status.ReadyReplicas = 1
}

func (h *previewHarness) preview(req bus.ControllersPreviewRequest, draft v1alpha1.ControllerSpec) bus.ControllersPreviewResponse {
	h.t.Helper()
	raw, err := json.Marshal(draft)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Namespace, req.Name, req.Draft = h.cr.Namespace, h.cr.Name, raw
	data, err := json.Marshal(req)
	if err != nil {
		h.t.Fatal(err)
	}
	var resp bus.ControllersPreviewResponse
	if err := json.Unmarshal(h.rec.HandlePreview(data), &resp); err != nil {
		h.t.Fatal(err)
	}
	return resp
}

// previewLive previews draft against the live objects of the stored Controller.
func (h *previewHarness) previewLive(draft v1alpha1.ControllerSpec) map[string]bus.PreviewedResource {
	h.t.Helper()
	resp := h.preview(bus.ControllersPreviewRequest{UID: testUID, Baseline: bus.PreviewBaselineLive}, draft)
	if resp.Error != "" || resp.Code != "" {
		h.t.Fatalf("preview failed: %s (%s)", resp.Error, resp.Code)
	}
	return resp.Resources
}

// changedLines returns the lines that only one side holds, with "-" or "+".
func changedLines(res bus.PreviewedResource) []string {
	count := map[string]int{}
	for l := range strings.Lines(res.Before) {
		count[l]--
	}
	for l := range strings.Lines(res.After) {
		count[l]++
	}
	var out []string
	for l := range strings.Lines(res.Before) {
		if count[l] < 0 {
			count[l]++
			out = append(out, "-"+strings.TrimSpace(l))
		}
	}
	for l := range strings.Lines(res.After) {
		if count[l] > 0 {
			count[l]--
			out = append(out, "+"+strings.TrimSpace(l))
		}
	}
	return out
}

func wantLines(t *testing.T, res bus.PreviewedResource, want ...string) {
	t.Helper()
	got := changedLines(res)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("changed lines = %q, want %q", got, want)
	}
}

func previewController() *v1alpha1.Controller {
	cr := testController("ci", "team-a", v1alpha1.ControllerPhaseConnected)
	cr.Spec.Version = "2.555.1-lts"
	return cr
}

const allThreeOverlays = `metadata:
  annotations:
    owner: a
`

// TestHandlePreview_ComparesWithTheLiveObjects pins that each of the three
// objects is read under its real name and compared with its live state. An
// unchanged spec shows no change, so no server default reads as a removal.
func TestHandlePreview_ComparesWithTheLiveObjects(t *testing.T) {
	cr := previewController()
	h := newPreviewHarness(t, cr, cr)

	for key, res := range h.previewLive(cr.Spec) {
		if res.State != bus.PreviewStateLive || res.Message != "" {
			t.Errorf("%s state = %q (%s), want live", key, res.State, res.Message)
		}
		wantLines(t, res)
	}

	draft := cr.Spec
	draft.ResourceOverlay = &v1alpha1.ResourceOverlay{StatefulSet: allThreeOverlays, Service: allThreeOverlays, Ingress: allThreeOverlays}
	got := h.previewLive(draft)
	if len(got) != 3 {
		t.Fatalf("resources = %v, want three", got)
	}
	wantLines(t, got[bus.PreviewStatefulSet], "+owner: a")
	// The live Service and Ingress carry no annotation, so the key is new too.
	wantLines(t, got[bus.PreviewService], "+annotations:", "+owner: a")
	wantLines(t, got[bus.PreviewIngress], "+annotations:", "+owner: a")
	for key, res := range got {
		for _, field := range []string{"managedFields", "resourceVersion", "uid: live-uid", "generation", "readyReplicas"} {
			if strings.Contains(res.Before+res.After, field) {
				t.Errorf("%s shows the server field %q", key, field)
			}
		}
	}
	for _, a := range h.dyn.Actions() {
		if a.GetVerb() != "get" {
			t.Errorf("preview sent %s %s", a.GetVerb(), a.GetResource().Resource)
		}
	}
}

// TestHandlePreview_EarlierOverlayInTheLiveObject pins the baseline when the
// live object already holds an earlier overlay: the preview builds the object
// from the operator build, never from the live object, so a value that the
// draft drops shows as removed.
func TestHandlePreview_EarlierOverlayInTheLiveObject(t *testing.T) {
	cr := previewController()
	cr.Spec.PodOverrides = &v1alpha1.PodOverrides{NodeSelector: map[string]string{"disk": "ssd"}}
	cr.Spec.ResourceOverlay = &v1alpha1.ResourceOverlay{
		StatefulSet: `spec:
  template:
    spec:
      priorityClassName: high
      containers:
      - name: jenkins
        env:
        - name: EXTRA
          value: "1"
`,
		Service: `spec:
  ports:
  - name: metrics
    port: 9000
    targetPort: 9000
`,
	}
	h := newPreviewHarness(t, cr, cr)

	for key, res := range h.previewLive(cr.Spec) {
		wantLines(t, res)
		if res.State != bus.PreviewStateLive {
			t.Errorf("%s state = %q", key, res.State)
		}
	}

	got := h.previewLive(v1alpha1.ControllerSpec{})
	wantLines(t, got[bus.PreviewStatefulSet],
		"-- name: EXTRA", `-value: "1"`, "-nodeSelector:", "-disk: ssd", "-priorityClassName: high")
	wantLines(t, got[bus.PreviewService], "-- name: metrics", "-port: 9000", "-protocol: TCP", "-targetPort: 9000")
	wantLines(t, got[bus.PreviewIngress])
}

// TestHandlePreview_SavedButNotWritten pins the state between a save and the
// next provisioning pass: the live object still holds the old overlay, and the
// stored spec does not. The next write removes it, so the preview shows that.
func TestHandlePreview_SavedButNotWritten(t *testing.T) {
	applied := previewController()
	applied.Spec.PodOverrides = &v1alpha1.PodOverrides{
		NodeSelector: map[string]string{"disk": "ssd"},
		Tolerations:  []corev1.Toleration{{Key: "ci", Operator: corev1.TolerationOpExists}},
	}
	h := newPreviewHarness(t, previewController(), applied)
	got := h.previewLive(v1alpha1.ControllerSpec{})
	wantLines(t, got[bus.PreviewStatefulSet],
		"-nodeSelector:", "-disk: ssd", "-tolerations:", "-- key: ci", "-operator: Exists")
}

// TestHandlePreview_ServiceTypeRemoved pins the fields that leave a Service
// with its external type.
func TestHandlePreview_ServiceTypeRemoved(t *testing.T) {
	cr := previewController()
	cr.Spec.ResourceOverlay = &v1alpha1.ResourceOverlay{Service: "spec:\n  type: NodePort\n"}
	h := newPreviewHarness(t, cr, cr)
	svc := &corev1.Service{}
	h.edit(serviceGVR, "ci-00000000-svc", svc, func() {
		svc.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyCluster
		svc.Spec.Ports[0].NodePort, svc.Spec.Ports[1].NodePort = 30001, 30002
	})
	wantLines(t, h.previewLive(cr.Spec)[bus.PreviewService])
	wantLines(t, h.previewLive(v1alpha1.ControllerSpec{})[bus.PreviewService],
		"-externalTrafficPolicy: Cluster", "-nodePort: 30001", "-nodePort: 30002", "-type: NodePort", "+type: ClusterIP")
}

// TestHandlePreview_KeepsWhatTheOperatorKeeps pins that the preview shares the
// update rules of the write: immutable fields and an out-of-band image stay.
func TestHandlePreview_KeepsWhatTheOperatorKeeps(t *testing.T) {
	cr := previewController()
	h := newPreviewHarness(t, cr, cr)
	sts := &appsv1.StatefulSet{}
	h.edit(statefulSetGVR, testPrefixFor("ci"), sts, func() {
		sts.Spec.Template.Spec.Containers[1].Image = "example.test/mite:hotfix"
	})

	got := h.previewLive(v1alpha1.ControllerSpec{ResourceOverlay: &v1alpha1.ResourceOverlay{
		StatefulSet: "spec:\n  serviceName: other\n  updateStrategy:\n    type: OnDelete\n",
	}})
	wantLines(t, got[bus.PreviewStatefulSet],
		"-rollingUpdate:", "-partition: 0", "-type: RollingUpdate", "+type: OnDelete")
}

// TestHandlePreview_EqualsTheNextWrite pins that the preview of the Service and
// of the Ingress shows the object that the next write makes: a removed value
// goes, a new label and a new spec field come, and a value of another client
// stays.
func TestHandlePreview_EqualsTheNextWrite(t *testing.T) {
	cr := previewController()
	cr.Spec.ResourceOverlay = &v1alpha1.ResourceOverlay{Service: allThreeOverlays, Ingress: allThreeOverlays}
	h := newPreviewHarness(t, cr, cr)
	ctx := context.Background()
	api := h.rec.client.(*ClientsetClient).clientset
	foreign := map[string]string{"owner": "a", "example.test/note": "x"}
	svc, ing := &corev1.Service{}, &networkingv1.Ingress{}
	h.edit(serviceGVR, "ci-00000000-svc", svc, func() { svc.Annotations = foreign })
	h.edit(ingressGVR, "ci-00000000-ingress", ing, func() { ing.Annotations = foreign })
	// The write path reads through the typed client, so it holds the same objects.
	if err := api.(*k8sfake.Clientset).Tracker().Add(svc); err != nil {
		t.Fatal(err)
	}
	if err := api.(*k8sfake.Clientset).Tracker().Add(ing); err != nil {
		t.Fatal(err)
	}

	next := cr.DeepCopy()
	next.Spec.ResourceOverlay = &v1alpha1.ResourceOverlay{
		Service: "metadata:\n  labels:\n    tier: ci\nspec:\n  sessionAffinity: ClientIP\n  sessionAffinityConfig:\n    clientIP:\n      timeoutSeconds: 60\n",
		Ingress: "metadata:\n  labels:\n    tier: ci\nspec:\n  tls:\n  - secretName: s\n",
	}
	got := h.previewLive(next.Spec)
	wantLines(t, got[bus.PreviewService], "-owner: a", "-sessionAffinity: None", "+labels:", "+tier: ci",
		"+sessionAffinity: ClientIP", "+sessionAffinityConfig:", "+clientIP:", "+timeoutSeconds: 60")
	wantLines(t, got[bus.PreviewIngress], "-owner: a", "+labels:", "+tier: ci", "+tls:", "+- secretName: s")

	if err := h.rec.reconcileService(ctx, next); err != nil {
		t.Fatal(err)
	}
	if err := h.rec.reconcileIngress(ctx, next); err != nil {
		t.Fatal(err)
	}
	svc, err := api.CoreV1().Services(cr.Namespace).Get(ctx, svc.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ing, err = api.NetworkingV1().Ingresses(cr.Namespace).Get(ctx, ing.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for key, obj := range map[string]any{bus.PreviewService: svc, bus.PreviewIngress: ing} {
		written, err := previewYAML(obj)
		if err != nil {
			t.Fatal(err)
		}
		if written != got[key].After {
			t.Errorf("%s: written object:\n%s\npreview:\n%s", key, written, got[key].After)
		}
	}
}

func TestHandlePreview_PodOverridesAndProbes(t *testing.T) {
	cr := previewController()
	h := newPreviewHarness(t, cr, cr)
	got := h.previewLive(v1alpha1.ControllerSpec{
		PodOverrides: &v1alpha1.PodOverrides{JvmOpts: "-Xmx2g"},
		Probes:       &v1alpha1.ProbesSpec{Readiness: &v1alpha1.ProbeSpec{PeriodSeconds: ptr.To(int32(77))}},
	})
	after := got[bus.PreviewStatefulSet].After
	for _, want := range []string{"-Xmx2g", "periodSeconds: 77"} {
		if !strings.Contains(after, want) {
			t.Errorf("after lacks %q", want)
		}
	}
	if strings.Contains(after, podSettingsAnnotation) {
		t.Error("after shows the pod-settings stamp")
	}
}

// TestHandlePreview_UnreadableObject pins the state of an object whose read
// fails: that object alone falls back to the base build, and its message holds no
// Kubernetes error text.
func TestHandlePreview_UnreadableObject(t *testing.T) {
	cr := previewController()
	h := newPreviewHarness(t, cr, cr)
	h.dyn.PrependReactor("get", "statefulsets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("statefulsets.apps is forbidden")
	})
	got := h.previewLive(v1alpha1.ControllerSpec{ResourceOverlay: &v1alpha1.ResourceOverlay{StatefulSet: allThreeOverlays}})
	sts := got[bus.PreviewStatefulSet]
	if sts.State != bus.PreviewStateUnreadable || sts.Message != previewUnreadable {
		t.Errorf("statefulSet state = %q, message %q", sts.State, sts.Message)
	}
	wantLines(t, sts, "+owner: a")
	if s := got[bus.PreviewService].State; s != bus.PreviewStateLive {
		t.Errorf("service state = %q, want live", s)
	}
}

func TestHandlePreview_BaseBaseline(t *testing.T) {
	cr := previewController()
	cr.Spec.ResourceOverlay = &v1alpha1.ResourceOverlay{Service: allThreeOverlays}
	h := newPreviewHarness(t, cr, cr)
	resp := h.preview(bus.ControllersPreviewRequest{UID: testUID, Baseline: bus.PreviewBaselineBase}, cr.Spec)
	for key, res := range resp.Resources {
		if res.State != bus.PreviewStateBase {
			t.Errorf("%s state = %q, want base", key, res.State)
		}
	}
	wantLines(t, resp.Resources[bus.PreviewService], "+annotations:", "+owner: a")
	if n := len(h.dyn.Actions()); n != 0 {
		t.Errorf("the base baseline sent %d API reads", n)
	}
}

// TestHandlePreview_NewController pins the create flow. An empty UID never
// reads a live object, also when a Controller of that name exists by now.
func TestHandlePreview_NewController(t *testing.T) {
	cr := previewController()
	h := newPreviewHarness(t, cr, cr)
	resp := h.preview(bus.ControllersPreviewRequest{Baseline: bus.PreviewBaselineLive}, v1alpha1.ControllerSpec{
		ResourceOverlay: &v1alpha1.ResourceOverlay{StatefulSet: allThreeOverlays},
	})
	sts := resp.Resources[bus.PreviewStatefulSet]
	if sts.State != bus.PreviewStateBase || !strings.Contains(sts.After, "name: ci-xxxxxxxx") {
		t.Errorf("statefulSet = %q\n%s", sts.State, sts.After)
	}
	wantLines(t, sts, "+owner: a")
	if n := len(h.dyn.Actions()); n != 0 {
		t.Errorf("a new controller sent %d API reads", n)
	}
}

func TestHandlePreview_RefusesAnotherObject(t *testing.T) {
	cr := previewController()
	h := newPreviewHarness(t, cr, cr)
	resp := h.preview(bus.ControllersPreviewRequest{UID: "another-uid"}, cr.Spec)
	if resp.Code != bus.CodeNotFound || len(resp.Resources) != 0 {
		t.Errorf("reply = %+v, want not_found", resp)
	}
	h.cr = testController("gone", "team-a", "")
	if resp := h.preview(bus.ControllersPreviewRequest{UID: testUID}, cr.Spec); resp.Code != bus.CodeNotFound {
		t.Errorf("reply = %+v, want not_found", resp)
	}
}

func TestHandlePreview_NotBuilt(t *testing.T) {
	overlaid := v1alpha1.ControllerSpec{ResourceOverlay: &v1alpha1.ResourceOverlay{Ingress: allThreeOverlays}}

	headless := previewController()
	headless.Spec.Headless = true
	h := newPreviewHarness(t, headless, headless)
	if _, ok := h.previewLive(headless.Spec)[bus.PreviewIngress]; ok {
		t.Error("a headless controller with no ingress overlay shows an Ingress")
	}
	ing := h.previewLive(overlaid)[bus.PreviewIngress]
	if ing.State != bus.PreviewStateNotBuilt || !strings.Contains(ing.Message, "headless") {
		t.Errorf("headless ingress = %+v", ing)
	}

	classed := previewController()
	classed.Spec.ClassName = "missing"
	h = newPreviewHarness(t, classed, nil)
	sts := h.previewLive(classed.Spec)[bus.PreviewStatefulSet]
	if sts.State != bus.PreviewStateNotBuilt || !strings.Contains(sts.Message, `"missing" not found`) {
		t.Errorf("statefulSet = %+v", sts)
	}

	plain := previewController()
	h = newPreviewHarness(t, plain, plain)
	svc := h.previewLive(v1alpha1.ControllerSpec{ResourceOverlay: &v1alpha1.ResourceOverlay{
		Service: "spec:\n  selector: 5\n",
	}})[bus.PreviewService]
	if svc.State != bus.PreviewStateNotBuilt || svc.Message == "" {
		t.Errorf("service = %+v", svc)
	}
}

// TestHandlePreview_CellKeepsItsSecrets pins that a cell shows no change for
// the Secrets and hashes that only a provisioning pass resolves.
func TestHandlePreview_CellKeepsItsSecrets(t *testing.T) {
	cr := previewController()
	cr.Spec.Cell = &v1alpha1.CellSpec{Enabled: true}
	h := newPreviewHarness(t, cr, nil)
	p, err := h.rec.newOverlayPreview(context.Background(), cr, cr.Spec, false, bus.PreviewBaselineBase)
	if err != nil {
		t.Fatal(err)
	}
	in := p.stsInputs(cr, nil)
	in.ArtifactSecretName, in.ArtifactSecretHash, in.CellSecretsName = "ci-artifacts", "hash-1", "varroa-cell-secrets-main"
	unst, err := renderStatefulSet(h.rec.buildStatefulSetSpec(cr, nil, p.defaults, nil, in))
	if err != nil {
		t.Fatal(err)
	}
	sts, err := typedStatefulSet(unst)
	if err != nil {
		t.Fatal(err)
	}
	defaultStatefulSet(sts)
	h.seed(statefulSetGVR, sts)
	res := h.previewLive(cr.Spec)[bus.PreviewStatefulSet]
	if !strings.Contains(res.Before, "secretName: ci-artifacts") {
		t.Fatal("the live object holds no artifact Secret")
	}
	wantLines(t, res)
}

// TestHandlePreview_MalformedDirective pins that a draft on which the patch
// library panics gives a reason for each object. A panic here stops the
// operator, because a bus responder has no recover.
func TestHandlePreview_MalformedDirective(t *testing.T) {
	cr := previewController()
	const bad = "$retainKeys: [{name: jenkins}]\n"
	draft := v1alpha1.ControllerSpec{ResourceOverlay: &v1alpha1.ResourceOverlay{StatefulSet: bad, Service: bad, Ingress: bad}}
	for key, res := range newPreviewHarness(t, cr, cr).previewLive(draft) {
		if res.State != bus.PreviewStateNotBuilt || !strings.Contains(res.Message, "malformed directive") {
			t.Errorf("%s: state = %q, message = %q", key, res.State, res.Message)
		}
	}
}

func TestHandlePreview_BadRequest(t *testing.T) {
	rec := &Reconciler{Logger: slog.Default()}
	for _, data := range []string{"{", `{"namespace":"n","name":"x","draft":5}`, `{"name":"x","draft":{}}`} {
		var resp bus.ControllersPreviewResponse
		if err := json.Unmarshal(rec.HandlePreview([]byte(data)), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Code != bus.CodeInvalid {
			t.Errorf("%s: code = %q, want invalid", data, resp.Code)
		}
	}
}

// TestDesiredObjects_OverlayDeletes pins that a value that an overlay deletes
// is absent from the object that the operator writes.
func TestDesiredObjects_OverlayDeletes(t *testing.T) {
	svc, err := desiredService("ci-svc", "team-a", 8080, "spec:\n  ports:\n  - port: 50000\n    $patch: delete\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 8080 {
		t.Errorf("ports = %+v", svc.Spec.Ports)
	}
	var ing *networkingv1.Ingress
	ing, err = desiredIngress("ci-ingress", "team-a", "ci.example.test", "", "tls", "nginx", nil, "spec:\n  tls: null\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(ing.Spec.TLS) != 0 {
		t.Errorf("tls = %+v, want none", ing.Spec.TLS)
	}
}
