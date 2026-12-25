package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/controller/cells"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/jenkins/items"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/transport"
)

// cellStart is a Connected cell in pod-1 that runs bundle version-1 and the
// jobs of the tenant payments.
type cellStart struct{ *approvedStart }

func newConnectedCell(t *testing.T, mode v1alpha1.ReconciliationMode) *cellStart {
	t.Helper()
	s := &cellStart{newRolloutStart(t, v1alpha1.ReconciliationModeAutomatic)}
	seedAgentToken(s.client, "payments")
	tenant := pipelinesTenant("payments")
	seedTenantBundleContent(s.client, tenant, "payments-bundle", nil)
	crdstore.MustSeed(s.client.store, tenant)
	s.client.existingSecrets["abase-mine"] = map[string][]byte{"access-key-id": []byte("a"), "secret-access-key": []byte("b")}
	s.rec.SetClaimGate("1")
	s.rec.SetArtifactSecretBase("abase")
	s.rec.SetBlobstoreURL("s3://my-bucket?region=us-east-1")
	s.update(func(cr *v1alpha1.Controller) {
		pinnedProfile(s.client, cr)
		cr.Spec.Cell = &v1alpha1.CellSpec{Enabled: true}
		cr.Status.Cell = &v1alpha1.CellStatus{Tenants: []string{"payments"}}
	})
	seedClientCRDs(s.client)
	s.tick()
	s.tick()
	s.newPod("pod-1")
	s.toConnected()
	s.answer(true)
	s.update(func(cr *v1alpha1.Controller) { cr.Spec.ReconciliationPolicy.Mode = mode })
	s.tick()
	s.checkRuns("pod-1", "approved")
	if s.conditionTrue(v1alpha1.ConditionPluginInstallRequired) {
		t.Fatal("setup: the pod does not have its plugins")
	}
	return s
}

// newPod replaces the pod. The new pod has the plugins of the StatefulSet, an
// empty home, and a new mite stream.
func (s *cellStart) newPod(uid string) {
	pod := podOfTemplate(*s.client.liveSpec())
	pod.UID = types.UID(uid)
	s.client.controllerPod = pod
	s.tr.applied = nil
	s.tr.epoch++
}

// answer sends the apply result of the last push from the present pod.
func (s *cellStart) answer(config bool) {
	s.t.Helper()
	text := ""
	if config {
		s.tr.applied = s.tr.lastDesired
	} else {
		text = "unknown root element"
	}
	res := mkDSR(config, true, true, true, text, "", "", "", s.tr.lastDesired.DesiredStateHash)
	res.GetDesiredState().CellInstance = string(s.client.controllerPod.UID)
	s.tr.drainResults = []*mitev1.CommandResult{res}
	s.tick()
	s.tr.drainResults = nil
}

// change stores bundle version-2 with another JCasC message.
func (s *cellStart) change(plugin string) {
	s.setBundle("waiting", plugin)
	s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Status.ResolvedHash = "version-2" })
}

// checkRuns fails unless the last push has the message and the folder of the
// tenant, and unless the pod uid applied that folder.
func (s *cellStart) checkRuns(uid, message string) {
	s.t.Helper()
	last := s.tr.lastDesired
	if last == nil || !jcascHasMessage(last, message) {
		s.t.Fatalf("the last push does not carry the message %q", message)
	}
	manifest, err := items.ParseStrict(last.ItemsYaml)
	if err != nil || len(manifest.Items) != 1 || manifest.Items[0].Name != "payments" {
		s.t.Fatalf("pushed items = %+v (%v), want the folder of the tenant", manifest, err)
	}
	cell := s.get().Status.Cell
	if cell.Instance != uid || cell.PushedInstance != uid || !slices.Contains(cell.AppliedTenants, "payments") {
		s.t.Fatalf("instance %q, pushedInstance %q, applied tenants %v, want payments on %s",
			cell.Instance, cell.PushedInstance, cell.AppliedTenants, uid)
	}
}

// jcascHasMessage reports whether the pushed JCasC has the system message.
func jcascHasMessage(d *mitev1.DesiredStateCommand, message string) bool {
	return strings.Contains(d.JcascYaml, "systemMessage: "+message)
}

// restartOperator drops the delivered stream epochs, which are in memory only.
func (s *cellStart) restartOperator() { s.rec.lastMiteEpoch = map[string]int64{} }

