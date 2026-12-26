package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// annotationPluginsChecksum is the pod-template annotation with the checksum
// of the plugin list that the pod starts with.
const annotationPluginsChecksum = "varroa.dev/plugins-checksum"

// maxWaitingOn bounds status.rollout.waitingOn.
const maxWaitingOn = 10

// rolloutHold is the answer of the rollout pause and of the wave gate for one
// pass. A held controller applies nothing of the target bundle version: no
// JCasC, RBAC, or items, no plugin roll, and no new content at a pod start.
type rolloutHold struct {
	bundle    bundleIdentity
	target    string
	paused    bool
	waitingOn []string
	// waveOpen is true when the wave gate ran and found every earlier wave
	// healthy.
	waveOpen bool
	// err is a failed read of a gate input. It proves nothing, so it holds.
	err error
}

func (h rolloutHold) active() bool {
	return h.paused || len(h.waitingOn) > 0 || h.err != nil
}

// reason names the cause of the hold for a condition message.
func (h rolloutHold) reason() string {
	switch {
	case h.paused:
		return "held by the rollout pause of bundle " + h.bundle.Namespace + "/" + h.bundle.Name
	case len(h.waitingOn) > 0:
		return "held until the earlier rollout waves are healthy"
	default:
		return RolloutGatesUnreadCause
	}
}

// rolloutHoldFor decides whether a rollout pause or an earlier wave holds the
// bundle version target on cr. The pause applies in each mode and wins over
// the rollout override. The wave gate does not apply in manual mode, because
// an approval gates each change there. onRequest is true for an explicit
// reprovision, which passes both gates. A controller that never applied a
// bundle version passes both gates too.
func (r *Reconciler) rolloutHoldFor(ctx context.Context, cr *v1alpha1.Controller, ident bundleIdentity, target string, mode v1alpha1.ReconciliationMode, onRequest bool) rolloutHold {
	h := rolloutHold{bundle: ident, target: target}
	applied := cr.Status.AppliedBundleHash
	if applied == "" || applied == target || onRequest {
		return h
	}
	cb, err := r.getComposedBundle(ctx, ident.Name, ident.Namespace)
	if err != nil {
		h.err = fmt.Errorf("read the rollout pause: %w", err)
		return h
	}
	if target != "" && strings.EqualFold(strings.TrimSpace(cb.Annotations[rolloutPausedAnno]), "true") {
		h.paused = true
		return h
	}
	wave := 0
	if cr.Spec.ReconciliationPolicy != nil {
		wave = cr.Spec.ReconciliationPolicy.RolloutWave
	}
	if wave <= 0 || mode == v1alpha1.ReconciliationModeManual {
		return h
	}
	if strings.EqualFold(strings.TrimSpace(cr.Annotations[v1alpha1.AnnotationRolloutOverride]), "true") {
		r.Logger.Info("rollout-override honored, bypassing wave gate", "controller", cr.Namespace+"/"+cr.Name)
		return h
	}
	h.waveOpen, h.waitingOn, h.err = r.waveGateCleared(ctx, cr, ident, wave, target)
	return h
}

// pluginInstallRequired reports whether the last Connected pass of cr found
// plugins that its pod does not run. The condition stays True through a plugin
// roll and through a failed roll.
func pluginInstallRequired(cr *v1alpha1.Controller) bool {
	c := findCondition(cr.Status.Conditions, v1alpha1.ConditionPluginInstallRequired)
	return c != nil && c.Status == metav1.ConditionTrue
}

// rollsPluginsTo reports whether s left Connected with a plugin change that
// its pod does not run yet, and is not on target. A stopped or a hibernated
// controller has no pod, so it rolls nothing.
func rollsPluginsTo(s *v1alpha1.Controller, target string) bool {
	switch s.Status.Phase {
	case v1alpha1.ControllerPhaseStopped, v1alpha1.ControllerPhaseHibernated:
		return false
	}
	return s.Status.AppliedBundleHash != target && pluginInstallRequired(s)
}

