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
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// rolloutGate closes and opens one rollout gate of the controller ns/mine.
type rolloutGate struct {
	shut, open func(s *approvedStart)
	condition  v1alpha1.ControllerConditionType
}

var rolloutGates = map[string]rolloutGate{
	"pause": {
		shut:      func(s *approvedStart) { s.pause("true") },
		open:      func(s *approvedStart) { s.pause("") },
		condition: v1alpha1.ConditionRolloutPaused,
	},
	"wave": {
		shut: func(s *approvedStart) {
			s.update(func(cr *v1alpha1.Controller) { cr.Spec.ReconciliationPolicy.RolloutWave = 1 })
			s.canary("version-1")
		},
		open:      func(s *approvedStart) { s.canary(s.target()) },
		condition: v1alpha1.ConditionRolloutBlocked,
	},
}

// newRolloutStart answers a controller that runs bundle version-1.
func newRolloutStart(t *testing.T, mode v1alpha1.ReconciliationMode) *approvedStart {
	t.Helper()
	s := newApprovedStart(t, mode)
	// The live pod runs the RBAC document that newApprovedStart stored.
	s.client.stsSpecs[len(s.client.stsSpecs)-1].CascContentHash = cascContentHash(s.seed())
	s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Status.ResolvedHash = "version-1" })
	s.tick()
	if got := s.get().Status.AppliedBundleHash; got != "version-1" {
		t.Fatalf("appliedBundleHash = %q, want version-1", got)
	}
	return s
}

func (s *approvedStart) bundle() *v1alpha1.ComposedBundle {
	s.t.Helper()
	ref := s.rec.effectiveBundleRef(s.get())
	cb, err := s.rec.getComposedBundle(context.Background(), ref.Name, ref.Namespace)
	if err != nil {
		s.t.Fatalf("get bundle: %v", err)
	}
	return cb
}

func (s *approvedStart) updateBundle(change func(*v1alpha1.ComposedBundle)) {
	s.t.Helper()
	cb := s.bundle()
	change(cb)
	crdstore.MustSeed(s.client.store, cb)
}

func (s *approvedStart) target() string { return s.bundle().Status.ResolvedHash }

func (s *approvedStart) pause(value string) {
	s.t.Helper()
	s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Annotations = map[string]string{rolloutPausedAnno: value} })
}

// canary stores a healthy wave-0 sibling on a bundle version.
func (s *approvedStart) canary(version string) {
	s.t.Helper()
	sib := freshSib("canary", 0, version, true)
	sib.Spec.ComposedBundleRef = s.get().Spec.ComposedBundleRef
	crdstore.MustSeed(s.client.store, sib)
}

// publish stores a new bundle version that adds the plugin "waiting-plugin".
func (s *approvedStart) publish(version, message string) {
	s.t.Helper()
	s.setBundle(message, "waiting-plugin")
	s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Status.ResolvedHash = version })
}

func (s *approvedStart) conditionTrue(ctype v1alpha1.ControllerConditionType) bool {
	c := findCondition(s.get().Status.Conditions, ctype)
	return c != nil && c.Status == metav1.ConditionTrue
}

// checkHeld fails unless the controller is Connected on version-1 and the
// status names the gate as the one reason of the wait.
func (s *approvedStart) checkHeld(gate rolloutGate, sends int) {
	s.t.Helper()
	s.checkPod("approved", false)
	st := s.get().Status
	if st.Phase != v1alpha1.ControllerPhaseConnected || st.AppliedBundleHash != "version-1" {
		s.t.Errorf("phase = %s, appliedBundleHash = %q, want Connected on version-1", st.Phase, st.AppliedBundleHash)
	}
	if s.tr.sends != sends {
		s.t.Errorf("sends = %d, want %d: a held version is not pushed", s.tr.sends, sends)
	}
	for key, pushedKey := range cascPushedDocs {
		if _, ok := s.seed()[pushedKey]; ok {
			s.t.Errorf("the seed stores a pushed %s, but the held version was not delivered", key)
		}
	}
	for _, ctype := range []v1alpha1.ControllerConditionType{v1alpha1.ConditionRolloutPaused, v1alpha1.ConditionRolloutBlocked} {
		if got, want := s.conditionTrue(ctype), ctype == gate.condition; got != want {
			s.t.Errorf("%s = %v, want %v", ctype, got, want)
		}
	}
	if st.Rollout == nil || st.Rollout.TargetBundleHash != s.target() {
		s.t.Errorf("status.rollout = %+v, want the target version", st.Rollout)
	}
	if st.PendingPluginRoll != nil || s.rollPending() {
		s.t.Errorf("pendingPluginRoll = %+v, condition = %v, want none: an approval cannot end the hold", st.PendingPluginRoll, s.rollPending())
	}
	if !s.conditionTrue(v1alpha1.ConditionPluginInstallRequired) {
		s.t.Error("PluginInstallRequired is not True, but the pod lacks a plugin of the target version")
	}
}