// cellHolds are the holds that a content change of a cell can wait for.
var cellHolds = map[string]struct {
	mode v1alpha1.ReconciliationMode
	gate string
}{
	"approval":                {v1alpha1.ReconciliationModeManual, ""},
	"approval and pause":      {v1alpha1.ReconciliationModeManual, "pause"},
	"pause":                   {v1alpha1.ReconciliationModeAutomatic, "pause"},
	"pause in idle mode":      {v1alpha1.ReconciliationModeIdle, "pause"},
	"earlier wave":            {v1alpha1.ReconciliationModeAutomatic, "wave"},
	"earlier wave, idle mode": {v1alpha1.ReconciliationModeIdle, "wave"},
}

// hold closes the gate and stores a change that the cell keeps waiting.
func (s *cellStart) hold(gate, plugin string) {
	s.t.Helper()
	if gate != "" {
		rolloutGates[gate].shut(s.approvedStart)
	}
	sends := s.tr.sends
	s.change(plugin)
	s.tick()
	s.tick()
	if s.tr.sends != sends {
		s.t.Fatal("a held change went to the running pod")
	}
}

// TestReconcile_NewCellPodTakesTheHeldContent pins that the first push to a
// new pod of a cell carries the present content past each hold, that the apply
// result counts, and that no change waits after it. A later change waits again.
func TestReconcile_NewCellPodTakesTheHeldContent(t *testing.T) {
	for name, tc := range cellHolds {
		t.Run(name, func(t *testing.T) {
			s := newConnectedCell(t, tc.mode)
			s.hold(tc.gate, "")
			s.newPod("pod-2")
			sends := s.tr.sends
			s.tick()
			if s.tr.sends != sends+1 {
				t.Fatalf("pushes to the new pod = %d, want 1", s.tr.sends-sends)
			}
			if d := s.tr.lastDesired; !d.Reload || d.ApplyWhen != "" {
				t.Errorf("reload = %v, applyWhen = %q, want an apply at once", d.Reload, d.ApplyWhen)
			}
			if st := s.get().Status; st.Cell.PushedInstance != "pod-2" || st.PendingRestart != nil {
				t.Errorf("pushedInstance = %q, pendingRestart = %+v, want pod-2 and none", st.Cell.PushedInstance, st.PendingRestart)
			}
			// The drift window ends before the result. A rollout hold does not
			// stop the retry of a state that the cell got.
			s.update(func(cr *v1alpha1.Controller) {
				earlier := metav1.NewTime(cr.Status.LastDesiredPushAt.Add(-time.Hour))
				cr.Status.LastDesiredPushAt = &earlier
			})
			s.tick()
			if want := sends + 2; tc.mode != v1alpha1.ReconciliationModeManual && s.tr.sends != want {
				t.Errorf("pushes after the drift window = %d, want %d", s.tr.sends, want)
			}
			s.answer(true)
			s.checkRuns("pod-2", "waiting")
			st := s.get().Status
			if st.AppliedBundleHash != "version-2" || st.PendingRestart != nil || st.Rollout != nil {
				t.Errorf("appliedBundleHash = %q, pendingRestart = %+v, rollout = %+v, want version-2 and no wait",
					st.AppliedBundleHash, st.PendingRestart, st.Rollout)
			}
			if len(s.tr.held) != 0 {
				t.Errorf("content-held notices = %d, want none for a cell", len(s.tr.held))
			}

			if tc.gate == "wave" {
				s.canary("version-2")
			}
			sends = s.tr.sends
			s.setBundle("approved", "")
			s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Status.ResolvedHash = "version-3" })
			s.tick()
			if s.tr.sends != sends {
				t.Error("a change after the first push did not wait")
			}
		})
	}
}

// TestReconcile_SameCellPodKeepsTheHold pins that no new stream of the same
// pod passes a hold: not after a reconnect, not after an operator restart, and
// not before the first apply result.
func TestReconcile_SameCellPodKeepsTheHold(t *testing.T) {
	for name, tc := range cellHolds {
		t.Run(name, func(t *testing.T) {
			s := newConnectedCell(t, tc.mode)
			s.hold(tc.gate, "")
			reconnect := func(when string) {
				t.Helper()
				sends := s.tr.sends
				s.tr.epoch++
				s.tick()
				s.restartOperator()
				s.tick()
				if s.tr.sends != sends {
					t.Fatalf("%s: the reconnect of the same pod passed the hold", when)
				}
			}
			reconnect("the running pod")
			s.newPod("pod-2")
			s.tick()
			s.setBundle("later", "")
			s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Status.ResolvedHash = "version-3" })
			reconnect("before the first result")
		})
	}
}

