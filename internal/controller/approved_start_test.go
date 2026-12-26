package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller/cells"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/transport"
)

// approvedRBAC is the rbac.yaml of the seed before the change.
const approvedRBAC = "rbac: approved\n"

// approvedStart drives the stored controller ns/mine through whole
// reconcile ticks. The controller runs content that was delivered and
// applied: the message "approved" and no bundle plugin.
type approvedStart struct {
	t      *testing.T
	client *testClient
	rec    *Reconciler
	tr     *podTransport
}

// podTransport models the mite of the controller. Its snapshot answers the
// hashes of the content that it applied last, which the mite keeps on the
// volume. Each new pod is a new connection.
type podTransport struct {
	*captureTransport
	epoch   int64
	applied *mitev1.DesiredStateCommand
	// sends counts the pushes that carry content. held records each
	// content-held notice.
	sends int
	held  []*mitev1.OperatorMessage
	// engineCredentials is what the mite says about the plugin of the pod.
	engineCredentials mitev1.EngineCredentials
	// noSnapshot is a mite whose snapshot did not arrive yet.
	noSnapshot bool
	// disconnected is a mite with no stream.
	disconnected bool
}

func (p *podTransport) ConnEpoch(string, string) (int64, bool) { return p.epoch, true }

func (p *podTransport) Info(ns, name string) (transport.MiteInfo, bool, error) {
	info, connected, err := p.captureTransport.Info(ns, name)
	return info, connected && !p.disconnected, err
}

func (p *podTransport) Connected(string, string) bool { return !p.disconnected }

func (p *podTransport) Send(ctx context.Context, ns, name string, msg *mitev1.OperatorMessage) error {
	if msg.GetContentHeld() != nil {
		p.held = append(p.held, msg)
		return p.sendErr
	}
	p.sends++
	return p.captureTransport.Send(ctx, ns, name, msg)
}

func (p *podTransport) Snapshot(string, string) *mitev1.StateSnapshot {
	if p.noSnapshot {
		return nil
	}
	snap := &mitev1.StateSnapshot{JenkinsHealth: miteJenkinsHealthy, EngineCredentials: p.engineCredentials}
	if p.applied != nil {
		snap.ConfigHash = sha256Hex([]byte(p.applied.JcascYaml))
		snap.RbacHash = sha256Hex([]byte(p.applied.RbacYaml))
		snap.ItemsHash = sha256Hex([]byte(p.applied.ItemsYaml))
	}
	return snap
}

func newApprovedStart(t *testing.T, mode v1alpha1.ReconciliationMode) *approvedStart {
	t.Helper()
	client := newTestClientWithBundle()
	client.statusToStore = true
	client.stsFromSpec = true
	s := &approvedStart{
		t: t, client: client, rec: newTestReconciler(client),
		tr: &podTransport{captureTransport: &captureTransport{}, epoch: 1},
	}
	s.rec.miteTransport = s.tr
	s.setBundle("approved", "")
	cr := testController("mine", "ns", v1alpha1.ControllerPhasePending)
	cr.ResourceVersion = "1"
	cr.Finalizers = []string{finalizerName}
	cr.Labels = map[string]string{v1alpha1.LabelControllerName: "mine"}
	crdstore.MustSeed(client.store, cr)
	s.toConnected()
	s.apply()
	s.update(func(cr *v1alpha1.Controller) {
		cr.Spec.ReconciliationPolicy = &v1alpha1.ReconciliationPolicy{Mode: mode}
	})
	s.seed()[cascSeedRBACKey] = approvedRBAC
	if s.seedMessage() != "approved" || s.get().Status.LastDesiredPushAt == nil {
		t.Fatalf("seed = %q, want the delivered content", s.seed())
	}
	return s
}

func (s *approvedStart) get() *v1alpha1.Controller {
	s.t.Helper()
	return storedController(s.t, s.client)
}

func (s *approvedStart) update(change func(*v1alpha1.Controller)) {
	s.t.Helper()
	cr := s.get()
	change(cr)
	crdstore.MustSeed(s.client.store, cr)
}

func (s *approvedStart) tick() {
	s.t.Helper()
	if _, err := s.rec.Reconcile(context.Background(), mineRequest); err != nil {
		s.t.Fatalf("reconcile: %v", err)
	}
}

// toConnected ticks until the controller is Connected, and once more, so
// the Connected handler ran with the present inputs.
func (s *approvedStart) toConnected() {
	s.t.Helper()
	for i := 0; i < 8; i++ {
		s.tick()
		if s.get().Status.Phase == v1alpha1.ControllerPhaseConnected {
			s.tick()
			return
		}
	}
	s.t.Fatalf("phase = %s after 8 ticks, want Connected", s.get().Status.Phase)
}

// apply answers the last push with a success and runs the tick that reads it.
func (s *approvedStart) apply() {
	s.t.Helper()
	s.tr.applied = s.tr.lastDesired
	s.tr.drainResults = []*mitev1.CommandResult{
		mkDSR(true, true, true, true, "", "", "", "", s.tr.lastDesired.DesiredStateHash)}
	s.tick()
	s.tr.drainResults = nil
}

