package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

func verbs(actions []k8stesting.Action) []string {
	out := make([]string, 0, len(actions))
	for _, a := range actions {
		out = append(out, a.GetVerb())
	}
	return out
}

// storedService returns the Service that a real API server holds after the
// first apply of overlayYAML: the defaults, the allocated values, and the
// status and metadata of other clients.
func storedService(t *testing.T, overlayYAML string) (stored, desired *corev1.Service) {
	t.Helper()
	desired, err := desiredService("ci-svc", "team-a", 8080, overlayYAML)
	if err != nil {
		t.Fatal(err)
	}
	stored, write, err := nextService(&corev1.Service{}, desired)
	if err != nil || !write {
		t.Fatalf("first apply: write = %v, err = %v", write, err)
	}
	stored.UID, stored.ResourceVersion = "live-uid", "7"
	stored.CreationTimestamp = metav1.Now()
	spec := &stored.Spec
	if spec.Type != corev1.ServiceTypeExternalName {
		if spec.ClusterIP == "" {
			spec.ClusterIP = "10.96.0.42"
		}
		spec.ClusterIPs = []string{spec.ClusterIP}
		spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol}
		if spec.IPFamilyPolicy == nil {
			spec.IPFamilyPolicy = ptr.To(corev1.IPFamilyPolicySingleStack)
		}
	}
	external := spec.Type == corev1.ServiceTypeNodePort || spec.Type == corev1.ServiceTypeLoadBalancer
	for i := range spec.Ports {
		if external && spec.Ports[i].NodePort == 0 {
			spec.Ports[i].NodePort = 30001 + int32(i)
		}
	}
	if spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyLocal {
		spec.HealthCheckNodePort = 32000
	}
	if spec.Type == corev1.ServiceTypeLoadBalancer {
		spec.LoadBalancerClass = ptr.To("example.test/nlb")
		stored.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "192.0.2.1"}}
	}
	metav1.SetMetaDataAnnotation(&stored.ObjectMeta, "example.test/arn", "x")
	metav1.SetMetaDataLabel(&stored.ObjectMeta, "example.test/stack", "y")
	stored.Finalizers = []string{"service.example.test/resources"}
	return stored, desired
}

// TestNextService_ConvergedGivesNoWrite pins that no default and no allocated
// value of the API server reads as a difference. Each controller asks on each
// tick, so one false difference is one write for each tick of the fleet.
func TestNextService_ConvergedGivesNoWrite(t *testing.T) {
	for name, overlayYAML := range map[string]string{
		"no overlay":             "",
		"metadata":               "metadata: {annotations: {a: b}, labels: {c: d}}",
		"node port":              "spec: {type: NodePort}",
		"pinned node port":       "spec: {type: NodePort, ports: [{port: 8080, nodePort: 30123}]}",
		"load balancer":          "spec: {type: LoadBalancer}",
		"local traffic":          "spec: {type: LoadBalancer, externalTrafficPolicy: Local, internalTrafficPolicy: Local}",
		"no node ports":          "spec: {type: LoadBalancer, allocateLoadBalancerNodePorts: false, loadBalancerSourceRanges: [10.0.0.0/8]}",
		"session affinity":       "spec: {sessionAffinity: ClientIP}",
		"dual stack":             "spec: {ipFamilyPolicy: PreferDualStack}",
		"headless":               "spec: {clusterIP: None, publishNotReadyAddresses: true}",
		"external name":          "spec: {type: ExternalName, externalName: ci.example.test}",
		"port without defaults":  "spec: {ports: [{name: metrics, port: 9000}]}",
		"port of another client": "spec: {ports: [{name: dns, port: 53, protocol: UDP, targetPort: dns}]}",
	} {
		t.Run(name, func(t *testing.T) {
			stored, desired := storedService(t, overlayYAML)
			next, write, err := nextService(stored, desired)
			if err != nil {
				t.Fatal(err)
			}
			if write {
				t.Errorf("write = true, next spec = %+v, stored spec = %+v", next.Spec, stored.Spec)
			}
			if !equality.Semantic.DeepEqual(next.Spec, stored.Spec) || !equality.Semantic.DeepEqual(next.Annotations, stored.Annotations) {
				t.Errorf("next = %+v, stored = %+v", next, stored)
			}
		})
	}
}

