package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller/pluginlock"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// everyCall makes a readFault fail each call.
const everyCall = -1

// readFault fails call n of one read, or each call for everyCall.
type readFault struct{ n, calls int }

func (f *readFault) err() error {
	f.calls++
	if f.n == everyCall || f.n == f.calls {
		return errors.New("etcdserver: request timed out")
	}
	return nil
}

// profileListFault fails lists of the version profiles.
type profileListFault struct {
	crdstore.Backend
	*readFault
}

func (s profileListFault) ListObjects(ctx context.Context, gvr schema.GroupVersionResource, namespace, selector string) ([]unstructured.Unstructured, error) {
	if gvr.Resource == "jenkinsversionprofiles" {
		if err := s.err(); err != nil {
			return nil, err
		}
	}
	return s.Backend.ListObjects(ctx, gvr, namespace, selector)
}

// profileSetConfigMap holds the plugin set of the profile that
// newProfiledController seeds.
const profileSetConfigMap = "p1-pluginset-content"

// profileSetFault fails reads of the plugin set of the profile.
type profileSetFault struct {
	*testClient
	*readFault
}

func (c profileSetFault) GetConfigMap(ctx context.Context, name, namespace string) (map[string]string, error) {
	if name == profileSetConfigMap {
		if err := c.err(); err != nil {
			return nil, err
		}
	}
	return c.testClient.GetConfigMap(ctx, name, namespace)
}

// coreSetOf returns the plugin set that the version of cr resolves to.
func coreSetOf(t *testing.T, rec *Reconciler, cr *v1alpha1.Controller) []pluginlock.PluginEntry {
	t.Helper()
	coreSet, err := rec.coreSetForCr(context.Background(), cr, testLogger())
	if err != nil {
		t.Fatalf("resolve the plugin set: %v", err)
	}
	return coreSet
}

// newProfiledController seeds the controller ns/mine in phase on a version
// line. The ready profile of the line gives another image, another plugin
// set, and other JCasC than the embedded baseline does. The StatefulSet runs
// the image of the profile.
func newProfiledController(phase v1alpha1.ControllerPhase) (*testClient, *Reconciler, *v1alpha1.Controller) {
	client := newTestClientWithBundle()
	client.statusToStore = true
	image := map[string]string{"jenkins": "jenkins/jenkins:2.588.2"}
	client.stsComputedImages, client.stsLiveImages = image, image
	client.profiles["p1"] = &v1alpha1.JenkinsVersionProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "p1"},
		Spec: v1alpha1.JenkinsVersionProfileSpec{
			Version: "2.588", ResolveVersion: "2.588.2",
			JCasC: &v1alpha1.VersionJCasC{Content: "jenkins:\n  numExecutors: 7\n"},
		},
		Status: v1alpha1.JenkinsVersionProfileStatus{
			ContentRef: profileSetConfigMap,
			Conditions: []v1alpha1.JenkinsVersionProfileCondition{{Type: "PluginSetReady", Status: metav1.ConditionTrue}},
		},
	}
	client.configMapData[profileSetConfigMap] = map[string]string{
		"plugins.yaml": "plugins:\n  - artifactId: profile-only\n    version: \"1.0\"\n",
	}
	rec := newTestReconciler(client)
	rec.miteTransport = &captureTransport{}
	cr := idleConnectedController()
	cr.Spec.Hibernation = nil
	cr.Spec.Version = "2.588"
	cr.Status.Phase = phase
	return client, rec, cr
}

// setFaults makes rec fail call list of the profile list and call set of
// the plugin set read. The zero call fails nothing. The test fails when a
// numbered call does not happen.
func setFaults(t *testing.T, rec *Reconciler, client *testClient, list, set int) {
	t.Helper()
	lists, sets := &readFault{n: list}, &readFault{n: set}
	rec.store = profileListFault{client.store, lists}
	rec.client = profileSetFault{client, sets}
	t.Cleanup(func() {
		for name, f := range map[string]*readFault{"profile list": lists, "plugin set read": sets} {
			if f.calls < f.n {
				t.Errorf("%s: %d calls, so call %d did not fail", name, f.calls, f.n)
			}
		}
	})
}