func (s *approvedStart) setBundle(message, plugin string) {
	content := s.client.configMapData["test-bundle-content"]
	content["jenkins.yaml"] = "jenkins:\n  systemMessage: \"" + message + "\""
	content["plugins.yaml"] = ""
	if plugin != "" {
		content["plugins.yaml"] = "plugins:\n  - artifactId: " + plugin + "\n    version: \"1.0\"\n"
	}
}

// sleepAndWake hibernates the controller, runs during, and wakes it the way
// the hibernation door, a webhook replay, and a ledger action do.
func (s *approvedStart) sleepAndWake(during func()) {
	s.t.Helper()
	if err := s.rec.HibernateController(context.Background(), "ns", "mine"); err != nil {
		s.t.Fatalf("hibernate: %v", err)
	}
	s.tick()
	if got := s.get().Status.Phase; got != v1alpha1.ControllerPhaseHibernated {
		s.t.Fatalf("phase = %s, want Hibernated", got)
	}
	during()
	s.rec.WakeHibernatedController(context.Background(), "ns", "mine")
	s.tr.epoch++
	s.toConnected()
}

func (s *approvedStart) seed() map[string]string {
	return s.client.configMapData[cascConfigMapName(testPrefixFor("mine"))]
}

func (s *approvedStart) seedMessage() string {
	for _, message := range []string{"approved", "waiting"} {
		if strings.Contains(s.seed()[cascSeedConfigKey], message) {
			return message
		}
	}
	return ""
}

func (s *approvedStart) pluginList() string {
	return s.client.configMapData[testPrefixFor("mine")+"-plugins"]["plugins.txt"]
}

// checkPod fails unless the pod of the last StatefulSet write starts with
// the message and with or without the plugin "waiting-plugin", and unless
// both pod-template hashes describe the two ConfigMaps.
func (s *approvedStart) checkPod(message string, plugin bool) {
	s.t.Helper()
	if got := s.seedMessage(); got != message {
		s.t.Errorf("config.yaml of the pod start = %q, want %q", got, message)
	}
	if got := s.seed()[cascSeedRealmKey]; got != generateRealmDocument() {
		s.t.Errorf("realm.yaml = %q, want the generated document", got)
	}
	if got := strings.Contains(s.pluginList(), "waiting-plugin"); got != plugin {
		s.t.Errorf("the plugin list holds waiting-plugin = %v, want %v", got, plugin)
	}
	live := s.client.liveSpec()
	seed := maps.Clone(s.seed())
	delete(seed, cascPushedConfigKey)
	delete(seed, cascPushedRBACKey)
	if live.CascContentHash != cascContentHash(seed) {
		s.t.Error("the pod template does not carry the hash of the seed")
	}
	if live.PluginsChecksum != sha256Hex([]byte(s.pluginList())) {
		s.t.Error("the pod template does not carry the checksum of the plugin list")
	}
}

// checkWaiting fails unless the status names the JCasC change and the
// plugin roll as waiting.
func (s *approvedStart) checkWaiting() {
	s.t.Helper()
	st := s.get().Status
	if st.PendingRestart == nil || !slices.Contains(st.PendingRestart.Changes, "config") {
		s.t.Errorf("pendingRestart = %+v, want the JCasC change", st.PendingRestart)
	}
	if st.PendingPluginRoll == nil || !reflect.DeepEqual(st.PendingPluginRoll.Changes, []string{"+waiting-plugin:1.0"}) {
		s.t.Errorf("pendingPluginRoll = %+v, want the added plugin", st.PendingPluginRoll)
	}
}

func (s *approvedStart) rollPending() bool {
	c := findCondition(s.get().Status.Conditions, v1alpha1.ConditionPluginRollPending)
	return c != nil && c.Status == metav1.ConditionTrue
}

func (s *approvedStart) approve(action string) {
	s.t.Helper()
	if err := s.rec.ApproveRestart(context.Background(), "", "ns", "mine", action, ""); err != nil {
		s.t.Fatalf("approve %s: %v", action, err)
	}
}

