package controller

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller/cells"
	"github.com/varroaci/varroa-jenkins/internal/controller/runners"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// checkWave fails unless the wave gate of a wave-1 controller on the bundle of
// s waits for ns/mine, or lets the target version go.
func (s *approvedStart) checkWave(step string, open bool) {
	s.t.Helper()
	later := freshSib("later", 1, "version-1", true)
	later.Spec.ComposedBundleRef = s.get().Spec.ComposedBundleRef
	hold := s.rec.rolloutHoldFor(context.Background(), later, s.rec.effectiveBundleRef(later), s.target(),
		v1alpha1.ReconciliationModeAutomatic, false)
	if hold.err != nil {
		s.t.Fatalf("%s: read the wave gate: %v", step, hold.err)
	}
	want, version := []string{"ns/mine"}, "version-1"
	if open {
		want, version = nil, s.target()
	}
	st := s.get().Status
	if !slices.Equal(hold.waitingOn, want) {
		s.t.Errorf("%s: the next wave waits for %v, want %v (phase %s)", step, hold.waitingOn, want, st.Phase)
	}
	if st.AppliedBundleHash != version {
		s.t.Errorf("%s: appliedBundleHash = %q, want %q", step, st.AppliedBundleHash, version)
	}
}

func (s *approvedStart) setPhase(phase v1alpha1.ControllerPhase) {
	s.t.Helper()
	s.update(func(cr *v1alpha1.Controller) { cr.Status.Phase = phase })
}

// TestReconcile_NextWaveWaitsForThePluginRoll pins that a canary counts as
// done on a version only after its new pod runs the plugins and applies the
// content, in each mode, and that the next wave then starts.
func TestReconcile_NextWaveWaitsForThePluginRoll(t *testing.T) {
	for _, mode := range []v1alpha1.ReconciliationMode{
		v1alpha1.ReconciliationModeIdle, v1alpha1.ReconciliationModeManual, v1alpha1.ReconciliationModeAutomatic,
	} {
		t.Run(string(mode), func(t *testing.T) {
			s := newRolloutStart(t, mode)
			oldPod := podRunning(sha256Hex([]byte(s.pluginList())))
			s.client.controllerPod = oldPod
			s.checkWave("before the version", true)
			s.publish("version-2", "waiting")
			s.checkWave("published", false)

			s.tick()
			if mode != v1alpha1.ReconciliationModeAutomatic {
				if mode == v1alpha1.ReconciliationModeManual {
					s.approve("reload")
					s.tick()
				}
				s.apply()
				st := s.get().Status
				if st.LastApplyResult.Hash != st.DesiredStateHash || st.PendingPluginRoll == nil {
					t.Fatalf("lastApplyResult = %+v, pendingPluginRoll = %+v, want applied content and a waiting roll",
						st.LastApplyResult, st.PendingPluginRoll)
				}
				s.checkWave("the plugin roll waits", false)
				s.approve("plugin-roll")
				s.tick()
			}
			if got := s.get().Status.Phase; got != v1alpha1.ControllerPhaseProvisioning {
				t.Fatalf("phase = %s, want Provisioning", got)
			}
			s.checkWave("the roll starts", false)

			// The mite of the old pod still answers after the StatefulSet write.
			s.toConnected()
			s.checkWave("the old pod still runs", false)
			if s.tr.lastDesired.DesiredStateHash == s.get().Status.DesiredStateHash {
				s.apply()
				s.checkWave("the old pod applied the content", false)
			}

			newPod := podRunning(s.client.liveSpec().PluginsChecksum)
			newPod.Status.Conditions = nil
			s.client.controllerPod = newPod
			s.tick()
			s.checkWave("the new pod is not ready", false)
			for _, phase := range []v1alpha1.ControllerPhase{v1alpha1.ControllerPhaseRunning, v1alpha1.ControllerPhaseFailed} {
				s.setPhase(phase)
				s.checkWave("the roll failed", false)
			}

			// The stored result is older than the pod that is ready now.
			s.setPhase(v1alpha1.ControllerPhaseRunning)
			s.client.controllerPod = podRunning(s.client.liveSpec().PluginsChecksum)
			s.client.controllerPod.CreationTimestamp = metav1.NewTime(time.Now().Add(-30 * time.Second))
			s.update(func(cr *v1alpha1.Controller) {
				cr.Status.LastApplyResult.Timestamp = metav1.NewTime(time.Now().Add(-time.Minute))
			})
			sends := s.tr.sends
			s.tr.epoch++
			s.toConnected()
			s.checkWave("the new pod applied nothing", false)
			if s.tr.sends == sends {
				t.Fatal("the new pod got no desired state")
			}

			s.apply()
			s.checkWave("the new pod runs the version", true)
			s.checkApplied("waiting")
			if s.conditionTrue(v1alpha1.ConditionPluginInstallRequired) {
				t.Error("PluginInstallRequired is True after the plugin roll")
			}
		})
	}
}