// TestCoreSetForCr_SeparatesAFailedReadFromNoProfile pins which answers of
// the profile and plugin set lookups are errors. No match, a profile that is
// not ready, and an empty set stay the embedded baseline.
func TestCoreSetForCr_SeparatesAFailedReadFromNoProfile(t *testing.T) {
	for _, tc := range []struct {
		name      string
		version   string
		list      int
		notReady  bool
		data      map[string]string // replaces the plugin set ConfigMap
		absent    bool              // removes the plugin set ConfigMap
		wantErr   bool
		wantMatch MatchKind
		wantSet   string // one plugin of the profile, or empty for the baseline
	}{
		{name: "ready profile", version: "2.588", wantMatch: MatchExact, wantSet: "profile-only"},
		{name: "line match", version: "2.588.2", wantMatch: MatchLine, wantSet: "profile-only"},
		{name: "no match", version: "2.999", wantMatch: MatchBaseline},
		{name: "not ready", version: "2.588", notReady: true, absent: true, wantMatch: MatchExact},
		{name: "empty set", version: "2.588", data: map[string]string{"plugins.yaml": "plugins: []\n"}, wantMatch: MatchExact},
		{name: "list fails", version: "2.588", list: everyCall, wantErr: true, wantMatch: MatchBaseline},
		{name: "list fails with no version", version: "", list: everyCall, wantMatch: MatchBaseline},
		{name: "list fails with lts", version: "lts", list: everyCall, wantMatch: MatchBaseline},
		{name: "set absent", version: "2.588", absent: true, wantErr: true, wantMatch: MatchExact},
		{name: "set does not parse", version: "2.588", data: map[string]string{"plugins.yaml": "plugins: {"}, wantErr: true, wantMatch: MatchExact},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, rec, cr := newProfiledController(v1alpha1.ControllerPhaseConnected)
			cr.Spec.Version = tc.version
			if tc.notReady {
				client.profiles["p1"].Status.Conditions[0].Status = metav1.ConditionFalse
				seedClientCRDs(client)
			}
			if tc.data != nil {
				client.configMapData[profileSetConfigMap] = tc.data
			}
			if tc.absent {
				delete(client.configMapData, profileSetConfigMap)
			}
			setFaults(t, rec, client, tc.list, 0)

			_, match, listErr := rec.resolveProfileForCr(context.Background(), cr)
			if match != tc.wantMatch {
				t.Errorf("match = %v, want %v", match, tc.wantMatch)
			}
			if (listErr != nil) != (tc.list != 0 && tc.wantErr) {
				t.Errorf("profile error = %v", listErr)
			}
			set, err := rec.coreSetForCr(context.Background(), cr, testLogger())
			if tc.wantErr {
				if !errors.Is(err, errProfileRead) || set != nil {
					t.Fatalf("set of %d plugins, error %v, want no set and a profile read error", len(set), err)
				}
				return
			}
			if err != nil {
				t.Fatalf("plugin set: %v", err)
			}
			if tc.wantSet != "" {
				if len(set) != 1 || set[0].ArtifactID != tc.wantSet {
					t.Fatalf("set = %+v, want only %s", set, tc.wantSet)
				}
				return
			}
			baseline, _ := pluginlock.Resolve(tc.version)
			if len(set) == 0 || len(set) != len(baseline) {
				t.Fatalf("set of %d plugins, want the embedded baseline of %d", len(set), len(baseline))
			}
		})
	}
}