// TestNextIngress_ConvergedGivesNoWrite is the Ingress half: another client owns
// an annotation, and the ingress controller writes the status.
func TestNextIngress_ConvergedGivesNoWrite(t *testing.T) {
	desired, err := desiredIngress("ci-ingress", "team-a", "ci.example.test", "", "tls", "nginx",
		map[string]string{"cert-manager.io/cluster-issuer": "le"}, "metadata: {labels: {a: b}}")
	if err != nil {
		t.Fatal(err)
	}
	stored, write, err := nextIngress(&networkingv1.Ingress{}, desired)
	if err != nil || !write {
		t.Fatalf("first apply: write = %v, err = %v", write, err)
	}
	stored.UID, stored.ResourceVersion = "live-uid", "7"
	stored.Annotations["cert-manager.io/issue-temporary-certificate"] = "true"
	stored.Status.LoadBalancer.Ingress = []networkingv1.IngressLoadBalancerIngress{{IP: "192.0.2.1"}}
	if next, write, err := nextIngress(stored, desired); err != nil || write {
		t.Errorf("write = %v, err = %v, next = %+v", write, err, next)
	}
}

// TestNextIngress_OwnershipDepthOfTheServer pins that an entry of an API server
// with another schema gives no write. The port of a backend is a group of fields
// in the schema of Kubernetes 1.30 and one value in the schema of 1.35.
func TestNextIngress_OwnershipDepthOfTheServer(t *testing.T) {
	desired, err := desiredIngress("ci-ingress", "team-a", "ci.example.test", "", "", "nginx", nil,
		"spec: {defaultBackend: {service: {name: x, port: {number: 80}}}}")
	if err != nil {
		t.Fatal(err)
	}
	for _, port := range []string{`{}`, `{"f:number":{}}`} {
		stored, _, err := nextIngress(&networkingv1.Ingress{}, desired)
		if err != nil {
			t.Fatal(err)
		}
		owned := stored.ManagedFields[0].FieldsV1
		owned.SetRawString(regexp.MustCompile(`"f:port":(\{\}|\{"f:number":\{\}\})`).ReplaceAllString(owned.GetRawString(), `"f:port":`+port))
		if !strings.Contains(owned.GetRawString(), `"f:port":`+port) {
			t.Fatalf("the entry holds no port: %s", owned.GetRawString())
		}
		if _, write, err := nextIngress(stored, desired); err != nil || write {
			t.Errorf("port entry %s: write = %v, err = %v", port, write, err)
		}
	}
}