// TestReconcile_ManualPodStartKeepsTheApprovedContent pins that each pod
// start in manual mode boots the content that was approved last, that the
// status then names the change that waits, and that one approval for each
// part applies it. An approved plugin roll starts a pod while the JCasC
// change still waits, so that pod keeps the approved JCasC too.
func TestReconcile_ManualPodStartKeepsTheApprovedContent(t *testing.T) {
	change := func(s *approvedStart) { s.setBundle("waiting", "waiting-plugin") }
	for name, start := range map[string]func(s *approvedStart){
		"wake after a change during the sleep": func(s *approvedStart) {
			s.sleepAndWake(func() { change(s) })
		},
		"wake after a sleep with a waiting change": func(s *approvedStart) {
			change(s)
			s.tick()
			before := s.get().Status
			s.sleepAndWake(func() {})
			after := s.get().Status
			if !reflect.DeepEqual(before.PendingRestart, after.PendingRestart) ||
				!reflect.DeepEqual(before.PendingPluginRoll, after.PendingPluginRoll) {
				s.t.Errorf("waiting change after the wake = %+v, %+v, want %+v, %+v",
					after.PendingRestart, after.PendingPluginRoll, before.PendingRestart, before.PendingPluginRoll)
			}
		},
		"wake by a person": func(s *approvedStart) {
			if err := s.rec.HibernateController(context.Background(), "ns", "mine"); err != nil {
				s.t.Fatalf("hibernate: %v", err)
			}
			s.tick()
			change(s)
			if err := s.rec.WakeControllerAction(context.Background(), "ns", "mine"); err != nil {
				s.t.Fatalf("wake: %v", err)
			}
			s.tr.epoch++
			s.toConnected()
		},
		"power on": func(s *approvedStart) {
			s.update(func(cr *v1alpha1.Controller) { cr.Spec.PowerState = "Stopped" })
			s.tick()
			change(s)
			s.update(func(cr *v1alpha1.Controller) { cr.Spec.PowerState = "Running" })
			s.tr.epoch++
			s.toConnected()
		},
		"mite image change": func(s *approvedStart) {
			change(s)
			s.tick()
			s.update(func(cr *v1alpha1.Controller) { cr.Spec.MiteSpec = &v1alpha1.MiteSpec{Image: "example/mite:next"} })
			s.tr.epoch++
			s.toConnected()
			if got := s.client.liveSpec().MiteImage; got != "example/mite:next" {
				s.t.Fatalf("mite image = %q, want the pod roll", got)
			}
		},
		"resource change": func(s *approvedStart) {
			change(s)
			s.tick()
			s.update(func(cr *v1alpha1.Controller) {
				cr.Spec.Resources = &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("3Gi")},
				}
			})
			s.tr.epoch++
			s.toConnected()
			if s.client.liveSpec().Resources == nil {
				s.t.Fatal("the pod did not roll to the new resources")
			}
		},
		"retry after a failed provisioning": func(s *approvedStart) {
			change(s)
			s.tick()
			s.update(func(cr *v1alpha1.Controller) { cr.Status.Phase = v1alpha1.ControllerPhaseFailed })
			s.tr.epoch++
			s.toConnected()
		},
		"reprovision while connected": func(s *approvedStart) {
			change(s)
			s.tick()
			if err := s.rec.ReprovisionAction(context.Background(), "ns", "mine"); err != nil {
				s.t.Fatalf("reprovision: %v", err)
			}
			writes := len(s.client.stsSpecs)
			s.tick()
			s.toConnected()
			if len(s.client.stsSpecs) == writes {
				s.t.Fatal("the reprovision ran no provisioning pass")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
			sends := s.tr.sends
			start(s)
			s.checkPod("approved", false)
			s.checkWaiting()
			if got := s.seed()[cascSeedRBACKey]; got != approvedRBAC {
				t.Errorf("rbac.yaml of the pod start = %q, want the approved one", got)
			}
			if s.tr.sends != sends {
				t.Errorf("sends = %d, want %d: the change has no approval", s.tr.sends, sends)
			}
			if name != "reprovision while connected" {
				s.checkHeldNotices()
			}

			s.approve("plugin-roll")
			s.toConnected()
			s.checkPod("approved", true)
			st := s.get().Status
			if s.rollPending() || st.PendingPluginRoll != nil || st.ApprovedPluginRollChecksum != "" {
				t.Errorf("plugin roll after its approval = %+v, condition pending = %v, want none", st.PendingPluginRoll, s.rollPending())
			}
			if st.PendingRestart == nil {
				t.Error("the approval of the plugin roll removed the waiting JCasC change")
			}

			s.approve("reload")
			s.apply()
			if s.seedMessage() != "waiting" || s.get().Status.PendingRestart != nil {
				t.Errorf("after the approval: seed %q, pendingRestart %+v, want the change applied", s.seedMessage(), s.get().Status.PendingRestart)
			}
		})
	}
}

// TestReconcile_IdlePodStartKeepsTheApprovedPlugins pins that a wake in idle
// mode holds a plugin roll and nothing else, because idle mode needs an
// approval only for a plugin roll.
func TestReconcile_IdlePodStartKeepsTheApprovedPlugins(t *testing.T) {
	s := newApprovedStart(t, v1alpha1.ReconciliationModeIdle)
	s.sleepAndWake(func() { s.setBundle("waiting", "waiting-plugin") })
	s.checkPod("waiting", false)
	st := s.get().Status
	if st.PendingPluginRoll == nil || !s.rollPending() || st.PendingRestart != nil {
		t.Fatalf("pendingPluginRoll = %+v, pendingRestart = %+v, want only the plugin roll", st.PendingPluginRoll, st.PendingRestart)
	}
	s.approve("plugin-roll")
	s.toConnected()
	s.checkPod("waiting", true)
}

// TestReconcile_PluginChangeTakenBackEndsThePendingRoll pins that a pending
// roll of a pod start ends when the present set is the installed set again.
func TestReconcile_PluginChangeTakenBackEndsThePendingRoll(t *testing.T) {
	s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
	s.sleepAndWake(func() { s.setBundle("waiting", "waiting-plugin") })
	if !s.rollPending() {
		t.Fatal("the wake raised no pending plugin roll")
	}
	s.setBundle("approved", "")
	s.tick()
	if st := s.get().Status; s.rollPending() || st.PendingPluginRoll != nil {
		t.Fatalf("pendingPluginRoll = %+v, condition pending = %v, want none", st.PendingPluginRoll, s.rollPending())
	}
}