// TestReconcile_PauseHoldsAWaitingPluginRoll pins that a pause covers the
// plugin roll of a version whose content applied before the pause.
func TestReconcile_PauseHoldsAWaitingPluginRoll(t *testing.T) {
	s := newRolloutStart(t, v1alpha1.ReconciliationModeIdle)
	list, writes := s.pluginList(), len(s.client.stsSpecs)
	s.publish("version-2", "waiting")
	s.tick()
	s.apply()
	s.pause("true")
	s.approve("plugin-roll")
	s.tick()
	s.tick()
	if st := s.get().Status; st.Phase != v1alpha1.ControllerPhaseConnected || st.Rollout == nil || !st.Rollout.Paused {
		t.Fatalf("phase = %s, rollout = %+v, want a paused Connected controller", st.Phase, st.Rollout)
	}
	if s.pluginList() != list || len(s.client.stsSpecs) != writes {
		t.Error("the pause rolled the pod")
	}

	s.pause("")
	s.tick()
	s.tr.epoch++
	s.toConnected()
	s.apply()
	s.checkApplied("waiting")
}

// TestReconcile_PluginConflictHoldsTheNextWave pins that a canary with a pin
// that conflicts with the version profile does not count as done, although its
// content applies and its plugin list does not change.
func TestReconcile_PluginConflictHoldsTheNextWave(t *testing.T) {
	s := newRolloutStart(t, v1alpha1.ReconciliationModeAutomatic)
	core, err := s.rec.coreSetForCr(context.Background(), s.get(), s.rec.Logger)
	if err != nil || len(core) == 0 {
		t.Fatalf("core set = %d plugins, %v", len(core), err)
	}
	s.setBundle("waiting", core[0].ArtifactID)
	s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Status.ResolvedHash = "version-2" })
	s.tick()
	s.apply()
	s.checkWave("the pin conflicts", false)

	s.setBundle("waiting", "")
	s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Status.ResolvedHash = "version-3" })
	s.tick()
	s.checkWave("the pin is gone", true)
}

// TestWaveGateCleared_RollingSibling pins which phases of an earlier wave hold
// the next one while a plugin change of the target is not installed.
func TestWaveGateCleared_RollingSibling(t *testing.T) {
	for _, tc := range []struct {
		name     string
		phase    v1alpha1.ControllerPhase
		applied  string
		required metav1.ConditionStatus
		blocks   bool
	}{
		{"pending", v1alpha1.ControllerPhasePending, "old", metav1.ConditionTrue, true},
		{"provisioning", v1alpha1.ControllerPhaseProvisioning, "old", metav1.ConditionTrue, true},
		{"running", v1alpha1.ControllerPhaseRunning, "old", metav1.ConditionTrue, true},
		{"failed", v1alpha1.ControllerPhaseFailed, "old", metav1.ConditionTrue, true},
		{"stopped", v1alpha1.ControllerPhaseStopped, "old", metav1.ConditionTrue, false},
		{"hibernated", v1alpha1.ControllerPhaseHibernated, "old", metav1.ConditionTrue, false},
		{"no plugin change", v1alpha1.ControllerPhaseFailed, "old", metav1.ConditionFalse, false},
		{"another roll on the target", v1alpha1.ControllerPhaseProvisioning, "target", metav1.ConditionTrue, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient()
			rec := newTestReconciler(client)
			cr := newGateCtrl("later", 1, "old", nil)
			sib := newGateCtrl("canary", 0, tc.applied, nil)
			sib.Status.Phase = tc.phase
			sib.Status.Conditions = []v1alpha1.ControllerCondition{{
				Type: v1alpha1.ConditionPluginInstallRequired, Status: tc.required,
			}}
			crdstore.MustSeed(client.store, cr)
			crdstore.MustSeed(client.store, sib)
			cleared, waitingOn, err := rec.waveGateCleared(context.Background(), cr, rec.bundleIdentOf(cr), 1, "target")
			if err != nil {
				t.Fatal(err)
			}
			if cleared == tc.blocks || (len(waitingOn) == 1) != tc.blocks {
				t.Errorf("cleared = %v, waitingOn = %v, want blocked = %v", cleared, waitingOn, tc.blocks)
			}
		})
	}
}