// TestNextService_ServerRules pins the values that the API server keeps or
// drops outside the merge.
func TestNextService_ServerRules(t *testing.T) {
	move := func(from, to string) (live, next *corev1.Service) {
		t.Helper()
		live, _ = storedService(t, from)
		desired, err := desiredService("ci-svc", "team-a", 8080, to)
		if err != nil {
			t.Fatal(err)
		}
		next, write, err := nextService(live, desired)
		if err != nil || !write {
			t.Fatalf("%s -> %s: write = %v, err = %v", from, to, write, err)
		}
		return live, next
	}

	live, next := move("spec: {type: LoadBalancer, externalTrafficPolicy: Local}", "")
	plain, _ := storedService(t, "")
	if !equality.Semantic.DeepEqual(next.Spec, plain.Spec) {
		t.Errorf("load balancer to cluster IP: spec = %+v, want %+v", next.Spec, plain.Spec)
	}
	if next.Spec.ClusterIP != live.Spec.ClusterIP {
		t.Errorf("cluster IP = %q, want %q", next.Spec.ClusterIP, live.Spec.ClusterIP)
	}

	_, next = move("spec: {type: NodePort, ports: [{port: 8080, nodePort: 30123}]}", "spec: {type: NodePort}")
	if got := next.Spec.Ports[0].NodePort; got != 30123 {
		t.Errorf("node port = %d, want the allocated 30123", got)
	}
	_, next = move("spec: {ipFamilyPolicy: PreferDualStack}", "")
	if got := *next.Spec.IPFamilyPolicy; got != corev1.IPFamilyPolicyPreferDualStack {
		t.Errorf("IP family policy = %q, want the live value", got)
	}
	_, next = move("spec: {sessionAffinity: ClientIP}", "")
	if next.Spec.SessionAffinity != corev1.ServiceAffinityNone || next.Spec.SessionAffinityConfig != nil {
		t.Errorf("session affinity = %q, config = %+v", next.Spec.SessionAffinity, next.Spec.SessionAffinityConfig)
	}
	_, next = move("", "spec: {type: ExternalName, externalName: ci.example.test}")
	if next.Spec.ClusterIP != "" || next.Spec.ClusterIPs != nil || next.Spec.InternalTrafficPolicy != nil {
		t.Errorf("external name spec = %+v", next.Spec)
	}
}

// TestCreateService_ChangedOverlayReachesTheLiveObject pins that each change of
// the overlay reaches an existing Service, that a value of another client stays,
// and that the pass after the change writes nothing.
func TestCreateService_ChangedOverlayReachesTheLiveObject(t *testing.T) {
	for name, tc := range map[string]struct {
		from, to string
		check    func(*corev1.Service) bool
	}{
		"annotation removed": {
			"metadata: {annotations: {a: b, c: d}}", "metadata: {annotations: {c: d}}",
			func(s *corev1.Service) bool {
				return maps.Equal(s.Annotations, map[string]string{"c": "d", "example.test/arn": "x"})
			},
		},
		"label added": {
			"", "metadata: {labels: {a: b}}",
			func(s *corev1.Service) bool { return s.Labels["a"] == "b" },
		},
		"label removed": {
			"metadata: {labels: {a: b}}", "",
			func(s *corev1.Service) bool { return len(s.Labels) == 0 },
		},
		"session affinity": {
			"", "spec: {sessionAffinity: ClientIP}",
			func(s *corev1.Service) bool { return s.Spec.SessionAffinity == corev1.ServiceAffinityClientIP },
		},
		"external traffic policy": {
			"spec: {type: LoadBalancer}", "spec: {type: LoadBalancer, externalTrafficPolicy: Local}",
			func(s *corev1.Service) bool {
				return s.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyLocal
			},
		},
		"source ranges": {
			"spec: {type: LoadBalancer, loadBalancerSourceRanges: [10.0.0.0/8]}", "spec: {type: LoadBalancer, loadBalancerSourceRanges: [192.0.2.0/24]}",
			func(s *corev1.Service) bool {
				return slices.Equal(s.Spec.LoadBalancerSourceRanges, []string{"192.0.2.0/24"})
			},
		},
		"port removed": {
			"spec: {ports: [{name: metrics, port: 9000}]}", "",
			func(s *corev1.Service) bool { return len(s.Spec.Ports) == 2 },
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			fc := fake.NewClientset()
			c := &ClientsetClient{clientset: fc}
			pass := func(overlayYAML string) {
				t.Helper()
				if err := c.CreateService(ctx, "ci-svc", "team-a", 8080, overlayYAML); err != nil {
					t.Fatal(err)
				}
			}
			pass(tc.from)
			svcs := fc.CoreV1().Services("team-a")
			svc, err := svcs.Get(ctx, "ci-svc", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			metav1.SetMetaDataAnnotation(&svc.ObjectMeta, "example.test/arn", "x")
			if _, err := svcs.Update(ctx, svc, metav1.UpdateOptions{FieldManager: "lb-controller"}); err != nil {
				t.Fatal(err)
			}

			pass(tc.to)
			if svc, err = svcs.Get(ctx, "ci-svc", metav1.GetOptions{}); err != nil {
				t.Fatal(err)
			}
			if !tc.check(svc) {
				t.Errorf("Service after the change: %+v", svc)
			}
			if svc.Annotations["example.test/arn"] != "x" {
				t.Errorf("the annotation of another client is gone: %v", svc.Annotations)
			}
			fc.ClearActions()
			pass(tc.to)
			if got := verbs(fc.Actions()); !slices.Equal(got, []string{"get"}) {
				t.Errorf("requests of the next pass = %v, want one get", got)
			}
		})
	}
}