// TestReconcile_PodStartTakesThePresentContent pins the starts that a held
// change does not reach: a reprovision request during the sleep, and another
// Jenkins image. A second provisioning pass changes nothing.
func TestReconcile_PodStartTakesThePresentContent(t *testing.T) {
	for name, during := range map[string]func(s *approvedStart){
		"reprovision request": func(s *approvedStart) {
			if err := s.rec.ReprovisionAction(context.Background(), "ns", "mine"); err != nil {
				s.t.Fatalf("reprovision: %v", err)
			}
			s.tick()
			if s.get().Annotations[annotationForceReprovision] == "" {
				s.t.Fatal("the sleeping controller consumed the request")
			}
		},
		"another Jenkins image": func(s *approvedStart) {
			s.t.Setenv("VARROA_JENKINS_IMAGE_REPOSITORY", "registry.example/jenkins")
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
			s.sleepAndWake(func() {
				s.setBundle("waiting", "waiting-plugin")
				during(s)
			})
			s.checkPod("waiting", true)
			st := s.get().Status
			if st.PendingPluginRoll != nil || s.rollPending() {
				t.Errorf("pendingPluginRoll = %+v, condition pending = %v, want none: the pod has the plugins", st.PendingPluginRoll, s.rollPending())
			}
			// The items are not in the seed, so the change still waits.
			if st.PendingRestart == nil {
				t.Error("pendingRestart is not set, but the mite did not get the change")
			}
			if s.get().Annotations[annotationForceReprovision] != "" {
				t.Error("the reprovision request is still armed")
			}

			s.update(func(cr *v1alpha1.Controller) { cr.Status.Phase = v1alpha1.ControllerPhaseProvisioning })
			s.toConnected()
			s.checkPod("waiting", true)
		})
	}
}

// TestReconcile_ImageRollOfAnAwakeControllerTakesThePresentContent pins that
// a pod that rolls to another Jenkins image starts with the present JCasC,
// RBAC, and plugins, and that the status then names no plugin roll.
func TestReconcile_ImageRollOfAnAwakeControllerTakesThePresentContent(t *testing.T) {
	s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
	s.setBundle("waiting", "waiting-plugin")
	s.tick()
	s.checkWaiting()
	t.Setenv("VARROA_JENKINS_IMAGE_REPOSITORY", "registry.example/jenkins")
	s.tr.epoch++
	s.toConnected()
	if got := s.client.liveSpec().JenkinsImage; !strings.HasPrefix(got, "registry.example/jenkins:") {
		t.Fatalf("jenkins image = %q, want the roll", got)
	}
	s.checkPod("waiting", true)
	st := s.get().Status
	if st.PendingPluginRoll != nil || s.rollPending() {
		t.Errorf("pendingPluginRoll = %+v, condition pending = %v, want none: the pod has the plugins", st.PendingPluginRoll, s.rollPending())
	}
	if st.PendingRestart == nil {
		t.Error("pendingRestart is not set, but the mite did not get the change")
	}
}

// TestReconcile_FirstStartTakesThePresentContent pins that a controller that
// got no push yet has no approved content to keep.
func TestReconcile_FirstStartTakesThePresentContent(t *testing.T) {
	s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
	s.update(func(cr *v1alpha1.Controller) {
		cr.Status = v1alpha1.ControllerStatus{Phase: v1alpha1.ControllerPhasePending}
	})
	s.client.stsSpecs = nil
	s.setBundle("waiting", "waiting-plugin")
	s.toConnected()
	s.checkPod("waiting", true)
}

// TestHandleProvisioning_CellTakesThePresentContent pins that a cell pod in
// manual mode starts with the present content. A cell has no copy of its
// items, so approved content alone cannot start it.
func TestHandleProvisioning_CellTakesThePresentContent(t *testing.T) {
	client := newTestClientWithBundle()
	client.stsFromSpec = true
	client.existingSecrets[cells.PoolSecretName(cellSecretsTestPool)] = completePoolStore(t)
	cr := poolCellFor()
	cr.Spec.ReconciliationPolicy = &v1alpha1.ReconciliationPolicy{Mode: v1alpha1.ReconciliationModeManual}
	pushed := metav1Now()
	cr.Status.LastDesiredPushAt = &pushed
	rec := poolCellReconciler(client, cr)
	pass := func() (seed, plugins string) {
		t.Helper()
		if err := rec.handleProvisioning(context.Background(), cr); err != nil {
			t.Fatalf("provisioning pass: %v", err)
		}
		pre := controllerPrefix(cr)
		return client.configMapData[cascConfigMapName(pre)][cascSeedConfigKey], client.configMapData[pre+"-plugins"]["plugins.txt"]
	}
	pass()
	content := client.configMapData["test-bundle-content"]
	content["jenkins.yaml"] = "jenkins:\n  systemMessage: \"waiting\""
	content["plugins.yaml"] = "plugins:\n  - artifactId: waiting-plugin\n    version: \"1.0\"\n"
	if seed, plugins := pass(); !strings.Contains(seed, "waiting") || !strings.Contains(plugins, "waiting-plugin") {
		t.Fatalf("seed = %q, plugins = %q, want the present content", seed, plugins)
	}
}