// TestReconcile_VersionWithNoPluginChangeOpensTheNextWave pins that the hash
// of a canary moves for a version that changes only content. The pod comes from
// the pod template of the provisioning pass.
func TestReconcile_VersionWithNoPluginChangeOpensTheNextWave(t *testing.T) {
	applyContent := func(s *approvedStart, mode v1alpha1.ReconciliationMode) {
		s.t.Helper()
		s.tick()
		if mode == v1alpha1.ReconciliationModeManual {
			s.approve("reload")
			s.tick()
		}
		s.apply()
	}
	modes := []v1alpha1.ReconciliationMode{
		v1alpha1.ReconciliationModeIdle, v1alpha1.ReconciliationModeManual, v1alpha1.ReconciliationModeAutomatic,
	}
	for name, before := range map[string]func(s *approvedStart) (plugin string){
		"provisioned": func(*approvedStart) string { return "" },
		"rolled with an approval": func(s *approvedStart) string {
			s.setBundle("approved", "waiting-plugin")
			s.tick()
			if s.get().Status.PendingPluginRoll != nil {
				s.approve("plugin-roll")
			}
			s.tr.epoch++
			s.toConnected()
			s.checkPod("approved", true)
			return "waiting-plugin"
		},
		// An operator before the approved pod start wrote the list of a waiting
		// roll and kept the checksum of the template.
		"list written before its approval": func(s *approvedStart) string {
			s.setBundle("approved", "waiting-plugin")
			resolved, _, _, _, err := s.rec.resolveBundleForController(context.Background(), s.get())
			if err != nil {
				s.t.Fatal(err)
			}
			lines := managedPluginLines(s.get(), resolved, coreSetOf(s.t, s.rec, s.get()))
			s.client.configMapData[testPrefixFor("mine")+"-plugins"]["plugins.txt"] = strings.Join(lines, "\n")
			s.tick()
			return "waiting-plugin"
		},
	} {
		for _, mode := range modes {
			t.Run(name+"/"+string(mode), func(t *testing.T) {
				s := newRolloutStart(t, mode)
				plugin := before(s)
				writes := len(s.client.stsSpecs)
				s.setBundle("waiting", plugin)
				s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Status.ResolvedHash = "version-2" })
				s.checkWave("published", false)
				applyContent(s, mode)
				s.checkWave("the content applied", true)
				if len(s.client.stsSpecs) != writes {
					t.Error("a version with no plugin change rolled the pod")
				}
			})
		}
	}
}

// TestHandleConnected_CellCountsAVersion pins that the hash of a cell moves
// with the pod that its provisioning pass renders.
func TestHandleConnected_CellCountsAVersion(t *testing.T) {
	ctx := context.Background()
	client := newTestClientWithBundle()
	client.stsFromSpec = true
	client.existingSecrets[cells.PoolSecretName(cellSecretsTestPool)] = completePoolStore(t)
	cr := poolCellFor()
	rec := poolCellReconciler(client, cr)
	tr := &podTransport{captureTransport: &captureTransport{}, epoch: 1}
	rec.miteTransport = tr
	if err := rec.handleProvisioning(ctx, cr); err != nil {
		t.Fatalf("provisioning pass: %v", err)
	}
	cr.Status.Phase = v1alpha1.ControllerPhaseConnected
	cb, err := rec.getComposedBundle(ctx, "test-bundle", "ns")
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"version-1", "version-2"} {
		client.configMapData["test-bundle-content"]["jenkins.yaml"] = "jenkins:\n  systemMessage: \"" + version + "\""
		cb.Status.ResolvedHash = version
		crdstore.MustSeed(client.store, cb)
		if err := rec.handleConnected(ctx, cr, runners.RunnerContribution{}); err != nil {
			t.Fatal(err)
		}
		tr.drainResults = []*mitev1.CommandResult{mkDSR(true, true, true, true, "", "", "", "", tr.lastDesired.DesiredStateHash)}
		if err := rec.handleConnected(ctx, cr, runners.RunnerContribution{}); err != nil {
			t.Fatal(err)
		}
		tr.drainResults = nil
		if !siblingHealthyOn(cr, version) {
			t.Fatalf("appliedBundleHash = %q, want %s", cr.Status.AppliedBundleHash, version)
		}
	}
}

