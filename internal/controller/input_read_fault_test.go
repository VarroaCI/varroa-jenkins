package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// objectReadFault fails reads of one resource kind.
type objectReadFault struct {
	crdstore.Backend
	*readFault
	resource string
}

func (s objectReadFault) GetObject(ctx context.Context, gvr schema.GroupVersionResource, name, namespace string) (*unstructured.Unstructured, error) {
	if gvr.Resource == s.resource {
		if err := s.err(); err != nil {
			return nil, err
		}
	}
	return s.Backend.GetObject(ctx, gvr, name, namespace)
}

// pluginSetClient fails reads and writes of the ConfigMaps of a plugin set. An
// absent ConfigMap answers a NotFound error, as the API server does.
type pluginSetClient struct {
	*testClient
	reads, writes *readFault
}

func (c pluginSetClient) GetConfigMap(ctx context.Context, name, namespace string) (map[string]string, error) {
	if err := c.reads.err(); err != nil {
		return nil, err
	}
	if _, ok := c.configMapData[name]; !ok {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, name)
	}
	return c.testClient.GetConfigMap(ctx, name, namespace)
}

func (c pluginSetClient) CreateOrUpdateConfigMapWithOwner(ctx context.Context, name, namespace string, data map[string]string, owner metav1.OwnerReference) error {
	if err := c.writes.err(); err != nil {
		return err
	}
	return c.testClient.CreateOrUpdateConfigMapWithOwner(ctx, name, namespace, data, owner)
}

// TestJenkinsVersionProfileReconciler_FailedRequestKeepsAReadySet pins that a
// failed API request changes no condition of a ready profile and returns an
// error. A profile that was never ready, and a source that does not exist,
// still get PluginSetReady=False.
func TestJenkinsVersionProfileReconciler_FailedRequestKeepsAReadySet(t *testing.T) {
	for _, tc := range []struct {
		name          string
		ready         bool
		reads, writes int
		noSource      bool
		wantReady     metav1.ConditionStatus
		wantErr       bool
	}{
		{name: "source read fails", ready: true, reads: 1, wantReady: metav1.ConditionTrue, wantErr: true},
		{name: "each read fails", ready: true, reads: everyCall, wantReady: metav1.ConditionTrue, wantErr: true},
		{name: "read of the required plugins check fails", ready: true, reads: 2, wantReady: metav1.ConditionTrue},
		{name: "content write fails", ready: true, writes: 1, wantReady: metav1.ConditionTrue, wantErr: true},
		{name: "source read fails before the first set", reads: 1, wantReady: metav1.ConditionFalse},
		{name: "content write fails before the first set", writes: 1, wantReady: metav1.ConditionFalse},
		{name: "source does not exist", ready: true, noSource: true, wantReady: metav1.ConditionFalse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			client := newTestClient()
			client.configMapData = map[string]map[string]string{
				"source": {"plugins.yaml": "plugins:\n  - artifactId: git\n    version: \"5.6.0\"\n"},
			}
			crdstore.MustSeed(client.store, &v1alpha1.JenkinsVersionProfile{
				ObjectMeta: metav1.ObjectMeta{Name: "p1", UID: "u1"},
				Spec: v1alpha1.JenkinsVersionProfileSpec{
					Version:      "2.588",
					PluginSetRef: &v1alpha1.ConfigMapRef{Name: "source"},
					JCasC:        &v1alpha1.VersionJCasC{RequiredPlugins: []string{"git"}},
				},
			})
			faulty := &pluginSetClient{testClient: client, reads: &readFault{}, writes: &readFault{}}
			rec := NewJenkinsVersionProfileReconciler(faulty, client.store, profileReconcilerNamespace, testLogger())
			req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "p1"}}
			pass := func() (*v1alpha1.JenkinsVersionProfile, error) {
				t.Helper()
				_, recErr := rec.Reconcile(ctx, req)
				p, err := crdstore.Get[v1alpha1.JenkinsVersionProfile](ctx, client.store, "p1", "")
				if err != nil {
					t.Fatalf("read the profile: %v", err)
				}
				return p, recErr
			}
			condition := func(p *v1alpha1.JenkinsVersionProfile, typ string) metav1.ConditionStatus {
				for _, c := range p.Status.Conditions {
					if c.Type == typ {
						return c.Status
					}
				}
				return ""
			}
			if tc.ready {
				if p, err := pass(); err != nil || !ProfilePluginSetReady(p) {
					t.Fatalf("setup: error %v, status %+v, want a ready profile", err, p.Status)
				}
			}

			faulty.reads, faulty.writes = &readFault{n: tc.reads}, &readFault{n: tc.writes}
			if tc.noSource {
				delete(client.configMapData, "source")
			}
			p, err := pass()
			if (err != nil) != tc.wantErr {
				t.Fatalf("reconcile error = %v, want an error: %v", err, tc.wantErr)
			}
			if got := condition(p, "PluginSetReady"); got != tc.wantReady {
				t.Fatalf("PluginSetReady = %q, want %q", got, tc.wantReady)
			}
			if tc.wantReady == metav1.ConditionTrue {
				if got := condition(p, "LockJcascMismatch"); got != metav1.ConditionFalse || p.Status.ContentRef == "" {
					t.Fatalf("LockJcascMismatch = %q, contentRef = %q, want both kept", got, p.Status.ContentRef)
				}
			}

			if !tc.noSource {
				faulty.reads, faulty.writes = &readFault{}, &readFault{}
				if p, err := pass(); err != nil || !ProfilePluginSetReady(p) {
					t.Fatalf("after the fault: error %v, status %+v, want a ready profile", err, p.Status)
				}
			}
		})
	}
}