// checkApplied fails unless the controller runs the whole target version and
// shows no hold.
func (s *approvedStart) checkApplied(message string) {
	s.t.Helper()
	s.checkPod(message, true)
	st := s.get().Status
	if st.AppliedBundleHash != s.target() {
		s.t.Errorf("appliedBundleHash = %q, want %q", st.AppliedBundleHash, s.target())
	}
	if st.Rollout != nil || s.conditionTrue(v1alpha1.ConditionRolloutPaused) || s.conditionTrue(v1alpha1.ConditionRolloutBlocked) {
		s.t.Errorf("status.rollout = %+v, want no hold: %+v", st.Rollout, st.Conditions)
	}
}

// TestReconcile_RolloutGateHoldsTheWholeVersion pins that a rollout pause and
// an earlier wave hold the JCasC and the plugins of a bundle version, awake
// and at each kind of pod start, and that the whole version applies after the
// gate opens.
func TestReconcile_RolloutGateHoldsTheWholeVersion(t *testing.T) {
	publish := func(s *approvedStart) { s.publish("version-2", "waiting") }
	starts := map[string]func(s *approvedStart){
		"awake": func(s *approvedStart) {
			publish(s)
			s.tick()
			s.tick()
		},
		"wake": func(s *approvedStart) { s.sleepAndWake(func() { publish(s) }) },
		"power on": func(s *approvedStart) {
			s.update(func(cr *v1alpha1.Controller) { cr.Spec.PowerState = "Stopped" })
			s.tick()
			publish(s)
			s.update(func(cr *v1alpha1.Controller) { cr.Spec.PowerState = "Running" })
			s.tr.epoch++
			s.toConnected()
		},
		"mite image change": func(s *approvedStart) {
			publish(s)
			s.tick()
			s.update(func(cr *v1alpha1.Controller) { cr.Spec.MiteSpec = &v1alpha1.MiteSpec{Image: "example/mite:next"} })
			s.tr.epoch++
			s.toConnected()
			if got := s.client.liveSpec().MiteImage; got != "example/mite:next" {
				s.t.Fatalf("mite image = %q, want the pod roll", got)
			}
		},
	}
	for gateName, gate := range rolloutGates {
		for startName, start := range starts {
			t.Run(gateName+"/"+startName, func(t *testing.T) {
				s := newRolloutStart(t, v1alpha1.ReconciliationModeAutomatic)
				gate.shut(s)
				sends := s.tr.sends
				start(s)
				s.checkHeld(gate, sends)
				if got := s.seed()[cascSeedRBACKey]; got != approvedRBAC {
					t.Errorf("rbac.yaml = %q, want the one that the controller runs", got)
				}

				gate.open(s)
				s.tick()
				s.tr.epoch++
				s.toConnected()
				if s.tr.sends == sends {
					t.Fatal("the opened gate pushed no desired state")
				}
				s.apply()
				s.checkApplied("waiting")
			})
		}
	}
}

// TestReconcile_RolloutGateHoldsAPluginOnlyVersion pins that a version that
// changes only a plugin does not count as applied while a gate holds it, and
// that a new mite still gets the state that it had.
func TestReconcile_RolloutGateHoldsAPluginOnlyVersion(t *testing.T) {
	for name, gate := range rolloutGates {
		t.Run(name, func(t *testing.T) {
			s := newRolloutStart(t, v1alpha1.ReconciliationModeAutomatic)
			gate.shut(s)
			sends := s.tr.sends
			s.publish("version-2", "approved")
			for range 3 {
				s.tick()
			}
			s.checkHeld(gate, sends)

			s.sleepAndWake(func() {})
			s.checkHeld(gate, sends+1)
			if s.tr.lastDesired.DesiredStateHash != s.tr.applied.DesiredStateHash {
				t.Error("the new mite got another desired state than the one that it had")
			}

			gate.open(s)
			s.tick()
			s.tr.epoch++
			s.toConnected()
			s.checkApplied("approved")
		})
	}
}