// TestManagedPluginLines_NeverEmpty pins that each controller has a managed
// plugin, also with an empty profile set and an unknown version. A pod with no
// plugins checksum, and thus a version that never counts, cannot exist.
func TestManagedPluginLines_NeverEmpty(t *testing.T) {
	client := newTestClientWithBundle()
	cr := testController("mine", "ns", v1alpha1.ControllerPhaseConnected)
	pinnedProfile(client, cr)
	client.configMapData["profile-content-artifacts"]["plugins.yaml"] = "plugins: []\n"
	rec := newTestReconciler(client)
	seedClientCRDs(client)
	for _, version := range []string{cr.Spec.Version, "9.999"} {
		for _, cell := range []bool{false, true} {
			cr.Spec.Version = version
			cr.Spec.Cell = &v1alpha1.CellSpec{Enabled: cell}
			if lines := managedPluginLines(cr, nil, coreSetOf(t, rec, cr)); len(lines) == 0 {
				t.Errorf("version %s, cell %v: no managed plugin", version, cell)
			}
		}
	}
}

// TestReconcile_LateResultOfTheOldPodDoesNotCount pins that a result which the
// old pod sent, and which the operator reads after the new pod is ready, does
// not complete the version.
func TestReconcile_LateResultOfTheOldPodDoesNotCount(t *testing.T) {
	s := newRolloutStart(t, v1alpha1.ReconciliationModeAutomatic)
	s.publish("version-2", "waiting")
	s.toConnected()
	s.client.controllerPod = podOfTemplate(*s.client.liveSpec())
	s.client.controllerPod.UID = "new-pod"
	s.client.controllerPod.CreationTimestamp = metav1.NewTime(time.Now().Add(-30 * time.Second))
	for _, tc := range []struct {
		instance string
		open     bool
	}{{"old-pod", false}, {"new-pod", true}} {
		res := mkDSR(true, true, true, true, "", "", "", "", s.tr.lastDesired.DesiredStateHash)
		res.GetDesiredState().CellInstance = tc.instance
		s.tr.drainResults = []*mitev1.CommandResult{res}
		s.tick()
		s.tr.drainResults = nil
		s.checkWave("the result of "+tc.instance, tc.open)
	}
}

// TestReconcile_ApprovedRollAfterAPauseShowsNoHold pins that the pass that
// starts a plugin roll after a pause removes the recorded pause.
func TestReconcile_ApprovedRollAfterAPauseShowsNoHold(t *testing.T) {
	for _, mode := range []v1alpha1.ReconciliationMode{v1alpha1.ReconciliationModeIdle, v1alpha1.ReconciliationModeAutomatic} {
		t.Run(string(mode), func(t *testing.T) {
			s := newRolloutStart(t, mode)
			s.pause("true")
			s.publish("version-2", "waiting")
			s.tick()
			if mode == v1alpha1.ReconciliationModeIdle {
				s.approve("plugin-roll")
				s.tick()
			}
			if !s.conditionTrue(v1alpha1.ConditionRolloutPaused) || s.get().Status.Rollout == nil {
				t.Fatal("the pause is not recorded")
			}
			s.pause("")
			s.tick()
			st := s.get().Status
			if st.Phase != v1alpha1.ControllerPhaseProvisioning {
				t.Fatalf("phase = %s, want the roll", st.Phase)
			}
			if st.Rollout != nil || s.conditionTrue(v1alpha1.ConditionRolloutPaused) {
				t.Errorf("rollout = %+v, RolloutPaused = %v, want no hold", st.Rollout, s.conditionTrue(v1alpha1.ConditionRolloutPaused))
			}
		})
	}
}

