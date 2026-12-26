package api

import (
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller"
)

// The changes of a controller that can wait for an approval. Each has its own
// approval action.
const (
	ApprovalConfiguration = "configuration"
	ApprovalPlugins       = "plugins"
)

// What a plugin roll waits for. An approval ends only PluginRollWaitApproval.
// PluginRollWaitNone is a roll that nothing holds: it starts or runs.
const (
	PluginRollWaitApproval     = "approval"
	PluginRollWaitPause        = "pause"
	PluginRollWaitWave         = "wave"
	PluginRollWaitGate         = "gate"
	PluginRollWaitVersion      = "version"
	PluginRollWaitConflict     = "conflict"
	PluginRollWaitBundle       = "bundle"
	PluginRollWaitUpdateCenter = "updateCenter"
	PluginRollWaitBlocked      = "blocked"
	PluginRollWaitConnect      = "connect"
	PluginRollWaitNone         = "none"
)

// What a pending configuration change waits for. An approval acts only on
// ConfigurationWaitApproval, because the operator sends the approved content to
// the mite at once.
const (
	ConfigurationWaitApproval = "approval"
	ConfigurationWaitStart    = "start"
	ConfigurationWaitConnect  = "connect"
	ConfigurationWaitBundle   = "bundle"
	ConfigurationWaitDeletion = "deletion"
)

// PluginRollJSON is the state of a plugin roll that waits or runs.
type PluginRollJSON struct {
	Wait string `json:"wait"`
	// NeedsApproval is also true while something else holds the roll.
	NeedsApproval bool `json:"needsApproval"`
	// Changes holds the changed plugin lines. It is empty when the operator
	// records only that the list changed.
	Changes []string `json:"changes,omitempty"`
	Since   string   `json:"since,omitempty"`
}

// blocksAfterPluginRoll holds the reasons of a pass that already ran the plugin
// roll check. Each other reason stops the pass before the roll.
var blocksAfterPluginRoll = []string{
	v1alpha1.ReasonReconcileBlockedDesiredStatePushFailed,
	v1alpha1.ReasonReconcileBlockedHibernateTransitionFailed,
	v1alpha1.ReasonReconcileBlockedIngressCreateFailed,
	v1alpha1.ReasonReconcileBlockedCellPluginUnknown,
}

// PendingApprovals names each change of cr that an approval applies now, in a
// fixed order. A controller that is asleep names none, because no approval
// acts on it. A change that something else holds is not in the list. A rollout
// pause does not hold an approved configuration change, so the change stays.
func PendingApprovals(cr *v1alpha1.Controller) []string {
	if controllerAsleep(cr) {
		return nil
	}
	var out []string
	if ConfigurationWait(cr) == ConfigurationWaitApproval {
		out = append(out, ApprovalConfiguration)
	}
	if roll := PluginRoll(cr); roll != nil && roll.Wait == PluginRollWaitApproval {
		out = append(out, ApprovalPlugins)
	}
	return out
}

// ConfigurationWait answers what the pending configuration change of cr waits
// for, and "" when no change is pending. It is the only decision about that
// state.
func ConfigurationWait(cr *v1alpha1.Controller) string {
	switch {
	case cr.Status.PendingRestart == nil:
		return ""
	case !cr.DeletionTimestamp.IsZero():
		return ConfigurationWaitDeletion
	case controllerAsleep(cr):
		return ConfigurationWaitStart
	case cr.Status.Phase != v1alpha1.ControllerPhaseConnected:
		return ConfigurationWaitConnect
	case conditionWithStatus(cr, v1alpha1.ConditionBundleFailed, metav1.ConditionTrue) != nil:
		return ConfigurationWaitBundle
	default:
		return ConfigurationWaitApproval
	}
}

// conditionWithStatus returns the condition typ of cr when it has status.
func conditionWithStatus(cr *v1alpha1.Controller, typ v1alpha1.ControllerConditionType, status metav1.ConditionStatus) *v1alpha1.ControllerCondition {
	for i := range cr.Status.Conditions {
		if c := &cr.Status.Conditions[i]; c.Type == typ && c.Status == status {
			return c
		}
	}
	return nil
}

// controllerAsleep reports whether cr has no pod on purpose.
func controllerAsleep(cr *v1alpha1.Controller) bool {
	return cr.Status.Hibernated || cr.Status.Phase == v1alpha1.ControllerPhaseHibernated ||
		cr.Status.Phase == v1alpha1.ControllerPhaseStopped || cr.Spec.PowerState == "Stopped"
}