// TestReconcile_PauseKeepsAPluginApproval pins that a pause rolls no approved
// plugin change, awake or at a pod start, and that the approval still counts
// after the pause. The JCasC change then still waits for its own approval.
func TestReconcile_PauseKeepsAPluginApproval(t *testing.T) {
	gate := rolloutGates["pause"]
	s := newRolloutStart(t, v1alpha1.ReconciliationModeManual)
	s.publish("version-2", "waiting")
	s.tick()
	s.checkWaiting()
	s.approve("plugin-roll")
	gate.shut(s)
	sends := s.tr.sends
	s.tick()
	s.checkHeld(gate, sends)
	s.sleepAndWake(func() {})
	s.checkHeld(gate, sends)

	gate.open(s)
	s.tick()
	s.tr.epoch++
	s.toConnected()
	s.checkPod("approved", true)
	st := s.get().Status
	if st.ApprovedPluginRollChecksum != "" || st.PendingRestart == nil || st.Rollout != nil {
		t.Errorf("approved checksum = %q, pendingRestart = %+v, rollout = %+v, want only the JCasC change to wait",
			st.ApprovedPluginRollChecksum, st.PendingRestart, st.Rollout)
	}
}

// TestReconcile_PluginApprovalCountsAfterAHold pins that an approval of a
// plugin roll during a rollout hold succeeds, rolls nothing while the gate is
// shut, and needs no repeat after the gate opens.
func TestReconcile_PluginApprovalCountsAfterAHold(t *testing.T) {
	for _, tc := range []struct {
		gate string
		mode v1alpha1.ReconciliationMode
	}{
		{"pause", v1alpha1.ReconciliationModeManual},
		{"pause", v1alpha1.ReconciliationModeIdle},
		{"wave", v1alpha1.ReconciliationModeIdle},
	} {
		for _, when := range []string{"awake", "asleep"} {
			t.Run(tc.gate+"/"+string(tc.mode)+"/"+when, func(t *testing.T) {
				gate := rolloutGates[tc.gate]
				s := newRolloutStart(t, tc.mode)
				gate.shut(s)
				if when == "asleep" {
					s.sleepAndWake(func() { s.publish("version-2", "approved") })
				} else {
					s.publish("version-2", "approved")
					s.tick()
				}
				if s.get().Status.PendingPluginRoll == nil {
					t.Fatal("no plugin roll waits for an approval")
				}
				s.approve("plugin-roll")
				sends := s.tr.sends
				s.tick()
				s.tick()
				s.checkHeld(gate, sends)

				gate.open(s)
				s.tick()
				s.tr.epoch++
				s.toConnected()
				s.checkApplied("approved")
			})
		}
	}
}

// TestReconcile_HeldPodStartIgnoresAPinConflict pins that a pin of the held
// version that conflicts with the version profile does not block a wake, and
// that it blocks the pod start after the gate opens.
func TestReconcile_HeldPodStartIgnoresAPinConflict(t *testing.T) {
	for name, gate := range rolloutGates {
		t.Run(name, func(t *testing.T) {
			s := newRolloutStart(t, v1alpha1.ReconciliationModeAutomatic)
			core, err := s.rec.coreSetForCr(context.Background(), s.get(), s.rec.Logger)
			if err != nil || len(core) == 0 {
				t.Fatalf("core set = %d plugins, %v", len(core), err)
			}
			gate.shut(s)
			sends, list := s.tr.sends, s.pluginList()
			s.sleepAndWake(func() {
				s.setBundle("waiting", core[0].ArtifactID)
				s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Status.ResolvedHash = "version-2" })
			})
			s.checkPod("approved", false)
			if s.tr.sends != sends || !s.conditionTrue(gate.condition) {
				t.Errorf("sends = %d, want %d and %s", s.tr.sends, sends, gate.condition)
			}
			if s.pluginList() != list || !s.conditionTrue(v1alpha1.ConditionPluginConflict) {
				t.Error("want the installed plugin list and a visible conflict")
			}

			gate.open(s)
			s.update(func(cr *v1alpha1.Controller) { cr.Status.Phase = v1alpha1.ControllerPhaseProvisioning })
			if _, err := s.rec.Reconcile(context.Background(), mineRequest); err == nil || !strings.Contains(err.Error(), "plugin version conflict") {
				t.Fatalf("reconcile error = %v, want the conflict", err)
			}
			s.checkPod("approved", false)
		})
	}
}