// TestCreateIngress_RemovedValuesLeave pins that an annotation and the TLS
// block leave the Ingress with the spec, and that a certificate annotation of
// another client stays.
func TestCreateIngress_RemovedValuesLeave(t *testing.T) {
	ctx := context.Background()
	fc := fake.NewClientset()
	c := &ClientsetClient{clientset: fc}
	pass := func(tls string, annotations map[string]string) {
		t.Helper()
		if err := c.CreateIngress(ctx, "ci-ingress", "team-a", "ci.example.test", "", tls, "nginx", annotations, ""); err != nil {
			t.Fatal(err)
		}
	}
	pass("ci-tls", map[string]string{"a": "b", "c": "d"})
	ings := fc.NetworkingV1().Ingresses("team-a")
	ing, err := ings.Get(ctx, "ci-ingress", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ing.Annotations["cert-manager.io/issue-temporary-certificate"] = "true"
	if _, err := ings.Update(ctx, ing, metav1.UpdateOptions{FieldManager: "cert-manager"}); err != nil {
		t.Fatal(err)
	}
	pass("", map[string]string{"c": "d"})
	if ing, err = ings.Get(ctx, "ci-ingress", metav1.GetOptions{}); err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"c": "d", "cert-manager.io/issue-temporary-certificate": "true"}; !maps.Equal(ing.Annotations, want) {
		t.Errorf("annotations = %v, want %v", ing.Annotations, want)
	}
	if ing.Spec.TLS != nil {
		t.Errorf("tls = %+v, want none", ing.Spec.TLS)
	}
	fc.ClearActions()
	pass("", map[string]string{"c": "d"})
	if got := verbs(fc.Actions()); !slices.Equal(got, []string{"get"}) {
		t.Errorf("requests for a converged Ingress = %v, want one get", got)
	}
}