// TestReconcile_PodStartReadFaultWritesNoContent pins that a failed read of
// the StatefulSet or of the existing content blocks the pass before a write.
// A pass that guessed would start the pod with a change that waits, and a
// failed image change could not put the existing content back.
func TestReconcile_PodStartReadFaultWritesNoContent(t *testing.T) {
	fault := errors.New("the server is currently unable to handle the request")
	for name, tc := range map[string]struct {
		set    func(s *approvedStart, err error)
		reason string
		image  string // the Jenkins image repository during the fault
	}{
		"images":      {func(s *approvedStart, err error) { s.client.stsImagesErr = err }, v1alpha1.ReasonReconcileBlockedStatefulSetCreateFailed, ""},
		"checksum":    {func(s *approvedStart, err error) { s.client.stsChecksumErr = err }, v1alpha1.ReasonReconcileBlockedStatefulSetCreateFailed, ""},
		"plugin list": {func(s *approvedStart, err error) { s.rec.client = configMapFault{s.client, "-plugins", err} }, v1alpha1.ReasonReconcileBlockedPluginsConfigMapFailed, ""},
		"seed":        {func(s *approvedStart, err error) { s.rec.client = configMapFault{s.client, "-casc", err} }, v1alpha1.ReasonReconcileBlockedCascConfigMapFailed, ""},
		"plugin list of another image": {func(s *approvedStart, err error) { s.rec.client = configMapFault{s.client, "-plugins", err} },
			v1alpha1.ReasonReconcileBlockedPluginsConfigMapFailed, "registry.example/jenkins"},
		"seed of another image": {func(s *approvedStart, err error) { s.rec.client = configMapFault{s.client, "-casc", err} },
			v1alpha1.ReasonReconcileBlockedCascConfigMapFailed, "registry.example/jenkins"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
			s.setBundle("waiting", "waiting-plugin")
			s.update(func(cr *v1alpha1.Controller) { cr.Status.Phase = v1alpha1.ControllerPhaseProvisioning })
			t.Setenv("VARROA_JENKINS_IMAGE_REPOSITORY", tc.image)
			writes := len(s.client.stsSpecs)
			tc.set(s, fault)
			if _, err := s.rec.Reconcile(context.Background(), mineRequest); !errors.Is(err, fault) {
				t.Fatalf("reconcile error = %v, want the read fault", err)
			}
			if s.seedMessage() != "approved" || strings.Contains(s.pluginList(), "waiting-plugin") {
				t.Fatalf("seed = %q, plugins = %q, want both as before the pass", s.seed(), s.pluginList())
			}
			if len(s.client.stsSpecs) != writes {
				t.Fatal("the pass wrote the StatefulSet")
			}
			c := findCondition(s.get().Status.Conditions, v1alpha1.ConditionReconcileBlocked)
			if c == nil || c.Status != metav1.ConditionTrue || c.Reason != tc.reason {
				t.Fatalf("ReconcileBlocked = %+v, want True/%s", c, tc.reason)
			}

			t.Setenv("VARROA_JENKINS_IMAGE_REPOSITORY", "")
			tc.set(s, nil)
			s.toConnected()
			s.checkPod("approved", false)
			s.checkWaiting()
		})
	}
}

// configMapFault fails each read of the ConfigMap with the suffix while err
// is set.
type configMapFault struct {
	*testClient
	suffix string
	err    error
}

func (c configMapFault) GetConfigMap(ctx context.Context, name, namespace string) (map[string]string, error) {
	if c.err != nil && strings.HasSuffix(name, c.suffix) {
		return nil, c.err
	}
	return c.testClient.GetConfigMap(ctx, name, namespace)
}

// TestReconcile_ApprovedPluginRollSurvivesAFailedPass pins that an approved
// roll still rolls the pod when the pass that consumed the approval wrote
// the plugin list and then failed.
func TestReconcile_ApprovedPluginRollSurvivesAFailedPass(t *testing.T) {
	s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
	s.setBundle("waiting", "waiting-plugin")
	s.tick()
	s.approve("plugin-roll")
	s.tick()
	s.client.createStsErr = errors.New("admission webhook refused the request")
	if _, err := s.rec.Reconcile(context.Background(), mineRequest); err == nil {
		t.Fatal("the StatefulSet write did not fail")
	}
	s.client.createStsErr = nil
	s.toConnected()
	s.checkPod("approved", true)
	if st := s.get().Status; st.PendingPluginRoll != nil || s.rollPending() {
		t.Fatalf("pendingPluginRoll = %+v, condition pending = %v, want none", st.PendingPluginRoll, s.rollPending())
	}
}

