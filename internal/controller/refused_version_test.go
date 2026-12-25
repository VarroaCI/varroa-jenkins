package controller

import (
	"context"
	"maps"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller/cells"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// The version and the images of a controller that an earlier release built.
const (
	belowFloorVersion = "2.555.3"
	oldJenkinsImage   = "jenkins/jenkins:2.555.3"
	oldMiteImage      = "example/mite:earlier-release"
)

// raiseFloor gives the controller the state of a release that raised the
// supported floor: an earlier release built the pod, and the present release
// has another mite image.
func (s *approvedStart) raiseFloor() {
	s.t.Helper()
	live := s.client.liveSpec()
	live.JenkinsImage, live.MiteImage = oldJenkinsImage, oldMiteImage
	s.update(func(cr *v1alpha1.Controller) { cr.Spec.Version = belowFloorVersion })
}

// podInputs is all that decides what a new pod runs.
type podInputs struct {
	writes        int
	spec          StatefulSetSpec
	seed, plugins map[string]string
}

func (s *approvedStart) podInputs() podInputs {
	return podInputs{
		writes:  len(s.client.stsSpecs),
		spec:    *s.client.liveSpec(),
		seed:    maps.Clone(s.seed()),
		plugins: maps.Clone(s.client.configMapData[testPrefixFor("mine")+"-plugins"]),
	}
}

// checkRunsUnchanged fails unless the pod inputs are the ones of before, the
// controller stays Connected over more ticks, and the status names the refusal.
func (s *approvedStart) checkRunsUnchanged(before podInputs, reason string) {
	s.t.Helper()
	for range 4 {
		if got := s.get().Status.Phase; got != v1alpha1.ControllerPhaseConnected {
			s.t.Fatalf("phase = %s, want Connected on each tick", got)
		}
		s.tick()
	}
	after := s.podInputs()
	if after.writes != before.writes || after.spec.JenkinsImage != before.spec.JenkinsImage || after.spec.MiteImage != before.spec.MiteImage {
		s.t.Errorf("StatefulSet writes = %d with %s and %s, want %d with %s and %s", after.writes, after.spec.JenkinsImage,
			after.spec.MiteImage, before.writes, before.spec.JenkinsImage, before.spec.MiteImage)
	}
	if !maps.Equal(after.plugins, before.plugins) {
		s.t.Errorf("plugin list = %v, want %v", after.plugins, before.plugins)
	}
	if s.client.stsReplicas[testPrefixFor("mine")] != 1 {
		s.t.Error("the StatefulSet is not scaled up")
	}
	c := findCondition(s.get().Status.Conditions, v1alpha1.ConditionVersionUpgradeBlocked)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != reason {
		s.t.Errorf("VersionUpgradeBlocked = %+v, want True/%s", c, reason)
	}
	if c := findCondition(s.get().Status.Conditions, v1alpha1.ConditionMiteSpecRollPending); c != nil && c.Status == metav1.ConditionTrue {
		s.t.Errorf("MiteSpecRollPending = %+v, want no roll that never ends", c)
	}
}

// TestReconcile_RefusedVersionStartsThePodThatRanBefore pins that a start of
// a controller whose version the core-compat gate refuses runs the pod of
// before the sleep, whole: the Jenkins image, the mite image, the plugin list,
// and the seed.
func TestReconcile_RefusedVersionStartsThePodThatRanBefore(t *testing.T) {
	older, _ := baselineVersions(t)
	refuse := map[string]struct {
		change func(s *approvedStart)
		reason string
	}{
		"floor raised": {(*approvedStart).raiseFloor, v1alpha1.ReasonCoreBelowSupportedFloor},
		"version set to a refused one": {func(s *approvedStart) {
			s.update(func(cr *v1alpha1.Controller) { cr.Spec.Version = older })
		}, v1alpha1.ReasonCoreOlderThanPluginBaseline},
	}
	starts := map[string]func(s *approvedStart, refuse func()){
		"wake": (*approvedStart).sleepAndWake,
		"power on": func(s *approvedStart, refuse func()) {
			s.update(func(cr *v1alpha1.Controller) { cr.Spec.PowerState = "Stopped" })
			s.tick()
			refuse()
			s.update(func(cr *v1alpha1.Controller) { cr.Spec.PowerState = "Running" })
			s.tr.epoch++
			s.toConnected()
		},
		"wake with a reprovision request": func(s *approvedStart, refuse func()) {
			s.sleepAndWake(func() {
				refuse()
				s.update(func(cr *v1alpha1.Controller) {
					cr.Annotations = map[string]string{annotationForceReprovision: "now"}
				})
			})
		},
	}
	for cause, r := range refuse {
		for start, run := range starts {
			for _, mode := range []v1alpha1.ReconciliationMode{v1alpha1.ReconciliationModeAutomatic, v1alpha1.ReconciliationModeManual} {
				t.Run(cause+"/"+start+"/"+string(mode), func(t *testing.T) {
					s := newApprovedStart(t, mode)
					var before podInputs
					run(s, func() {
						r.change(s)
						before = s.podInputs()
					})
					if s.client.startCalls != 1 {
						t.Errorf("scale-ups = %d, want 1", s.client.startCalls)
					}
					s.checkRunsUnchanged(before, r.reason)
				})
			}
		}
	}
}

// TestReconcile_RefusedVersionKeepsTheRunningPod pins that a release that
// raises the floor does not take a running controller out of Connected, and
// that the controller rolls once its version is accepted.
func TestReconcile_RefusedVersionKeepsTheRunningPod(t *testing.T) {
	s := newApprovedStart(t, v1alpha1.ReconciliationModeAutomatic)
	s.raiseFloor()
	// A plugin change of the bundle waits too.
	s.setBundle("approved", "waiting-plugin")
	before := s.podInputs()
	s.toConnected()
	s.update(func(cr *v1alpha1.Controller) {
		cr.Annotations = map[string]string{annotationForceReprovision: "now"}
	})
	s.toConnected()
	s.toConnected()
	s.checkRunsUnchanged(before, v1alpha1.ReasonCoreBelowSupportedFloor)
	if s.client.startCalls != 0 {
		t.Errorf("scale-ups = %d, want 0 for a running pod", s.client.startCalls)
	}

	_, safe := baselineVersions(t)
	s.update(func(cr *v1alpha1.Controller) { cr.Spec.Version = safe })
	s.tick()
	s.toConnected()
	live := s.client.liveSpec()
	if live.JenkinsImage == oldJenkinsImage || live.MiteImage == oldMiteImage {
		t.Errorf("images = %s and %s, want the present ones after the correction", live.JenkinsImage, live.MiteImage)
	}
	s.checkPod("approved", true)
	if versionRefused(s.get()) {
		t.Error("VersionUpgradeBlocked is True after the correction")
	}
}

// TestReconcile_RefusedVersionWithNoStatefulSetStartsNothing pins that the
// gate still refuses a pod that never ran.
func TestReconcile_RefusedVersionWithNoStatefulSetStartsNothing(t *testing.T) {
	client := newTestClientWithBundle()
	cr := testController("mine", "ns", v1alpha1.ControllerPhaseProvisioning)
	cr.Spec.Version = belowFloorVersion
	if err := newTestReconciler(client).handleProvisioning(context.Background(), cr); err == nil {
		t.Fatal("provisioning passed, want the refusal")
	}
	if len(client.stsSpecs) != 0 || client.startCalls != 0 || cr.Status.Phase != v1alpha1.ControllerPhaseProvisioning {
		t.Fatalf("StatefulSet writes = %d, scale-ups = %d, phase = %s, want no pod in Provisioning",
			len(client.stsSpecs), client.startCalls, cr.Status.Phase)
	}
}

// TestReconcile_RefusedVersionStartLosesToAPowerOff pins that a start whose
// StatefulSet changed after the read scales nothing up.
func TestReconcile_RefusedVersionStartLosesToAPowerOff(t *testing.T) {
	s := newApprovedStart(t, v1alpha1.ReconciliationModeAutomatic)
	name := testPrefixFor("mine")
	s.raiseFloor()
	s.client.stsReplicas[name] = 0
	s.client.afterStartFence = func() { s.client.stsRV[name]++ }
	s.update(func(cr *v1alpha1.Controller) { cr.Status.Phase = v1alpha1.ControllerPhaseProvisioning })
	_, _ = s.rec.Reconcile(context.Background(), mineRequest)
	if s.client.startCalls != 1 || s.client.stsReplicas[name] != 0 {
		t.Fatalf("fence calls = %d, replicas = %d, want 1 and 0", s.client.startCalls, s.client.stsReplicas[name])
	}
}

// TestHandleProvisioning_RefusedVersionStartsACellUnchanged pins that a cell
// at 0 follows the same rule as a dedicated controller.
func TestHandleProvisioning_RefusedVersionStartsACellUnchanged(t *testing.T) {
	client := newTestClientWithBundle()
	client.stsFromSpec = true
	client.existingSecrets[cells.PoolSecretName(cellSecretsTestPool)] = completePoolStore(t)
	cr := poolCellFor()
	rec := poolCellReconciler(client, cr)
	if err := rec.handleProvisioning(context.Background(), cr); err != nil {
		t.Fatalf("first provisioning pass: %v", err)
	}
	writes := len(client.stsSpecs)
	client.stsReplicas[controllerPrefix(cr)] = 0
	cr.Status.Phase = v1alpha1.ControllerPhaseProvisioning
	cr.Spec.Version = belowFloorVersion
	if err := rec.handleProvisioning(context.Background(), cr); err != nil {
		t.Fatalf("start: %v", err)
	}
	if client.stsReplicas[controllerPrefix(cr)] != 1 || len(client.stsSpecs) != writes {
		t.Fatalf("replicas = %d, StatefulSet writes = %d, want 1 and %d", client.stsReplicas[controllerPrefix(cr)], len(client.stsSpecs), writes)
	}
	if cr.Status.Phase != v1alpha1.ControllerPhaseRunning || !versionRefused(cr) {
		t.Fatalf("phase = %s, refused = %v, want Running and the refusal", cr.Status.Phase, versionRefused(cr))
	}
}

// TestBroodOperation_RefusedVersionFailsAPodChange pins that Connected is no
// success of an upgrade or a reprovision while the version is refused, and
// that the target names the cause.
func TestBroodOperation_RefusedVersionFailsAPodChange(t *testing.T) {
	const message = "core 2.570 is below the supported floor"
	refused := func() *v1alpha1.Controller {
		cr := testCtrl2("ctrl-a", "ns1", v1alpha1.ControllerPhaseConnected)
		cr.Spec.Version = "2.570"
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type: v1alpha1.ConditionVersionUpgradeBlocked, Status: metav1.ConditionTrue,
			Reason: v1alpha1.ReasonCoreBelowSupportedFloor, Message: message,
		})
		return cr
	}
	check := func(t *testing.T, target *v1alpha1.BroodTargetStatus, want v1alpha1.BroodTargetState) {
		t.Helper()
		reason := ""
		if want == v1alpha1.BroodTargetStateFailed {
			reason = "version refused: " + message
		}
		if target.State != want || target.Reason != reason || target.FinishedAt == nil {
			t.Errorf("target = %s %q, finished %v, want %s %q with a finish time",
				target.State, target.Reason, target.FinishedAt, want, reason)
		}
	}

	for verb, c := range map[v1alpha1.BroodVerb]struct {
		marker string
		want   v1alpha1.BroodTargetState
	}{
		v1alpha1.BroodVerbReprovision: {reprovisionLeftMarker, v1alpha1.BroodTargetStateFailed},
		v1alpha1.BroodVerbUpgrade:     {upgradeReleasedMarker, v1alpha1.BroodTargetStateFailed},
		v1alpha1.BroodVerbStart:       {"", v1alpha1.BroodTargetStateSucceeded},
	} {
		t.Run("completion/"+string(verb), func(t *testing.T) {
			rec, _, _ := newBORec(t)
			target := &v1alpha1.BroodTargetStatus{
				Namespace: "ns1", Name: "ctrl-a", State: v1alpha1.BroodTargetStateDispatched,
				DispatchedAt: &metav1.Time{Time: frozenNow}, Reason: c.marker,
			}
			rec.evaluateDispatchedTarget(context.Background(), upgradeDispatchOp(nil), target, refused(), verb, broodVerbTimeouts[verb], frozenNow)
			check(t, target, c.want)
		})
	}

	// The pod already runs the image that the refused version resolves to.
	t.Run("dispatch/release", func(t *testing.T) {
		cr, op := refused(), upgradeDispatchOp(&v1alpha1.BroodUpgradeAction{})
		rec, fc, _ := newBORec(t, op, cr)
		crdstore.MustSeed(fc.store, cr)
		crdstore.MustSeed(fc.store, lineProfile("2.570"))
		fc.statefulSetImages = map[string]statefulSetImagesFixture{
			key("ns1", controllerPrefix(cr)): {live: map[string]string{"jenkins": "jenkins/jenkins:2.570"}},
		}
		target := &v1alpha1.BroodTargetStatus{Namespace: "ns1", Name: "ctrl-a"}
		if err := rec.dispatchTarget(context.Background(), op, target); err != nil {
			t.Fatalf("dispatchTarget: %v", err)
		}
		check(t, target, v1alpha1.BroodTargetStateFailed)
	})
	t.Run("dispatch/move to another version", func(t *testing.T) {
		version := "2.580"
		cr, op := refused(), upgradeDispatchOp(&v1alpha1.BroodUpgradeAction{TargetVersion: &version})
		rec, fc, _ := newBORec(t, op, cr)
		crdstore.MustSeed(fc.store, cr)
		crdstore.MustSeed(fc.store, lineProfile(version))
		target := &v1alpha1.BroodTargetStatus{Namespace: "ns1", Name: "ctrl-a"}
		if err := rec.dispatchTarget(context.Background(), op, target); err != nil {
			t.Fatalf("dispatchTarget: %v", err)
		}
		if target.State == v1alpha1.BroodTargetStateFailed || len(fc.ssaApplies) != 1 {
			t.Errorf("target = %s %q, version writes = %d, want the move dispatched", target.State, target.Reason, len(fc.ssaApplies))
		}
	})
}