// TestReconcile_ProfileReadFaultBlocksProvisioning pins that a provisioning
// tick writes no plugin set and no StatefulSet when one of its reads of the
// version profile fails, and that the next clean tick writes both from the
// profile.
func TestReconcile_ProfileReadFaultBlocksProvisioning(t *testing.T) {
	for _, tc := range []struct {
		name      string
		list, set int
	}{
		{"each list fails", everyCall, 0},
		{"first list fails", 1, 0},
		{"second list fails", 2, 0},
		{"each plugin set read fails", 0, everyCall},
		{"first plugin set read fails", 0, 1},
		{"second plugin set read fails", 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, rec, cr := newProfiledController(v1alpha1.ControllerPhaseProvisioning)
			crdstore.MustSeed(client.store, cr)
			pluginsCM := controllerPrefix(cr) + "-plugins"

			setFaults(t, rec, client, tc.list, tc.set)
			if _, err := rec.Reconcile(context.Background(), mineRequest); !errors.Is(err, errProfileRead) {
				t.Fatalf("reconcile: %v, want a profile read error", err)
			}
			if len(client.stsSpecs) != 0 || client.configMapData[pluginsCM] != nil {
				t.Fatalf("the blocked tick wrote %d StatefulSets and plugins %v", len(client.stsSpecs), client.configMapData[pluginsCM])
			}
			got := storedController(t, client)
			c := findCondition(got.Status.Conditions, v1alpha1.ConditionReconcileBlocked)
			if c == nil || c.Status != metav1.ConditionTrue || c.Reason != v1alpha1.ReasonReconcileBlockedVersionProfileUnreadable ||
				!strings.Contains(c.Message, "etcdserver: request timed out") {
				t.Fatalf("ReconcileBlocked = %+v, want True/%s with the cause", c, v1alpha1.ReasonReconcileBlockedVersionProfileUnreadable)
			}

			setFaults(t, rec, client, 0, 0)
			if _, err := rec.Reconcile(context.Background(), mineRequest); err != nil {
				t.Fatalf("reconcile after the fault: %v", err)
			}
			if len(client.stsSpecs) != 1 || client.stsSpecs[0].JenkinsImage != "jenkins/jenkins:2.588.2" {
				t.Fatalf("StatefulSets = %+v, want one on the image of the profile", client.stsSpecs)
			}
			if txt := client.configMapData[pluginsCM]["plugins.txt"]; !strings.Contains(txt, "profile-only:1.0") {
				t.Fatalf("plugins.txt = %q, want the plugin of the profile", txt)
			}
			if c := findCondition(storedController(t, client).Status.Conditions, v1alpha1.ConditionReconcileBlocked); c == nil || c.Status != metav1.ConditionFalse {
				t.Fatalf("ReconcileBlocked = %+v after the fault, want False", c)
			}
		})
	}
}