func TestCascSeedApproved(t *testing.T) {
	current := map[string]string{cascSeedRealmKey: "realm-new", cascSeedConfigKey: "config-new", cascSeedRBACKey: "rbac-new"}
	for _, tc := range []struct {
		name           string
		existing, want map[string]string
	}{
		{"both documents stay",
			map[string]string{cascSeedRealmKey: "realm-old", cascSeedConfigKey: "config-old", cascSeedRBACKey: "rbac-old"},
			map[string]string{cascSeedRealmKey: "realm-new", cascSeedConfigKey: "config-old", cascSeedRBACKey: "rbac-old"}},
		{"an absent rbac.yaml stays absent",
			map[string]string{cascSeedConfigKey: "config-old"},
			map[string]string{cascSeedRealmKey: "realm-new", cascSeedConfigKey: "config-old"}},
		{"no seed", nil, current},
		{"a seed with no config.yaml", map[string]string{cascSeedRBACKey: "rbac-old"}, current},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := cascSeedApproved(current, tc.existing); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("cascSeedApproved = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestReconcile_LateVerdictAdvancesTheSeed pins that a pod start keeps the
// last push that Jenkins accepted, also when the bundle changed again before
// the operator read the verdict, and when the verdict got lost.
func TestReconcile_LateVerdictAdvancesTheSeed(t *testing.T) {
	for name, tc := range map[string]struct {
		answer func(s *approvedStart)
		want   string
	}{
		"the verdict arrives after the edit": {func(s *approvedStart) { s.apply() }, "second"},
		"the operator restarts and loses the verdict": {func(s *approvedStart) {
			s.tr.applied = s.tr.lastDesired
			restarted := newTestReconciler(s.client)
			restarted.miteTransport = s.tr
			s.rec = restarted
			s.tick()
		}, "second"},
		"the pod rolls before the operator reads the verdict": {func(s *approvedStart) {
			s.tr.applied = s.tr.lastDesired
			s.update(func(cr *v1alpha1.Controller) { cr.Status.Phase = v1alpha1.ControllerPhaseProvisioning })
		}, "second"},
		"Jenkins refuses the push": {func(s *approvedStart) {
			s.tr.drainResults = []*mitev1.CommandResult{
				mkDSR(false, true, true, true, "refused", "", "", "", s.tr.lastDesired.DesiredStateHash)}
			s.tick()
			s.tr.drainResults = nil
		}, "approved"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
			s.setBundle("second", "")
			s.tick()
			s.approve("reload")
			if got := s.seed()[cascSeedConfigKey]; !strings.Contains(got, "approved") {
				t.Fatalf("seed = %q before the verdict, want the earlier content", got)
			}
			s.setBundle("waiting", "")
			tc.answer(s)
			if s.get().Status.Phase == v1alpha1.ControllerPhaseConnected {
				if got := s.seed()[cascSeedConfigKey]; !strings.Contains(got, tc.want) {
					t.Errorf("seed after the verdict = %q, want %s", got, tc.want)
				}
				s.sleepAndWake(func() {})
			} else {
				s.toConnected()
			}
			seed := s.seed()
			if got := seed[cascSeedConfigKey]; !strings.Contains(got, tc.want) {
				t.Errorf("config.yaml of the pod start = %q, want %s", got, tc.want)
			}
			if _, ok := seed[cascPushedConfigKey]; ok == (tc.want == "second") {
				t.Errorf("a pushed copy exists = %v, want one only without an accepted verdict", ok)
			}
			if s.get().Status.PendingRestart == nil {
				t.Error("the later edit does not wait for an approval")
			}
		})
	}
}

// TestReconcile_EarlierVerdictKeepsALaterPush pins that the verdict of an
// earlier push does not remove the stored documents of a later one. The
// bundle went back to the earlier content, so the tick reads that verdict.
func TestReconcile_EarlierVerdictKeepsALaterPush(t *testing.T) {
	s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
	push := func(message string) *mitev1.DesiredStateCommand {
		s.setBundle(message, "")
		s.tick()
		s.approve("reload")
		return s.tr.lastDesired
	}
	second := push("second")
	third := push("third")

	s.setBundle("second", "")
	s.tr.applied = second
	s.tr.drainResults = []*mitev1.CommandResult{
		mkDSR(true, true, true, true, "", "", "", "", second.DesiredStateHash)}
	s.tick()
	s.tr.drainResults = nil
	if got := s.seed(); !strings.Contains(got[cascSeedConfigKey], "second") || got[cascPushedConfigKey] != third.JcascYaml {
		t.Fatalf("seed = %q, want the second push accepted and the third one stored", got)
	}

	s.tr.applied = third
	s.sleepAndWake(func() {})
	if got := s.seed()[cascSeedConfigKey]; got != third.JcascYaml {
		t.Fatalf("config.yaml of the pod start = %q, want the last push that Jenkins accepted", got)
	}
}

// TestReconcile_RefusedPushOnANewImageStaysOutOfTheSeed pins that the digest
// of an apply on the old Jenkins image proves nothing about a push to the new
// one. The mite keeps that digest on the volume.
func TestReconcile_RefusedPushOnANewImageStaysOutOfTheSeed(t *testing.T) {
	s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
	s.setBundle("waiting", "")
	t.Setenv("VARROA_JENKINS_IMAGE_REPOSITORY", "registry.example/jenkins")
	s.tr.epoch++
	s.toConnected()
	if got := s.seedMessage(); got != "waiting" {
		t.Fatalf("seed after the image change = %q, want the present content", got)
	}

	// The bundle goes back to the content that the old image accepted last.
	s.setBundle("approved", "")
	s.tr.epoch++
	sends := s.tr.sends
	s.tick()
	if s.tr.sends == sends {
		t.Fatal("the content got no push")
	}
	s.tick() // no verdict yet
	s.tr.drainResults = []*mitev1.CommandResult{
		mkDSR(false, true, true, true, "refused", "", "", "", s.tr.lastDesired.DesiredStateHash)}
	s.tick()
	s.tr.drainResults = nil
	s.tick()
	if got := s.seedMessage(); got != "waiting" {
		t.Fatalf("seed = %q, want the content that the present Jenkins booted", got)
	}
}

// TestPushedSeedKeysAreNoJCasCFiles pins why Jenkins never reads the pushed
// documents. casc-seed copies each key of the ConfigMap into the directory of
// CASC_JENKINS_CONFIG, and the plugin takes only the files that match
// "glob:**.{yml,yaml,YAML,YML}" (ConfigurationAsCode.YAML_FILES_PATTERN).
func TestPushedSeedKeysAreNoJCasCFiles(t *testing.T) {
	loads := func(name string) bool {
		return slices.Contains([]string{".yml", ".yaml", ".YAML", ".YML"}, filepath.Ext(name))
	}
	for key, pushedKey := range cascPushedDocs {
		if !loads(key) || loads(pushedKey) {
			t.Errorf("JCasC loads %s = %v, %s = %v, want only the first", key, loads(key), pushedKey, loads(pushedKey))
		}
	}

	c, dyn := newFakeStsClient()
	spec := baseCascHashSpec("test-pushed", "deadbeef")
	spec.CascConfigMap = "test-pushed-casc"
	if err := c.CreateStatefulSet(context.Background(), spec, noStatefulSetFence); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := dyn.Resource(stsGVR).Namespace("ns").Get(context.Background(), "test-pushed", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	raw, err := got.MarshalJSON()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var sts appsv1.StatefulSet
	if err := json.Unmarshal(raw, &sts); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	pod := sts.Spec.Template.Spec
	if !slices.ContainsFunc(pod.InitContainers, func(c corev1.Container) bool {
		return c.Name == "casc-seed" && slices.Equal(c.Args, []string{"cp /var/run/varroa/casc/* /var/jenkins_home/casc/"})
	}) {
		t.Error("casc-seed does not copy the ConfigMap into the CASC directory")
	}
	for _, c := range pod.Containers {
		if slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == "casc-config" }) {
			t.Errorf("container %s mounts the seed ConfigMap itself", c.Name)
		}
	}
	if !slices.ContainsFunc(pod.Containers, func(c corev1.Container) bool {
		return slices.Contains(c.Env, corev1.EnvVar{Name: "CASC_JENKINS_CONFIG", Value: "/var/jenkins_home/casc"})
	}) {
		t.Error("CASC_JENKINS_CONFIG does not name the CASC directory")
	}
}

// TestUpdatePushedSeed_StoresNothingForACell pins that the command of a cell,
// which carries credential values, never enters the seed ConfigMap.
func TestUpdatePushedSeed_StoresNothingForACell(t *testing.T) {
	s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
	cr := s.get()
	cr.Spec.Cell = &v1alpha1.CellSpec{Enabled: true}
	before := maps.Clone(s.seed())
	s.rec.updatePushedSeed(context.Background(), cr,
		&mitev1.DesiredStateCommand{JcascYaml: "password: secret"})
	if !maps.Equal(before, s.seed()) {
		t.Fatalf("seed = %v, want no change", s.seed())
	}
}

// TestReconcile_MissingApprovedContentTakesThePresentContent pins the start
// with no stored copy of the approved content. The other object keeps its
// approved content, and one Error line names the missing one.
func TestReconcile_MissingApprovedContentTakesThePresentContent(t *testing.T) {
	for suffix, want := range map[string]struct {
		message string
		plugin  bool
	}{
		"-casc":    {"waiting", false},
		"-plugins": {"approved", true},
	} {
		t.Run(suffix, func(t *testing.T) {
			s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
			var logs bytes.Buffer
			s.rec.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelError}))
			s.setBundle("waiting", "waiting-plugin")
			s.update(func(cr *v1alpha1.Controller) { cr.Status.Phase = v1alpha1.ControllerPhaseProvisioning })
			name := testPrefixFor("mine") + suffix
			delete(s.client.configMapData, name)
			s.rec.client = configMapFault{s.client, suffix,
				apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, name)}
			s.tick()
			s.checkPod(want.message, want.plugin)
			if got := logs.String(); !strings.Contains(got, "configMap="+name) || !strings.Contains(got, "controller=ns/mine") {
				t.Errorf("error log = %q, want the controller and %s", got, name)
			}
		})
	}
}