// pinClient fails reads of one ConfigMap of an upgrade target.
type pinClient struct {
	*fakeBroodClient
	*readFault
	configMap string
}

func (c pinClient) GetConfigMap(ctx context.Context, name, namespace string) (map[string]string, error) {
	if name == c.configMap {
		if err := c.err(); err != nil {
			return nil, err
		}
	}
	return c.fakeBroodClient.GetConfigMap(ctx, name, namespace)
}

// TestDispatchLoop_FailedPinReadHoldsTarget pins that a failed read of the
// plugin set, of the bundle, or of its content keeps the target Pending and
// writes nothing, and that the next pass decides from the real pins. The bundle
// pins the version of the profile, which conflicts with the embedded baseline.
func TestDispatchLoop_FailedPinReadHoldsTarget(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configMap string // the ConfigMap whose read fails
		bundle    bool   // the read of the ComposedBundle fails
		pin       string
		want      v1alpha1.BroodTargetState
	}{
		{name: "plugin set, pins match", configMap: profileSetConfigMap, pin: "0.0.1-profile", want: v1alpha1.BroodTargetStateDispatched},
		{name: "bundle content, pins conflict", configMap: "cb1-content", pin: "0.0.2-other", want: v1alpha1.BroodTargetStateFailed},
		{name: "bundle, pins conflict", bundle: true, pin: "0.0.2-other", want: v1alpha1.BroodTargetStateFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ctrl := testCtrl2("ctrl-a", "ns1", v1alpha1.ControllerPhaseConnected)
			ctrl.Spec.Version = "2.588"
			ctrl.Spec.ComposedBundleRef = &v1alpha1.ComposedBundleRef{Name: "cb1"}
			op := heldUpgradeOp()
			rec, fc, _ := newBORec(t, op, ctrl)
			profile := lineProfile("2.588")
			profile.Status = v1alpha1.JenkinsVersionProfileStatus{
				ContentRef: profileSetConfigMap,
				Conditions: []v1alpha1.JenkinsVersionProfileCondition{{Type: "PluginSetReady", Status: metav1.ConditionTrue}},
			}
			crdstore.MustSeed(fc.store, ctrl, profile, &v1alpha1.ComposedBundle{
				ObjectMeta: metav1.ObjectMeta{Name: "cb1", Namespace: "ns1"},
				Status:     v1alpha1.ComposedBundleStatus{ContentRef: "cb1-content"},
			})
			fc.configMaps = map[string]map[string]string{
				key("operator-ns", profileSetConfigMap): {"plugins.yaml": "plugins:\n  - artifactId: git\n    version: 0.0.1-profile\n"},
				key("ns1", "cb1-content"):               {"plugins.yaml": "plugins:\n  - artifactId: git\n    version: " + tc.pin + "\n"},
			}
			fault := &readFault{n: 1}
			if tc.bundle {
				rec.store = objectReadFault{fc.store, fault, "composedbundles"}
			} else {
				rec.resourceClient = pinClient{fc, fault, tc.configMap}
			}

			rec.dispatchLoop(ctx, op, testLogger())
			if fault.calls != 1 {
				t.Fatalf("%d reads, want the one that failed", fault.calls)
			}
			target := &op.Status.Targets[0]
			if target.State != v1alpha1.BroodTargetStatePending || target.DispatchedAt != nil {
				t.Fatalf("target = %+v during the fault, want Pending", target)
			}
			stored, err := crdstore.Get[v1alpha1.Controller](ctx, fc.store, "ctrl-a", "ns1")
			if err != nil {
				t.Fatalf("read the controller: %v", err)
			}
			if _, ok := stored.Annotations[annotationUpgradeRelease]; ok {
				t.Fatal("the held target got a release annotation")
			}

			rec.dispatchLoop(ctx, op, testLogger())
			if target.State != tc.want {
				t.Fatalf("target = %+v after the fault, want %s", target, tc.want)
			}
		})
	}
}

