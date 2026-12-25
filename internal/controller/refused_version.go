package controller

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1 "github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller/pluginlock"
)

// The core-compat gate refuses to build a pod for some Jenkins versions. The
// refused part is a new pod template: it combines the core with the plugins
// and the varroa-mite-auth plugin of the present release. The StatefulSet and
// the ConfigMaps that exist hold a combination that this controller already
// had. While a version is refused, the operator therefore writes none of them,
// and it can still start the pod that they describe. The bootstrap token is no
// part of that combination: the pass writes it, because the mite of the new pod
// registers with it.

// startUnchangedPod scales the StatefulSet of cr up from 0 and changes nothing
// else. exists is false when there is no StatefulSet, so there is no pod to
// start. A scale-up runs the tick fence first, as in createTickStatefulSet.
func (r *Reconciler) startUnchangedPod(ctx context.Context, cr *v1alpha1.Controller) (exists bool, err error) {
	exists, err = r.client.StartStatefulSet(ctx, controllerPrefix(cr), cr.Namespace,
		func(ctx context.Context) error { return r.writeTickStatus(ctx, cr) })
	if err != nil {
		fenceTick(ctx, err, "statefulset start", cr.ResourceVersion)
	}
	return exists, err
}

// versionRefused reports whether the last core-compat verdict of cr refuses
// its version.
func versionRefused(cr *v1alpha1.Controller) bool {
	c := findCondition(cr.Status.Conditions, v1alpha1.ConditionVersionUpgradeBlocked)
	return c != nil && c.Status == metav1.ConditionTrue
}

// versionStillRefused computes the verdict of a refused version again and
// records it, so a new profile or a corrected version ends the hold. A failed
// profile read proves nothing and keeps the recorded verdict.
func (r *Reconciler) versionStillRefused(ctx context.Context, cr *v1alpha1.Controller) bool {
	profile, kind, err := r.resolveProfileForCr(ctx, cr)
	if err != nil {
		r.Logger.Warn("pod rolls held: the version profiles cannot be read",
			"controller", cr.Namespace+"/"+cr.Name, "error", err)
		return true
	}
	r.setVersionUpgradeBlocked(cr, EvaluateCoreCompat(cr.Spec.Version, profile, kind,
		ProfilePluginSetReady(profile), pluginlock.Baseline(), pluginlock.SupportedFloor()))
	return versionRefused(cr)
}

// reconcilePodRolls runs the roll checks of a Running or Connected controller
// and reports whether one moved it to Provisioning. Provisioning writes no
// StatefulSet for a refused version, so a roll for such a controller never
// converges, and the phase would leave Connected on every second tick. Every
// check except the version roll, which has its own gate, therefore waits. The
// first roll after a version becomes refused still enters Provisioning, which
// records the verdict and changes no pod.
func (r *Reconciler) reconcilePodRolls(ctx context.Context, cr *v1alpha1.Controller) bool {
	if r.reconcileVersionRoll(ctx, cr) {
		return true
	}
	if versionRefused(cr) && r.versionStillRefused(ctx, cr) {
		endCondition(&cr.Status, v1alpha1.ConditionMiteSpecRollPending,
			findCondition(cr.Status.Conditions, v1alpha1.ConditionVersionUpgradeBlocked).Reason)
		return false
	}
	if r.reconcileContainerSpecRoll(ctx, cr) || r.reconcileMiteTransportEnvRoll(ctx, cr) {
		return true
	}
	return cr.Status.Phase == v1alpha1.ControllerPhaseConnected &&
		(r.reconcileHeadlessRoll(ctx, cr) || r.reconcileArtifactSecretRoll(ctx, cr) ||
			r.reconcileJenkinsUpstreamRoll(ctx, cr) || r.reconcilePodSettings(ctx, cr))
}