// TestReconcile_FailedImageRollPutsTheApprovedContentBack pins that a pass
// that fails before it changes the image leaves no waiting change in the two
// ConfigMaps, and that a write that failed but reached the StatefulSet keeps
// the content of the new image.
func TestReconcile_FailedImageRollPutsTheApprovedContentBack(t *testing.T) {
	s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
	s.setBundle("waiting", "waiting-plugin")
	s.tick()
	image := s.client.liveSpec().JenkinsImage
	t.Setenv("VARROA_JENKINS_IMAGE_REPOSITORY", "registry.example/jenkins")
	s.client.createStsErr = errors.New("admission webhook refused the request")
	s.tick()
	if _, err := s.rec.Reconcile(context.Background(), mineRequest); err == nil {
		t.Fatal("the StatefulSet write did not fail")
	}
	if got := s.client.liveSpec().JenkinsImage; got != image {
		t.Fatalf("jenkins image = %q, want the old one", got)
	}
	if s.seedMessage() != "approved" || s.seed()[cascSeedRBACKey] != approvedRBAC || strings.Contains(s.pluginList(), "waiting-plugin") {
		t.Fatalf("seed = %q, plugins = %q, want both as before the image change", s.seed(), s.pluginList())
	}

	// The image change is taken back.
	t.Setenv("VARROA_JENKINS_IMAGE_REPOSITORY", "")
	s.client.createStsErr = nil
	s.toConnected()
	s.checkPod("approved", false)
	s.checkWaiting()

	t.Setenv("VARROA_JENKINS_IMAGE_REPOSITORY", "registry.example/jenkins")
	s.rec.client = lostWriteAnswer{s.client}
	s.tick()
	if _, err := s.rec.Reconcile(context.Background(), mineRequest); err == nil {
		t.Fatal("the answer of the StatefulSet write is not an error")
	}
	s.checkPod("waiting", true)
}