// podWithPlugins returns the pod of cr when it is ready and no plugin roll is
// in flight. The caller has compared the plugins ConfigMap with the desired
// list. The ConfigMap and the StatefulSet change before the pod does, so the
// checksum of the pod must also equal the one of the StatefulSet template. It
// is not compared with the desired list: the template of a controller that an
// earlier release provisioned while a roll waited keeps an older checksum. A
// failed read proves nothing and returns nil.
func (r *Reconciler) podWithPlugins(ctx context.Context, cr *v1alpha1.Controller) *corev1.Pod {
	pod, err := r.client.GetControllerPod(ctx, cr.Namespace, cr.Name)
	var template string
	if err == nil {
		template, err = r.client.GetStatefulSetPluginsChecksum(ctx, controllerPrefix(cr), cr.Namespace)
	}
	if err != nil {
		r.Logger.Warn("read the controller pod for its plugins", "controller", cr.Namespace+"/"+cr.Name, "error", err)
		return nil
	}
	if pod == nil || pod.DeletionTimestamp != nil || !isPodReady(pod) ||
		pod.Annotations[annotationPluginsChecksum] != template {
		return nil
	}
	return pod
}

// podAppliedVersion reports whether the last apply result comes from the pod
// that podWithPlugins returns. A result of an earlier pod says nothing about
// Jenkins with the new plugins, and the operator can read it after the new pod
// is ready. Each new pod gets the desired state again, so its own result
// always follows. A result with no instance decides by its time.
func (r *Reconciler) podAppliedVersion(ctx context.Context, cr *v1alpha1.Controller) bool {
	pod := r.podWithPlugins(ctx, cr)
	if pod == nil {
		return false
	}
	last := cr.Status.LastApplyResult
	if last.Instance != "" {
		return last.Instance == string(pod.UID)
	}
	return !last.Timestamp.Before(&pod.CreationTimestamp)
}

// markRolloutHold records the hold on status. Only one of RolloutPaused and
// RolloutBlocked is True. A hold of a failed read changes no status.
func markRolloutHold(status *v1alpha1.ControllerStatus, h rolloutHold) {
	switch {
	case h.paused:
		status.Rollout = &v1alpha1.RolloutStatus{TargetBundleHash: h.target, Paused: true}
		status.Conditions = setCondition(status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionRolloutPaused,
			Status:  metav1.ConditionTrue,
			Reason:  v1alpha1.ReasonRolloutPaused,
			Message: fmt.Sprintf("rollout paused via annotation on %s/%s", h.bundle.Namespace, h.bundle.Name),
		})
		endCondition(status, v1alpha1.ConditionRolloutBlocked, v1alpha1.ReasonRolloutPaused)
	case len(h.waitingOn) > 0:
		now := metav1Now()
		since := &now
		if prev := status.Rollout; prev != nil && prev.Blocked && prev.TargetBundleHash == h.target && prev.BlockedSince != nil {
			since = prev.BlockedSince
		}
		waitingOn := h.waitingOn
		if len(waitingOn) > maxWaitingOn {
			waitingOn = waitingOn[:maxWaitingOn]
		}
		status.Rollout = &v1alpha1.RolloutStatus{
			TargetBundleHash: h.target,
			Blocked:          true,
			WaitingOn:        waitingOn,
			BlockedSince:     since,
		}
		status.Conditions = setCondition(status.Conditions, v1alpha1.ControllerCondition{
			Type:    v1alpha1.ConditionRolloutBlocked,
			Status:  metav1.ConditionTrue,
			Reason:  v1alpha1.ReasonBlockedByWave,
			Message: fmt.Sprintf("waiting on %d earlier-wave controller(s): %s", len(waitingOn), strings.Join(waitingOn, ", ")),
		})
		endCondition(status, v1alpha1.ConditionRolloutPaused, v1alpha1.ReasonWaveCleared)
	}
}

// raisePendingPluginRoll records a plugin roll that waits for an approval. An
// approval that a person gives during a rollout hold counts after the hold.
func raisePendingPluginRoll(status *v1alpha1.ControllerStatus, checksum string, changes []string) {
	if p := status.PendingPluginRoll; p == nil || p.TargetChecksum != checksum {
		status.PendingPluginRoll = &v1alpha1.PendingPluginRoll{
			TargetChecksum: checksum,
			Since:          metav1Now(),
			Changes:        changes,
		}
	}
}

// endPendingPluginRoll removes a recorded roll that waits only for the end of
// a rollout hold.
func endPendingPluginRoll(status *v1alpha1.ControllerStatus) {
	status.PendingPluginRoll = nil
	endCondition(status, v1alpha1.ConditionPluginRollPending, v1alpha1.ReasonPluginRollHeld)
}