// checksumClient answers the applied plugins checksum of the StatefulSet.
type checksumClient struct {
	*testClient
	*readFault
	applied string
}

func (c checksumClient) GetStatefulSetPluginsChecksum(context.Context, string, string) (string, error) {
	if err := c.err(); err != nil {
		return "", err
	}
	return c.applied, nil
}

// TestReconcile_InputReadFaultBlocksProvisioning pins that a provisioning tick
// writes no StatefulSet when a read of the ProvisioningDefaults or of the
// applied plugins checksum fails, and that the next clean tick uses both.
func TestReconcile_InputReadFaultBlocksProvisioning(t *testing.T) {
	for _, tc := range []struct {
		name               string
		defaults, checksum int
		condition          v1alpha1.ControllerConditionType
		status             metav1.ConditionStatus
	}{
		{"read for the host name fails", 1, 0, v1alpha1.ConditionBundleResolved, metav1.ConditionFalse},
		{"read for the update site fails", 2, 0, v1alpha1.ConditionBundleResolved, metav1.ConditionFalse},
		{"read for the StatefulSet fails", 3, 0, v1alpha1.ConditionReconcileBlocked, metav1.ConditionTrue},
		{"applied checksum read fails", 0, 1, v1alpha1.ConditionReconcileBlocked, metav1.ConditionTrue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, rec, cr := newProfiledController(v1alpha1.ControllerPhaseProvisioning)
			cr.Spec.ReconciliationPolicy = &v1alpha1.ReconciliationPolicy{Mode: v1alpha1.ReconciliationModeManual}
			crdstore.MustSeed(client.store, cr, &v1alpha1.ProvisioningDefaults{
				ObjectMeta: metav1.ObjectMeta{Name: provisioningDefaultsName},
				Spec:       v1alpha1.ProvisioningDefaultsSpec{RootDomain: "example.test", StorageClass: "fast"},
			})
			// The plugin list that the live StatefulSet was built with.
			client.configMapData[controllerPrefix(cr)+"-plugins"] = map[string]string{"plugins.txt": "applied:1.0"}
			setFaults := func(defaults, checksum int) (*readFault, *readFault) {
				d, c := &readFault{n: defaults}, &readFault{n: checksum}
				rec.store = objectReadFault{client.store, d, "provisioningdefaults"}
				rec.client = checksumClient{client, c, "applied"}
				return d, c
			}

			d, c := setFaults(tc.defaults, tc.checksum)
			if _, err := rec.Reconcile(context.Background(), mineRequest); err == nil || !strings.Contains(err.Error(), "etcdserver: request timed out") {
				t.Fatalf("reconcile: %v, want the read error", err)
			}
			if d.calls < tc.defaults || c.calls < tc.checksum {
				t.Fatalf("%d defaults reads and %d checksum reads, so the fault did not happen", d.calls, c.calls)
			}
			if len(client.stsSpecs) != 0 {
				t.Fatalf("the blocked tick wrote %d StatefulSets", len(client.stsSpecs))
			}
			got := findCondition(storedController(t, client).Status.Conditions, tc.condition)
			if got == nil || got.Status != tc.status || !strings.Contains(got.Message, "etcdserver: request timed out") {
				t.Fatalf("%s = %+v, want %s with the cause", tc.condition, got, tc.status)
			}

			setFaults(0, 0)
			if _, err := rec.Reconcile(context.Background(), mineRequest); err != nil {
				t.Fatalf("reconcile after the fault: %v", err)
			}
			if len(client.stsSpecs) != 1 || client.stsSpecs[0].StorageClass != "fast" || client.stsSpecs[0].PluginsChecksum != "applied" {
				t.Fatalf("StatefulSets = %+v, want one with the storage class and the held plugin set", client.stsSpecs)
			}
			if storedController(t, client).Status.PendingPluginRoll == nil {
				t.Fatal("the plugin roll is not pending after the fault")
			}
		})
	}
}