// TestCreateService_TakesOverAnExistingObject pins the first pass on an object
// that no apply wrote yet. The pass changes no field that the overlay does not
// name, and a value that leaves the overlay later leaves the object.
func TestCreateService_TakesOverAnExistingObject(t *testing.T) {
	const overlayYAML = "metadata: {annotations: {ours: a}, labels: {ours: a}}\nspec: {type: LoadBalancer}"
	for name, seed := range map[string]func(*testing.T, *fake.Clientset, *corev1.Service){
		"created and updated": func(t *testing.T, fc *fake.Clientset, svc *corev1.Service) {
			svc.ManagedFields = nil
			if _, err := fc.CoreV1().Services("team-a").Create(context.Background(), svc, metav1.CreateOptions{FieldManager: operatorUserAgent}); err != nil {
				t.Fatal(err)
			}
		},
		"without managed fields": func(t *testing.T, fc *fake.Clientset, svc *corev1.Service) {
			svc.ManagedFields = nil
			if err := fc.Tracker().Add(svc); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			fc := fake.NewClientset()
			c := &ClientsetClient{clientset: fc}
			stored, _ := storedService(t, overlayYAML)
			stored.Annotations["left"] = "by an earlier overlay"
			// The earlier version never wrote a label to an existing object.
			delete(stored.Labels, "ours")
			seed(t, fc, stored.DeepCopy())
			pass := func(overlayYAML string) *corev1.Service {
				t.Helper()
				if err := c.CreateService(ctx, "ci-svc", "team-a", 8080, overlayYAML); err != nil {
					t.Fatal(err)
				}
				svc, err := fc.CoreV1().Services("team-a").Get(ctx, "ci-svc", metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				return svc
			}

			svc := pass(overlayYAML)
			if !equality.Semantic.DeepEqual(svc.Spec, stored.Spec) || !maps.Equal(svc.Annotations, stored.Annotations) ||
				!slices.Equal(svc.Finalizers, stored.Finalizers) {
				t.Errorf("the first pass changed the object: %+v, want %+v", svc, stored)
			}
			if svc.Labels["ours"] != "a" {
				t.Errorf("labels = %v, want the label that the overlay names", svc.Labels)
			}
			for _, e := range svc.ManagedFields {
				if staleEntry(e) {
					t.Errorf("ownership entry %s/%s stays", e.Manager, e.Operation)
				}
			}
			fc.ClearActions()
			pass(overlayYAML)
			if got := verbs(fc.Actions()); !slices.Equal(got, []string{"get", "get"}) {
				t.Errorf("requests of the second pass = %v, want no write", got)
			}

			svc = pass("spec: {type: LoadBalancer}")
			if _, ok := svc.Annotations["ours"]; ok || len(svc.Labels) != 1 {
				t.Errorf("annotations = %v, labels = %v, want ours removed", svc.Annotations, svc.Labels)
			}
			if svc.Annotations["left"] == "" || svc.Annotations["example.test/arn"] != "x" {
				t.Errorf("annotations = %v, want the other values kept", svc.Annotations)
			}

			// A leftover value goes after an overlay names it one time.
			pass("metadata: {annotations: {left: by an earlier overlay}}\nspec: {type: LoadBalancer}")
			svc = pass("spec: {type: LoadBalancer}")
			if _, ok := svc.Annotations["left"]; ok || svc.Annotations["example.test/arn"] != "x" {
				t.Errorf("annotations = %v, want only left removed", svc.Annotations)
			}
		})
	}
}

// TestCreateService_Refusal pins which failures count as a refused update.
func TestCreateService_Refusal(t *testing.T) {
	invalid := apierrors.NewInvalid(serviceGVK.GroupKind(), "ci-svc", nil)
	for name, tc := range map[string]struct {
		exists  bool
		err     error
		refused bool
	}{
		"invalid update":          {true, invalid, true},
		"update that is denied":   {true, apierrors.NewForbidden(serviceGVR.GroupResource(), "ci-svc", errors.New("denied")), true},
		"update that has no time": {true, apierrors.NewTimeoutError("slow", 1), false},
		"invalid create":          {false, invalid, false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			fc := fake.NewClientset()
			c := &ClientsetClient{clientset: fc}
			if tc.exists {
				if err := c.CreateService(ctx, "ci-svc", "team-a", 8080, ""); err != nil {
					t.Fatal(err)
				}
			}
			fc.PrependReactor("patch", "services", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, tc.err })
			err := c.CreateService(ctx, "ci-svc", "team-a", 8080, "metadata: {labels: {a: b}}")
			var refused *refusedUpdateError
			if !errors.Is(err, tc.err) || errors.As(err, &refused) != tc.refused {
				t.Errorf("err = %v (%T), want refused = %v", err, err, tc.refused)
			}
		})
	}
}