// TestReconcile_ProfileReadFaultChangesNoConnectedController pins that a
// failed read of the version profile starts no roll, pushes no desired state,
// and raises no approval on a converged controller.
func TestReconcile_ProfileReadFaultChangesNoConnectedController(t *testing.T) {
	for _, mode := range []v1alpha1.ReconciliationMode{
		v1alpha1.ReconciliationModeAutomatic, v1alpha1.ReconciliationModeManual,
	} {
		for _, tc := range []struct {
			name         string
			list, set    int
			bundleFailed bool
		}{
			{"each list fails", everyCall, 0, true},
			{"list of the version roll fails", 1, 0, false},
			{"list of the bundle resolve fails", 2, 0, true},
			{"list of the plugin compare fails", 3, 0, true},
			{"each plugin set read fails", 0, everyCall, true},
			{"plugin set read of the bundle resolve fails", 0, 1, true},
			{"plugin set read of the plugin compare fails", 0, 2, true},
		} {
			t.Run(string(mode)+" "+tc.name, func(t *testing.T) {
				client, rec, cr := newProfiledController(v1alpha1.ControllerPhaseConnected)
				tr := &captureTransport{}
				rec.miteTransport = tr
				cr.Spec.ReconciliationPolicy = &v1alpha1.ReconciliationPolicy{Mode: mode}
				markDelivered(t, rec, cr)
				pushed := metav1.Now()
				cr.Status.LastDesiredPushAt = &pushed
				crdstore.MustSeed(client.store, cr)

				setFaults(t, rec, client, tc.list, tc.set)
				if _, err := rec.Reconcile(context.Background(), mineRequest); err != nil {
					t.Fatalf("reconcile: %v", err)
				}
				got := storedController(t, client)
				if got.Status.Phase != v1alpha1.ControllerPhaseConnected {
					t.Fatalf("phase = %s, want Connected", got.Status.Phase)
				}
				if tr.lastDesired != nil {
					t.Fatal("the tick pushed a desired state")
				}
				if got.Status.PendingRestart != nil || got.Status.PendingPluginRoll != nil {
					t.Fatalf("pending restart = %+v, pending plugin roll = %+v, want none", got.Status.PendingRestart, got.Status.PendingPluginRoll)
				}
				c := findCondition(got.Status.Conditions, v1alpha1.ConditionBundleFailed)
				if failed := c != nil && c.Status == metav1.ConditionTrue && strings.Contains(c.Message, errProfileRead.Error()); failed != tc.bundleFailed {
					t.Fatalf("BundleFailed = %+v, want the profile read error: %v", c, tc.bundleFailed)
				}

				setFaults(t, rec, client, 0, 0)
				if _, err := rec.Reconcile(context.Background(), mineRequest); err != nil {
					t.Fatalf("reconcile after the fault: %v", err)
				}
				if c := findCondition(storedController(t, client).Status.Conditions, v1alpha1.ConditionBundleFailed); c != nil {
					t.Fatalf("BundleFailed = %+v after the fault, want none", c)
				}
			})
		}
	}
}

// TestReconcile_ProfileReadFaultKeepsAPendingPluginRoll pins that an idle
// manual-mode controller keeps its pending plugin roll and stays awake while
// the plugin set of its profile cannot be read. The pod holds the embedded
// baseline, so a fallback to it looks converged.
func TestReconcile_ProfileReadFaultKeepsAPendingPluginRoll(t *testing.T) {
	client, rec, cr := newProfiledController(v1alpha1.ControllerPhaseConnected)
	rec.miteTransport = &idleTransport{captureTransport: &captureTransport{}}
	cr.Spec.Hibernation = &v1alpha1.HibernationSpec{Enabled: true, GracePeriodMinutes: 60}
	cr.Spec.ReconciliationPolicy = &v1alpha1.ReconciliationPolicy{Mode: v1alpha1.ReconciliationModeManual}
	markDelivered(t, rec, cr)
	baseline, _ := pluginlock.Resolve(cr.Spec.Version)
	resolved, _, _, _, err := rec.resolveBundleForController(context.Background(), cr)
	if err != nil {
		t.Fatalf("resolve the bundle: %v", err)
	}
	client.configMapData[controllerPrefix(cr)+"-plugins"] = map[string]string{
		"plugins.txt": strings.Join(managedPluginLines(cr, resolved, baseline), "\n"),
	}
	crdstore.MustSeed(client.store, cr)

	for _, tick := range []struct {
		name      string
		list, set int
	}{
		{"clean", 0, 0},
		{"plugin set unreadable", 0, everyCall},
		{"last plugin set read fails", 0, 2},
		{"profiles unreadable", everyCall, 0},
	} {
		setFaults(t, rec, client, tick.list, tick.set)
		if _, err := rec.Reconcile(context.Background(), mineRequest); err != nil {
			t.Fatalf("%s: reconcile: %v", tick.name, err)
		}
		got := storedController(t, client)
		if got.Status.PendingPluginRoll == nil || got.Status.Hibernated {
			t.Fatalf("%s: pending plugin roll = %+v, hibernated = %v, want a kept roll and an awake controller",
				tick.name, got.Status.PendingPluginRoll, got.Status.Hibernated)
		}
	}
}