// TestReconcile_DefaultsReadFaultPushesNoDesiredState pins that a Connected
// tick keeps the delivered state when a read of the ProvisioningDefaults
// fails. Without the root domain, the Jenkins URL is empty.
func TestReconcile_DefaultsReadFaultPushesNoDesiredState(t *testing.T) {
	client, rec, cr := newProfiledController(v1alpha1.ControllerPhaseConnected)
	tr := &captureTransport{}
	rec.miteTransport = tr
	crdstore.MustSeed(client.store, &v1alpha1.ProvisioningDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: provisioningDefaultsName},
		Spec:       v1alpha1.ProvisioningDefaultsSpec{RootDomain: "example.test"},
	})
	markDelivered(t, rec, cr)
	pushed := metav1.Now()
	cr.Status.LastDesiredPushAt = &pushed
	crdstore.MustSeed(client.store, cr)

	// Every read of the tick fails in turn, until a tick has no such read.
	for n := 1; ; n++ {
		fault := &readFault{n: n}
		rec.store = objectReadFault{client.store, fault, "provisioningdefaults"}
		if _, err := rec.Reconcile(context.Background(), mineRequest); err != nil {
			t.Fatalf("read %d: reconcile: %v", n, err)
		}
		if tr.lastDesired != nil {
			t.Fatalf("read %d: the tick pushed a desired state", n)
		}
		if got := storedController(t, client).Status.Phase; got != v1alpha1.ControllerPhaseConnected {
			t.Fatalf("read %d: phase = %s, want Connected", n, got)
		}
		if fault.calls < n {
			if n < 3 {
				t.Fatalf("the tick has %d reads, want at least two", fault.calls)
			}
			return
		}
	}
}

// TestHandleRunning_DefaultsReadFaultGivesNoTimeoutVerdict pins that a failed
// read of a 900-second budget does not fail a controller at 10 minutes.
func TestHandleRunning_DefaultsReadFaultGivesNoTimeoutVerdict(t *testing.T) {
	client := newTestClientWithGateBundle()
	client.provisioningDefaults = &v1alpha1.ProvisioningDefaults{
		Spec: v1alpha1.ProvisioningDefaultsSpec{ProvisioningTimeoutSec: 900},
	}
	rec, _ := newTestReconcilerForGate(client)
	rec.store = objectReadFault{client.store, &readFault{n: everyCall}, "provisioningdefaults"}
	cr := runningCtrl("young")
	started := metav1.NewTime(time.Now().Add(-10 * time.Minute))
	cr.Status.ProvisioningStartedAt = &started

	if err := rec.handleRunning(context.Background(), cr); err != nil || cr.Status.Phase != v1alpha1.ControllerPhaseRunning {
		t.Fatalf("phase = %s, error %v, want Running", cr.Status.Phase, err)
	}
	if _, err := rec.currentProvisioningLimits(context.Background()); !errors.Is(err, errDefaultsRead) {
		t.Fatalf("limits error = %v, want a defaults read error", err)
	}
}