// TestReconcile_UpgradeKeepsTheHoldOfARunningCell pins the first passes over a
// status with no pushedInstance and no instance on the last apply result. The
// pod that the status names counts as a pod that got its push, so only a later
// pod passes the hold.
func TestReconcile_UpgradeKeepsTheHoldOfARunningCell(t *testing.T) {
	for name, tc := range cellHolds {
		t.Run(name, func(t *testing.T) {
			upgraded := func(recorded string) *cellStart {
				t.Helper()
				s := newConnectedCell(t, tc.mode)
				s.hold(tc.gate, "")
				s.update(func(cr *v1alpha1.Controller) {
					cr.Status.Cell.PushedInstance = ""
					cr.Status.LastApplyResult.Instance = ""
					cr.Status.Cell.Instance = recorded
				})
				s.restartOperator()
				s.tr.epoch++
				return s
			}
			newPodGetsThePush := func(s *cellStart, uid string) {
				t.Helper()
				s.newPod(uid)
				s.tick()
				s.answer(true)
				s.checkRuns(uid, "waiting")
			}

			s := upgraded("pod-1")
			sends := s.tr.sends
			s.tick()
			s.tick()
			if s.tr.sends != sends {
				t.Fatal("the upgrade sent the held change to the running pod")
			}
			newPodGetsThePush(s, "pod-2")

			// The pod changed while no operator ran.
			newPodGetsThePush(upgraded("pod-1"), "pod-2")

			// The status names no pod.
			s = upgraded("")
			sends = s.tr.sends
			s.tick()
			s.tick()
			if s.tr.sends != sends {
				t.Fatal("a status with no instance passed the hold")
			}
			newPodGetsThePush(s, "pod-2")
		})
	}
}

// TestReconcile_LostStatusOfTheFirstPush pins that the apply result of the pod
// ends the exception when the status write after the first push failed.
func TestReconcile_LostStatusOfTheFirstPush(t *testing.T) {
	for name, tc := range cellHolds {
		t.Run(name, func(t *testing.T) {
			s := newConnectedCell(t, tc.mode)
			s.hold(tc.gate, "")
			s.newPod("pod-2")
			before := s.get().Status
			s.tick()
			s.update(func(cr *v1alpha1.Controller) { cr.Status = before })
			s.answer(true)
			if tc.gate == "wave" {
				s.canary("version-2")
			}
			s.setBundle("later", "")
			s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Status.ResolvedHash = "version-3" })
			s.restartOperator()
			s.tr.epoch++
			s.tick()
			if jcascHasMessage(s.tr.lastDesired, "later") {
				t.Fatal("a pod that answered its first push passed the next hold")
			}
		})
	}
}

// TestReconcile_OldCellStreamGetsNoStartPush pins that the push waits for the
// stream of the new pod while the stream of the old pod is still open.
func TestReconcile_OldCellStreamGetsNoStartPush(t *testing.T) {
	s := newConnectedCell(t, v1alpha1.ReconciliationModeManual)
	s.hold("", "")
	s.newPod("pod-2")
	s.tr.epoch--
	sends := s.tr.sends
	s.tick()
	if s.tr.sends != sends || s.get().Status.Cell.PushedInstance != "pod-1" {
		t.Fatal("the present content went to the stream of the old pod")
	}
	s.tr.epoch++
	s.tr.sendErr = transport.ErrMiteUnreachable
	s.tick()
	if s.get().Status.Cell.PushedInstance != "pod-1" {
		t.Fatal("a push that no gateway delivered counts as the first push")
	}
	s.tr.sendErr = nil
	s.tick()
	s.answer(true)
	s.checkRuns("pod-2", "waiting")
}

// TestReconcile_NewCellPodPassesAFailedGateRead pins that a fault in the read
// of the wave gate does not keep the jobs of the tenants out of a new pod.
func TestReconcile_NewCellPodPassesAFailedGateRead(t *testing.T) {
	s := newConnectedCell(t, v1alpha1.ReconciliationModeAutomatic)
	s.hold("wave", "")
	store := s.rec.store
	s.rec.store = listFault{store, errors.New("the server is currently unable to handle the request")}
	s.newPod("pod-2")
	s.tick()
	s.rec.store = store
	s.answer(true)
	s.checkRuns("pod-2", "waiting")
}

// TestReconcile_NewCellPodEndsALostPush pins that a push that the old pod never
// answered does not hold a change of the job homes from the new pod.
func TestReconcile_NewCellPodEndsALostPush(t *testing.T) {
	s := newConnectedCell(t, v1alpha1.ReconciliationModeManual)
	s.hold("", "")
	s.approve("reload")
	s.rec.homesFunc = func(context.Context, cells.HomesRequest) (cells.HomesResult, error) {
		return cells.HomesResult{JobHomes: map[string]int32{"payments/build": 1}}, nil
	}
	s.newPod("pod-2")
	s.tick()
	s.answer(true)
	s.checkRuns("pod-2", "waiting")
}