// PluginRoll answers the plugin roll of cr that waits or runs, and nil when no
// roll is due. A controller under deletion rolls nothing. It is the only
// decision about that state: the dashboard and the MCP tools read its answer. A
// roll that waits for a rollout alone, and a roll that runs, show only in the
// PluginInstallRequired condition. The PluginRollPending condition is not read:
// a Connected pass does not raise it, and an approval does not end it.
func PluginRoll(cr *v1alpha1.Controller) *PluginRollJSON {
	condition := func(typ v1alpha1.ControllerConditionType, status metav1.ConditionStatus) *v1alpha1.ControllerCondition {
		return conditionWithStatus(cr, typ, status)
	}
	if !cr.DeletionTimestamp.IsZero() {
		return nil
	}
	// Automatic mode needs no approval, but the first passes after a mode
	// change still hold the pending roll.
	pending := cr.Status.PendingPluginRoll
	if p := cr.Spec.ReconciliationPolicy; p != nil && p.Mode == v1alpha1.ReconciliationModeAutomatic {
		pending = nil
	}
	required := condition(v1alpha1.ConditionPluginInstallRequired, metav1.ConditionTrue)
	if pending == nil && required == nil {
		return nil
	}

	var requiredChanges []string
	var cause string
	if required != nil {
		requiredChanges, cause = controller.ParsePluginInstallMessage(required.Message)
	}
	state := func(wait string) *PluginRollJSON {
		out := &PluginRollJSON{Wait: wait, NeedsApproval: pending != nil && wait != PluginRollWaitNone}
		changes := requiredChanges
		if out.NeedsApproval {
			changes = pending.Changes
			out.Since = pending.Since.UTC().Format(time.RFC3339)
		} else if required != nil && !required.LastTransitionTime.IsZero() {
			out.Since = required.LastTransitionTime.UTC().Format(time.RFC3339)
		}
		for _, line := range changes {
			if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") {
				out.Changes = append(out.Changes, line)
			}
		}
		return out
	}

	// The conditions of a controller that is asleep are stale.
	if controllerAsleep(cr) {
		if pending == nil {
			return nil
		}
		return state(PluginRollWaitApproval)
	}

	connected := cr.Status.Phase == v1alpha1.ControllerPhaseConnected
	provisioning := cr.Status.Phase == v1alpha1.ControllerPhaseProvisioning
	// These two stop a provisioning pass before the roll.
	if condition(v1alpha1.ConditionBundleFailed, metav1.ConditionTrue) != nil ||
		condition(v1alpha1.ConditionBundleResolved, metav1.ConditionFalse) != nil {
		return state(PluginRollWaitBundle)
	}
	if provisioning && condition(v1alpha1.ConditionWaitingForUpdateCenter, metav1.ConditionTrue) != nil {
		return state(PluginRollWaitUpdateCenter)
	}

	// A fault shows on its own, and a roll makes no progress then. An earlier
	// apply failure says nothing about the roll.
	attention := buildAttentionJSON(cr)
	fault := attention != nil && attention.Kind != AttentionApplyFailed
	// A roll that runs can still have the pending roll that it installs, or a
	// later one. The next Connected pass decides about the later one.
	started := condition(v1alpha1.ConditionProvisioning, metav1.ConditionTrue)
	if required != nil && !connected && !fault && started != nil && started.Message == controller.PluginRollStartedMessage {
		return state(PluginRollWaitNone)
	}

	// Only a Connected pass writes the cause, so it is stale in each other
	// phase. A failed read of the gates leaves an earlier rollout status in
	// place, so this check comes first.
	if connected && strings.HasPrefix(cause, controller.RolloutGatesUnreadCause) {
		return state(PluginRollWaitGate)
	}
	if ro := cr.Status.Rollout; ro != nil && ro.Paused {
		return state(PluginRollWaitPause)
	} else if ro != nil && ro.Blocked {
		return state(PluginRollWaitWave)
	}
	if condition(v1alpha1.ConditionVersionUpgradeBlocked, metav1.ConditionTrue) != nil {
		return state(PluginRollWaitVersion)
	}
	if condition(v1alpha1.ConditionPluginConflict, metav1.ConditionTrue) != nil {
		return state(PluginRollWaitConflict)
	}
	if pending == nil {
		if connected && !fault {
			return state(PluginRollWaitNone)
		}
		return nil
	}
	if c := condition(v1alpha1.ConditionReconcileBlocked, metav1.ConditionTrue); c != nil && !slices.Contains(blocksAfterPluginRoll, c.Reason) {
		return state(PluginRollWaitBlocked)
	}
	// No pass of the phase Running rolls plugins.
	if cr.Status.Phase == v1alpha1.ControllerPhaseRunning {
		return state(PluginRollWaitConnect)
	}
	return state(PluginRollWaitApproval)
}