// TestReconcile_ReprovisionPassesTheRolloutGates pins that an explicit
// reprovision applies the whole held version, awake and at the next wake. The
// Connected pass consumes the request, and the provisioning passes that
// follow still honor it.
func TestReconcile_ReprovisionPassesTheRolloutGates(t *testing.T) {
	request := func(s *approvedStart) {
		s.t.Helper()
		if err := s.rec.ReprovisionAction(context.Background(), "ns", "mine"); err != nil {
			s.t.Fatalf("reprovision: %v", err)
		}
	}
	// The new pod gets the items with the first push. The next version waits.
	checkPushed := func(s *approvedStart) {
		s.t.Helper()
		if got := s.tr.lastDesired.JcascYaml; !strings.Contains(got, "waiting") {
			s.t.Fatalf("the last push = %q, want the version of the new pod", got)
		}
		s.apply()
		s.checkApplied("waiting")
		sends := s.tr.sends
		s.setBundle("later", "waiting-plugin")
		s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Status.ResolvedHash = "version-later" })
		s.tick()
		if s.tr.sends != sends || s.get().Status.Rollout == nil {
			s.t.Errorf("sends = %d, want %d: the request does not cover a later version", s.tr.sends, sends)
		}
	}
	for name, gate := range rolloutGates {
		t.Run(name+"/awake", func(t *testing.T) {
			s := newRolloutStart(t, v1alpha1.ReconciliationModeAutomatic)
			gate.shut(s)
			s.publish("version-2", "waiting")
			s.tick()
			request(s)
			s.tr.epoch++
			s.tick()
			s.toConnected()
			s.checkPod("waiting", true)
			checkPushed(s)

			// A later pod start for another cause is not on request.
			s.publish("version-3", "approved")
			s.update(func(cr *v1alpha1.Controller) { cr.Spec.MiteSpec = &v1alpha1.MiteSpec{Image: "example/mite:next"} })
			s.toConnected()
			s.checkPod("waiting", true)
		})
		t.Run(name+"/asleep", func(t *testing.T) {
			s := newRolloutStart(t, v1alpha1.ReconciliationModeAutomatic)
			gate.shut(s)
			s.sleepAndWake(func() {
				s.publish("version-2", "waiting")
				request(s)
			})
			s.checkPod("waiting", true)
			checkPushed(s)
		})
	}
}

// TestReconcile_HeldPodStartTakesAnotherImageWithThePresentContent pins that
// a rollout hold does not start another Jenkins image with old plugins.
func TestReconcile_HeldPodStartTakesAnotherImageWithThePresentContent(t *testing.T) {
	for name, gate := range rolloutGates {
		t.Run(name, func(t *testing.T) {
			s := newRolloutStart(t, v1alpha1.ReconciliationModeAutomatic)
			gate.shut(s)
			s.sleepAndWake(func() {
				s.publish("version-2", "waiting")
				t.Setenv("VARROA_JENKINS_IMAGE_REPOSITORY", "registry.example/jenkins")
			})
			s.checkPod("waiting", true)
			if !s.conditionTrue(gate.condition) {
				t.Errorf("%s is not True, but the items of the version still wait", gate.condition)
			}
		})
	}
}

// TestReconcile_FailedImageRollInAHoldPutsTheContentBack pins that a pass for
// another image that fails during a rollout hold leaves no document and no
// plugin of the held version in the two ConfigMaps.
func TestReconcile_FailedImageRollInAHoldPutsTheContentBack(t *testing.T) {
	for name, gate := range rolloutGates {
		t.Run(name, func(t *testing.T) {
			s := newRolloutStart(t, v1alpha1.ReconciliationModeAutomatic)
			gate.shut(s)
			sends := s.tr.sends
			s.publish("version-2", "waiting")
			s.update(func(cr *v1alpha1.Controller) { cr.Status.Phase = v1alpha1.ControllerPhaseProvisioning })
			t.Setenv("VARROA_JENKINS_IMAGE_REPOSITORY", "registry.example/jenkins")
			s.client.createStsErr = errors.New("admission webhook refused the request")
			if _, err := s.rec.Reconcile(context.Background(), mineRequest); err == nil {
				t.Fatal("the StatefulSet write did not fail")
			}
			s.checkPod("approved", false)

			// The image change is taken back.
			t.Setenv("VARROA_JENKINS_IMAGE_REPOSITORY", "")
			s.client.createStsErr = nil
			s.toConnected()
			s.checkHeld(gate, sends)
		})
	}
}