// TestReconcile_NewCellPodKeepsAHeldPluginRoll pins that the first push starts
// no plugin roll. When Jenkins refuses the JCasC without the plugin, the
// tenants still have their jobs, and the status names both waits. The approved
// roll then starts a pod with the plugin and with the present content.
func TestReconcile_NewCellPodKeepsAHeldPluginRoll(t *testing.T) {
	s := newConnectedCell(t, v1alpha1.ReconciliationModeManual)
	s.hold("", "waiting-plugin")
	writes := len(s.client.stsSpecs)
	s.newPod("pod-2")
	s.tick()
	s.answer(false)
	s.checkRuns("pod-2", "waiting")
	st := s.get().Status
	if st.PendingPluginRoll == nil || len(s.client.stsSpecs) != writes || st.AppliedBundleHash != "version-1" {
		t.Errorf("pendingPluginRoll = %+v, StatefulSet writes = %d, appliedBundleHash = %q, want a waiting roll",
			st.PendingPluginRoll, len(s.client.stsSpecs)-writes, st.AppliedBundleHash)
	}
	if st.PendingRestart == nil || !slices.Equal(st.PendingRestart.Changes, []string{"config"}) ||
		!s.conditionTrue(v1alpha1.ConditionConfigApplyFailed) {
		t.Errorf("pendingRestart = %+v, want the refused JCasC", st.PendingRestart)
	}

	s.approve("plugin-roll")
	s.tick()
	s.tick()
	s.newPod("pod-3")
	s.toConnected()
	s.answer(true)
	s.checkRuns("pod-3", "waiting")
	st = s.get().Status
	if st.PendingRestart != nil || st.PendingPluginRoll != nil || st.AppliedBundleHash != "version-2" {
		t.Errorf("pendingRestart = %+v, pendingPluginRoll = %+v, appliedBundleHash = %q, want the whole version",
			st.PendingRestart, st.PendingPluginRoll, st.AppliedBundleHash)
	}
}

// TestReconcile_NewCellPodWaitsForItsContent pins the two holds that the first
// push does not pass. A push without a readable Tenant or a resolved bundle
// would leave jobs out.
func TestReconcile_NewCellPodWaitsForItsContent(t *testing.T) {
	for _, resource := range []string{"tenants", "composedbundles"} {
		t.Run(resource, func(t *testing.T) {
			s := newConnectedCell(t, v1alpha1.ReconciliationModeManual)
			s.hold("", "")
			store := s.rec.store
			fault := &readFault{n: everyCall}
			s.rec.store = objectReadFault{store, fault, resource}
			s.newPod("pod-2")
			sends := s.tr.sends
			s.tick()
			if fault.calls == 0 || s.tr.sends != sends || s.get().Status.Cell.PushedInstance != "pod-1" {
				t.Fatalf("%d failed reads and %d pushes, want no push", fault.calls, s.tr.sends-sends)
			}
			s.rec.store = store
			s.tick()
			s.answer(true)
			s.checkRuns("pod-2", "waiting")
		})
	}
}

// TestReconcile_NewCellPodLeavesAnAuditEvent pins one event for a first push
// that passed a hold, and none for a new pod that gets the delivered content.
func TestReconcile_NewCellPodLeavesAnAuditEvent(t *testing.T) {
	s := newConnectedCell(t, v1alpha1.ReconciliationModeManual)
	pub, collect := capturePublisher(t, "ns", "mine")
	s.rec.SetActivityPublisher(pub)
	s.newPod("pod-2")
	s.tick()
	s.answer(true)
	s.hold("", "")
	s.newPod("pod-3")
	s.tick()
	s.answer(true)
	s.tick()
	// The last event ends the read, so the test does not wait for a time.
	pub.Publish(activity.Event{Type: "test.end", Controller: "mine", Namespace: "ns"})
	var events []activity.Event
	for len(eventsOfType(events, "test.end")) == 0 {
		events = append(events, collect(time.Millisecond)...)
	}
	got := eventsOfType(events, "cell.held_content_applied")
	if len(got) != 1 || got[0].Instance != "pod-3" || got[0].Source != "operator" ||
		!strings.Contains(got[0].Message, "waiting for an approval") {
		t.Fatalf("events = %+v, want one for pod-3", got)
	}
}