// TestReconcileVersionRoll_ProfileReadFaultHoldsTheRoll pins that no failed
// list lets a version roll pass a gate, and that the gate that cannot read
// the profile keeps the verdict of the last clean pass.
func TestReconcileVersionRoll_ProfileReadFaultHoldsTheRoll(t *testing.T) {
	for _, tc := range []struct {
		name       string
		list       int
		wantReason string
	}{
		{"desired image", 1, "SENTINEL"},
		{"core compatibility gate", 2, "VersionRollHeld"},
		{"upgrade policy gate", 3, "UpgradePending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, rec, cr := newProfiledController(v1alpha1.ControllerPhaseConnected)
			old := map[string]string{"jenkins": "jenkins/jenkins:2.588.1"}
			client.stsComputedImages, client.stsLiveImages = old, old
			for _, typ := range []v1alpha1.ControllerConditionType{v1alpha1.ConditionVersionRollPending, v1alpha1.ConditionVersionUpgradeBlocked} {
				cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
					Type: typ, Status: metav1.ConditionTrue, Reason: "SENTINEL",
				})
			}
			setFaults(t, rec, client, tc.list, 0)

			if rec.reconcileVersionRoll(context.Background(), cr) || cr.Status.Phase != v1alpha1.ControllerPhaseConnected {
				t.Fatalf("the roll started, phase = %s", cr.Status.Phase)
			}
			if c := findCondition(cr.Status.Conditions, v1alpha1.ConditionVersionRollPending); c.Status != metav1.ConditionTrue || c.Reason != tc.wantReason {
				t.Errorf("VersionRollPending = %+v, want True/%s", c, tc.wantReason)
			}
			if tc.list < 3 {
				if c := findCondition(cr.Status.Conditions, v1alpha1.ConditionVersionUpgradeBlocked); c.Reason != "SENTINEL" {
					t.Errorf("VersionUpgradeBlocked = %+v, want it untouched", c)
				}
			}
			setFaults(t, rec, client, 0, 0)
			if !rec.reconcileVersionRoll(context.Background(), cr) {
				t.Error("the roll did not start after the fault")
			}
		})
	}
}

// TestReconcile_ProfileReadFaultGivesNoPluginRollVerdict pins that a Running
// tick leaves a recorded plugin roll failure as it is while the version
// profile cannot be read.
func TestReconcile_ProfileReadFaultGivesNoPluginRollVerdict(t *testing.T) {
	for _, tc := range []struct {
		name      string
		list, set int
	}{
		{"list of the bundle resolve fails", 2, 0},
		{"list of the check fails", 3, 0},
		{"each plugin set read fails", 0, everyCall},
		{"plugin set read of the check fails", 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, rec, cr := newProfiledController(v1alpha1.ControllerPhaseRunning)
			// A connected mite moves the pass on to the Connected handler,
			// which runs the check again.
			rec.miteTransport = newMemTransport()
			cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
				Type: v1alpha1.ConditionPluginRollFailed, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonPluginRollFailed,
			})
			crdstore.MustSeed(client.store, cr)
			verdict := func() metav1.ConditionStatus {
				t.Helper()
				if _, err := rec.Reconcile(context.Background(), mineRequest); err != nil {
					t.Fatalf("reconcile: %v", err)
				}
				return findCondition(storedController(t, client).Status.Conditions, v1alpha1.ConditionPluginRollFailed).Status
			}

			setFaults(t, rec, client, tc.list, tc.set)
			if got := verdict(); got != metav1.ConditionTrue {
				t.Fatalf("PluginRollFailed = %s during the fault, want True", got)
			}
			setFaults(t, rec, client, 0, 0)
			if got := verdict(); got != metav1.ConditionFalse {
				t.Fatalf("PluginRollFailed = %s after the fault, want False", got)
			}
		})
	}
}