// TestReconcile_HoldKeepsAPushThatJenkinsAccepted pins the seed when a gate
// closes on a new version before the verdict of the earlier push. A pod start
// in the hold then uses the last push that Jenkins accepted, also when the
// verdict got lost, and never a document of the held version.
func TestReconcile_HoldKeepsAPushThatJenkinsAccepted(t *testing.T) {
	verdicts := map[string]struct {
		answer func(s *approvedStart)
		want   string
	}{
		"accepted": {func(s *approvedStart) { s.apply() }, "second"},
		"lost": {func(s *approvedStart) {
			s.tr.applied = s.tr.lastDesired
			s.tick()
		}, "second"},
		"none yet": {func(s *approvedStart) { s.tick() }, "approved"},
	}
	for _, mode := range []v1alpha1.ReconciliationMode{v1alpha1.ReconciliationModeAutomatic, v1alpha1.ReconciliationModeIdle} {
		for gateName, gate := range rolloutGates {
			for name, tc := range verdicts {
				t.Run(string(mode)+"/"+gateName+"/"+name, func(t *testing.T) {
					s := newRolloutStart(t, mode)
					s.setBundle("second", "")
					s.tick()
					pushed, sends := s.tr.lastDesired.JcascYaml, s.tr.sends
					if !strings.Contains(pushed, "second") || s.seed()[cascPushedConfigKey] != pushed {
						t.Fatalf("seed = %q, want the delivered push stored", s.seed())
					}
					gate.shut(s)
					s.publish("version-2", "waiting")
					tc.answer(s)
					// A replaced pod reads the seed with no provisioning pass.
					if got := s.seed()[cascSeedConfigKey]; !strings.Contains(got, tc.want) {
						t.Errorf("config.yaml of the awake controller = %q, want %s", got, tc.want)
					}
					s.sleepAndWake(func() {})
					if s.tr.sends != sends {
						t.Errorf("sends = %d, want %d: a held version is not pushed", s.tr.sends, sends)
					}
					if got := s.seed()[cascSeedConfigKey]; !strings.Contains(got, tc.want) {
						t.Errorf("config.yaml of the pod start = %q, want %s", got, tc.want)
					}
					for key, doc := range s.seed() {
						if strings.Contains(doc, "waiting") {
							t.Errorf("%s = %q holds the held version", key, doc)
						}
					}
				})
			}
		}
	}
}

// TestReconcile_PluginChangeOutsideAHeldVersionRolls pins that a pause holds
// nothing on a controller that runs the target version: a plugin change from
// another source rolls at once.
func TestReconcile_PluginChangeOutsideAHeldVersionRolls(t *testing.T) {
	s := newRolloutStart(t, v1alpha1.ReconciliationModeAutomatic)
	s.pause("true")
	s.setBundle("approved", "waiting-plugin")
	s.tick()
	s.tr.epoch++
	s.toConnected()
	s.checkApplied("approved")
}

// TestReconcile_RolloutGateReadFaultHoldsThePlugins pins that a failed read
// of the siblings rolls no plugin and starts no pod with the new version.
func TestReconcile_RolloutGateReadFaultHoldsThePlugins(t *testing.T) {
	fault := errors.New("the server is currently unable to handle the request")
	for _, phase := range []v1alpha1.ControllerPhase{v1alpha1.ControllerPhaseConnected, v1alpha1.ControllerPhaseProvisioning} {
		t.Run(string(phase), func(t *testing.T) {
			s := newRolloutStart(t, v1alpha1.ReconciliationModeAutomatic)
			rolloutGates["wave"].shut(s)
			s.publish("version-2", "waiting")
			s.update(func(cr *v1alpha1.Controller) { cr.Status.Phase = phase })
			store := s.rec.store
			s.rec.store = listFault{store, fault}
			if _, err := s.rec.Reconcile(context.Background(), mineRequest); !errors.Is(err, fault) {
				t.Fatalf("reconcile error = %v, want the read fault", err)
			}
			if s.seedMessage() != "approved" || strings.Contains(s.pluginList(), "waiting-plugin") {
				t.Fatalf("seed = %q, plugins = %q, want both as before the pass", s.seed(), s.pluginList())
			}
			c := findCondition(s.get().Status.Conditions, v1alpha1.ConditionReconcileBlocked)
			if c == nil || c.Status != metav1.ConditionTrue || c.Reason != v1alpha1.ReasonReconcileBlockedWaveGateCheckFailed {
				t.Fatalf("ReconcileBlocked = %+v, want True/%s", c, v1alpha1.ReasonReconcileBlockedWaveGateCheckFailed)
			}
			s.rec.store = store
			sends := s.tr.sends
			s.toConnected()
			s.checkHeld(rolloutGates["wave"], sends)
		})
	}
}

// listFault fails each list of the Controllers.
type listFault struct {
	crdstore.Backend
	err error
}

func (f listFault) ListObjects(ctx context.Context, gvr schema.GroupVersionResource, namespace, selector string) ([]unstructured.Unstructured, error) {
	if gvr.Resource == "controllers" {
		return nil, f.err
	}
	return f.Backend.ListObjects(ctx, gvr, namespace, selector)
}