// TestReconcile_LateResultKeepsTheOneOfThePresentPod pins that a result of the
// replaced pod, which the operator reads after a result of the present pod,
// changes nothing. In manual mode, no push follows that corrects it.
func TestReconcile_LateResultKeepsTheOneOfThePresentPod(t *testing.T) {
	for name, configOK := range map[string]bool{"same outcome": true, "failed": false} {
		t.Run(name, func(t *testing.T) {
			s := newRolloutStart(t, v1alpha1.ReconciliationModeManual)
			s.setBundle("waiting", "")
			s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Status.ResolvedHash = "version-2" })
			s.tick()
			s.approve("reload")
			for _, uid := range []types.UID{"old-pod", "new-pod"} {
				s.client.controllerPod = podOfTemplate(*s.client.liveSpec())
				s.client.controllerPod.UID = uid
				s.tick()
			}
			result := func(instance string, ok bool) *mitev1.CommandResult {
				res := mkDSR(ok, true, true, true, "", "", "", "", s.tr.lastDesired.DesiredStateHash)
				res.GetDesiredState().CellInstance = instance
				return res
			}
			s.tr.drainResults = []*mitev1.CommandResult{result("new-pod", true), result("old-pod", configOK)}
			s.tick()
			s.tr.drainResults = nil
			s.checkWave("both results", true)
			if last := s.get().Status.LastApplyResult; last.Instance != "new-pod" || !last.Succeeded {
				t.Errorf("lastApplyResult = %+v, want the success of new-pod", last)
			}
		})
	}
}

// TestHandleConnected_CellRollStillWaitsAfterAProvisioningPass pins that a
// provisioning pass which writes the list of a waiting roll does not complete
// the version of a cell. The template and the pod did not change, so the roll
// still waits, and its approval completes the version.
func TestHandleConnected_CellRollStillWaitsAfterAProvisioningPass(t *testing.T) {
	for _, mode := range []v1alpha1.ReconciliationMode{v1alpha1.ReconciliationModeIdle, v1alpha1.ReconciliationModeManual} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := context.Background()
			client := newTestClientWithBundle()
			client.stsFromSpec = true
			client.existingSecrets[cells.PoolSecretName(cellSecretsTestPool)] = completePoolStore(t)
			cr := poolCellFor()
			rec := poolCellReconciler(client, cr)
			tr := &podTransport{captureTransport: &captureTransport{}, epoch: 1}
			rec.miteTransport = tr
			provision := func() {
				t.Helper()
				if err := rec.handleProvisioning(ctx, cr); err != nil {
					t.Fatalf("provisioning pass: %v", err)
				}
				cr.Status.Phase = v1alpha1.ControllerPhaseConnected
			}
			connected := func() {
				t.Helper()
				if err := rec.handleConnected(ctx, cr, runners.RunnerContribution{}); err != nil {
					t.Fatal(err)
				}
			}
			provision()
			connected()
			tr.drainResults = []*mitev1.CommandResult{mkDSR(true, true, true, true, "", "", "", "", tr.lastDesired.DesiredStateHash)}
			connected()
			tr.drainResults = nil

			cr.Spec.ReconciliationPolicy = &v1alpha1.ReconciliationPolicy{Mode: mode}
			cb, err := rec.getComposedBundle(ctx, "test-bundle", "ns")
			if err != nil {
				t.Fatal(err)
			}
			client.configMapData["test-bundle-content"]["plugins.yaml"] = "plugins:\n  - artifactId: waiting-plugin\n    version: \"1.0\"\n"
			cb.Status.ResolvedHash = "version-2"
			crdstore.MustSeed(client.store, cb)
			connected()
			provision()
			connected()
			if siblingHealthyOn(cr, "version-2") || !pluginInstallRequired(cr) || cr.Status.PendingPluginRoll == nil {
				t.Fatalf("appliedBundleHash = %q, pendingPluginRoll = %+v, want a roll that waits", cr.Status.AppliedBundleHash, cr.Status.PendingPluginRoll)
			}

			cr.Status.ApprovedPluginRollChecksum = cr.Status.PendingPluginRoll.TargetChecksum
			connected()
			if cr.Status.Phase != v1alpha1.ControllerPhaseProvisioning {
				t.Fatalf("phase = %s, want the approved roll", cr.Status.Phase)
			}
			provision()
			connected()
			if !siblingHealthyOn(cr, "version-2") || pluginInstallRequired(cr) || cr.Status.PendingPluginRoll != nil {
				t.Errorf("appliedBundleHash = %q, pendingPluginRoll = %+v, want version-2 and no roll", cr.Status.AppliedBundleHash, cr.Status.PendingPluginRoll)
			}
		})
	}
}