// TestReconcileController_RefusedUpdateBlocksNothing pins that a refused update
// of the Service or of the Ingress shows as a condition with the text of the API
// server, that provisioning goes on, and that the next accepted pass clears it.
func TestReconcileController_RefusedUpdateBlocksNothing(t *testing.T) {
	ctx := context.Background()
	client := newTestClientWithBundle()
	client.provisioningDefaults = &v1alpha1.ProvisioningDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: provisioningDefaultsName},
		Spec:       v1alpha1.ProvisioningDefaultsSpec{RootDomain: "example.test"},
	}
	client.serviceErr = &refusedUpdateError{errors.New("spec.clusterIPs[0]: may not change once set")}
	client.ingressErr = &refusedUpdateError{errors.New("spec.tls: " + strings.Repeat("x", 3000))}
	rec := newTestReconciler(client)
	cr := testController("test", "ns1", v1alpha1.ControllerPhaseProvisioning)
	if err := rec.reconcileController(ctx, cr); err != nil {
		t.Fatal(err)
	}
	if len(client.statefulSets) != 1 || len(client.ingressCalls) != 1 {
		t.Errorf("statefulSets = %v, ingress calls = %d, want the pass to go on", client.statefulSets, len(client.ingressCalls))
	}
	want := func(ctype v1alpha1.ControllerConditionType, status metav1.ConditionStatus, message string) {
		t.Helper()
		c := findCondition(cr.Status.Conditions, ctype)
		if c == nil || c.Status != status || !strings.HasPrefix(c.Message, message) || len(c.Message) > reconcileBlockedMessageCap {
			t.Errorf("%s = %+v, want %s with %q", ctype, c, status, message)
		}
	}
	want(v1alpha1.ConditionServiceUpdateRefused, metav1.ConditionTrue, "spec.clusterIPs[0]: may not change once set")
	want(v1alpha1.ConditionIngressUpdateRefused, metav1.ConditionTrue, "spec.tls: ")
	if c := findCondition(cr.Status.Conditions, v1alpha1.ConditionReconcileBlocked); c != nil && c.Status == metav1.ConditionTrue {
		t.Errorf("ReconcileBlocked = %+v", c)
	}

	client.serviceErr, client.ingressErr = nil, nil
	if err := rec.reconcileController(ctx, cr); err != nil {
		t.Fatal(err)
	}
	want(v1alpha1.ConditionServiceUpdateRefused, metav1.ConditionFalse, "")
	want(v1alpha1.ConditionIngressUpdateRefused, metav1.ConditionFalse, "")

	// Another failure keeps its present answer: it blocks the pass.
	client.serviceErr = fmt.Errorf("apply Service: %w", errors.New("no route"))
	if err := rec.reconcileController(ctx, testController("test", "ns1", v1alpha1.ControllerPhaseProvisioning)); err == nil {
		t.Error("a failed Service write must fail the pass")
	}
}

// TestReconcileIngress_FailedReadWritesNothing pins that a failed read of the
// defaults or of the class stops the write. A write without their annotations
// removes them from the live Ingress. An absent class adds nothing.
func TestReconcileIngress_FailedReadWritesNothing(t *testing.T) {
	ctx := context.Background()
	newRec := func() (*Reconciler, *testClient, *v1alpha1.Controller) {
		client := newTestClient()
		client.provisioningDefaults = &v1alpha1.ProvisioningDefaults{
			ObjectMeta: metav1.ObjectMeta{Name: provisioningDefaultsName},
			Spec:       v1alpha1.ProvisioningDefaultsSpec{RootDomain: "example.test", IngressAnnotations: map[string]string{"a": "b"}},
		}
		cr := testController("ci", "ns1", v1alpha1.ControllerPhaseConnected)
		cr.Spec.ClassName = "gone"
		return newTestReconciler(client), client, cr
	}
	for _, gvr := range []schema.GroupVersionResource{provisioningDefaultsGVR, controllerClassGVR} {
		rec, client, cr := newRec()
		client.store.FailAlways("get", gvr, errors.New("etcdserver: request timed out"))
		if err := rec.reconcileIngress(ctx, cr); err == nil {
			t.Errorf("%s: a failed read must fail the Ingress step", gvr.Resource)
		}
		if len(client.ingressCalls) != 0 {
			t.Errorf("%s: ingress calls = %+v, want none", gvr.Resource, client.ingressCalls)
		}
	}
	rec, client, cr := newRec()
	if err := rec.reconcileIngress(ctx, cr); err != nil {
		t.Fatal(err)
	}
	if len(client.ingressCalls) != 1 || client.ingressCalls[0].annotations["a"] != "b" {
		t.Errorf("ingress calls = %+v, want one write with the defaults", client.ingressCalls)
	}
}