// clearRolloutHold removes a recorded hold when h holds nothing. An opened
// wave gate always records RolloutBlocked as False. A controller that no gate
// ever held gets neither condition.
func clearRolloutHold(status *v1alpha1.ControllerStatus, h rolloutHold) {
	status.Rollout = nil
	endCondition(status, v1alpha1.ConditionRolloutPaused, v1alpha1.ReasonWaveCleared)
	endCondition(status, v1alpha1.ConditionRolloutBlocked, v1alpha1.ReasonWaveCleared)
	if h.waveOpen {
		status.Conditions = setCondition(status.Conditions, v1alpha1.ControllerCondition{
			Type:   v1alpha1.ConditionRolloutBlocked,
			Status: metav1.ConditionFalse,
			Reason: v1alpha1.ReasonWaveCleared,
		})
	}
}

// endCondition sets a condition that is True to False. It adds no condition.
func endCondition(status *v1alpha1.ControllerStatus, ctype v1alpha1.ControllerConditionType, reason string) {
	if c := findCondition(status.Conditions, ctype); c != nil && c.Status == metav1.ConditionTrue {
		status.Conditions = setCondition(status.Conditions, v1alpha1.ControllerCondition{
			Type:   ctype,
			Status: metav1.ConditionFalse,
			Reason: reason,
		})
	}
}

// markProvisioningOnRequest records that an explicit reprovision caused the
// Provisioning phase of cr. One pass consumes the annotation, so the
// provisioning passes that follow and the first push to the new pod read the
// request from this condition. Each other entry to Provisioning writes the
// condition with another reason.
func markProvisioningOnRequest(cr *v1alpha1.Controller) {
	if c := findCondition(cr.Status.Conditions, v1alpha1.ConditionProvisioning); c != nil {
		c.Reason = v1alpha1.ReasonReprovisionRequested
	}
}

// provisioningOnRequest reports whether an explicit reprovision caused this
// provisioning pass.
func provisioningOnRequest(cr *v1alpha1.Controller) bool {
	if cr.Annotations[annotationForceReprovision] != "" {
		return true
	}
	c := findCondition(cr.Status.Conditions, v1alpha1.ConditionProvisioning)
	return c != nil && c.Reason == v1alpha1.ReasonReprovisionRequested
}

// pushOnRequest reports whether the first push after an explicit reprovision
// is still due. That push completes the version that the pod started with, so
// it passes the rollout gates. In manual mode an approval gates the push, so
// the request ends there.
func pushOnRequest(cr *v1alpha1.Controller, mode v1alpha1.ReconciliationMode) bool {
	if mode == v1alpha1.ReconciliationModeManual {
		endReprovisionRequest(cr)
	}
	c := findCondition(cr.Status.Conditions, v1alpha1.ConditionProvisioning)
	return c != nil && c.Reason == v1alpha1.ReasonReprovisionRequested
}

// reprovisionRequest answers the newest reprovision request of cr. It is empty
// for an annotation that holds no canonical time.
func reprovisionRequest(cr *v1alpha1.Controller) string {
	text := cr.Annotations[annotationReprovisionRequest]
	if _, ok := mitev1.ReprovisionStamp(text); !ok {
		return ""
	}
	return text
}

// nextReprovisionRequest answers the stamp of a request that is consumed at
// now. It is later than the stored stamp, also after the clock steps back,
// because an equal stamp is no new request for the mite.
func nextReprovisionRequest(stored string, now time.Time) string {
	if last, ok := mitev1.ReprovisionStamp(stored); ok && !now.After(last) {
		now = last.Add(time.Nanosecond)
	}
	return now.UTC().Format(time.RFC3339Nano)
}

// reprovisionDue reports whether no delivered push of this process carried the
// newest reprovision request of cr. A new process has no record, and it also
// pushes to each mite stream, so an old request causes no extra push.
func (r *Reconciler) reprovisionDue(cr *v1alpha1.Controller) bool {
	r.miteTokenMu.Lock()
	defer r.miteTokenMu.Unlock()
	request := reprovisionRequest(cr)
	return request != "" && request != r.sentReprovision[cr.Namespace+"/"+cr.Name]
}

// markReprovisionSent records that a delivered push carried the newest
// reprovision request of cr.
func (r *Reconciler) markReprovisionSent(cr *v1alpha1.Controller) {
	r.miteTokenMu.Lock()
	defer r.miteTokenMu.Unlock()
	r.sentReprovision[cr.Namespace+"/"+cr.Name] = reprovisionRequest(cr)
}

// endReprovisionRequest ends the request that markProvisioningOnRequest
// recorded, so a later version waits for the gates again.
func endReprovisionRequest(cr *v1alpha1.Controller) {
	c := findCondition(cr.Status.Conditions, v1alpha1.ConditionProvisioning)
	if c != nil && c.Reason == v1alpha1.ReasonReprovisionRequested {
		c.Reason = "ProvisioningStarted"
	}
}