// TestReconcile_FailedImageRollPutsEachConfigMapBack pins that a failed
// put-back of one ConfigMap does not keep the other one from its own.
func TestReconcile_FailedImageRollPutsEachConfigMapBack(t *testing.T) {
	for _, suffix := range []string{"-plugins", "-casc"} {
		t.Run(suffix, func(t *testing.T) {
			s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
			var logs bytes.Buffer
			s.rec.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelError}))
			s.setBundle("waiting", "waiting-plugin")
			t.Setenv("VARROA_JENKINS_IMAGE_REPOSITORY", "registry.example/jenkins")
			s.update(func(cr *v1alpha1.Controller) { cr.Status.Phase = v1alpha1.ControllerPhaseProvisioning })
			s.rec.client = &putBackFault{testClient: s.client, suffix: suffix}
			if _, err := s.rec.Reconcile(context.Background(), mineRequest); err == nil {
				t.Fatal("the StatefulSet write did not fail")
			}
			if got := s.seedMessage() == "approved"; got != (suffix != "-casc") {
				t.Errorf("the seed is back = %v", got)
			}
			if got := !strings.Contains(s.pluginList(), "waiting-plugin"); got != (suffix != "-plugins") {
				t.Errorf("the plugin list is back = %v", got)
			}
			if name := testPrefixFor("mine") + suffix; !strings.Contains(logs.String(), "configMap="+name) {
				t.Errorf("error log = %q, want %s", logs.String(), name)
			}
		})
	}
}

// putBackFault fails the StatefulSet write, and then each write of the
// ConfigMap with the suffix.
type putBackFault struct {
	*testClient
	suffix string
	failed bool
}

func (c *putBackFault) CreateStatefulSet(context.Context, StatefulSetSpec, func(context.Context) error) error {
	c.failed = true
	return errors.New("admission webhook refused the request")
}

func (c *putBackFault) CreateOrUpdateConfigMap(ctx context.Context, name, namespace string, data map[string]string, owners ...metav1.OwnerReference) error {
	if c.failed && strings.HasSuffix(name, c.suffix) {
		return errors.New("the put-back failed")
	}
	return c.testClient.CreateOrUpdateConfigMap(ctx, name, namespace, data, owners...)
}

// lostWriteAnswer writes the StatefulSet and then answers an error.
type lostWriteAnswer struct{ *testClient }

func (c lostWriteAnswer) CreateStatefulSet(ctx context.Context, spec StatefulSetSpec, fence func(context.Context) error) error {
	if err := c.testClient.CreateStatefulSet(ctx, spec, fence); err != nil {
		return err
	}
	return errors.New("the answer of the write got lost")
}

// TestReconcile_FirstStartTakesACorrectedPluginList pins that a first start
// that cannot install its plugins takes the corrected list without an
// approval, because no pod of the controller started yet.
func TestReconcile_FirstStartTakesACorrectedPluginList(t *testing.T) {
	s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
	s.update(func(cr *v1alpha1.Controller) {
		cr.Status = v1alpha1.ControllerStatus{Phase: v1alpha1.ControllerPhaseProvisioning}
	})
	s.setBundle("waiting", "waiting-plugin")
	s.tick()
	s.checkPod("waiting", true)
	if st := s.get().Status; st.PendingPluginRoll != nil || s.rollPending() {
		t.Fatalf("pendingPluginRoll = %+v, want none", st.PendingPluginRoll)
	}
}
