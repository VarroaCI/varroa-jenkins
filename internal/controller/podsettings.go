package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// podSettingsAnnotation records a hash of each pod setting of the Controller
// that only a provisioning pass writes. It sits on the object metadata, so a
// stamp-only change restarts no pod.
const podSettingsAnnotation = "varroa.dev/pod-settings"

// podSettingNames are the stamp keys, in the order of the condition message.
var podSettingNames = []string{"spec.podOverrides", "spec.probes", "spec.resourceOverlay.statefulSet"}

// podSettingsStamp returns a hash for each pod setting of spec that holds a
// value. An empty value has no key. The overlay is hashed as JSON, so an edit
// of a comment or of the format is not a change. ControllerClass values stay
// out, because a class edit takes effect at the next provisioning by contract.
func podSettingsStamp(spec *v1alpha1.ControllerSpec) map[string]string {
	var statefulSet any
	if spec.ResourceOverlay != nil && yaml.Unmarshal([]byte(spec.ResourceOverlay.StatefulSet), &statefulSet) != nil {
		statefulSet = spec.ResourceOverlay.StatefulSet
	}
	stamp := map[string]string{}
	for i, value := range []any{spec.PodOverrides, spec.Probes, statefulSet} {
		raw, err := json.Marshal(value)
		if s := string(raw); err == nil && s != "null" && s != "{}" {
			stamp[podSettingNames[i]] = sha256Hex(raw)[:16]
		}
	}
	return stamp
}

// podSettingsReader is implemented by ResourceClient backends that can read
// the pod-settings stamp of the live StatefulSet. It is a type-assertion seam
// for the same reason as artifactSecretHashReader.
type podSettingsReader interface {
	GetStatefulSetPodSettings(ctx context.Context, name, namespace string) (stamp string, found bool, err error)
}

// reconcilePodSettings compares the pod settings of cr with the stamp of the
// live StatefulSet and maintains the PodChangePending condition. A pod roll
// can end builds, so a difference starts no roll. The exception is a cell
// that holds no tenant and no build: it moves to Provisioning. It returns
// true when it transitioned the phase.
//
// A read error, a missing StatefulSet, and a StatefulSet with no stamp leave
// the condition as it is. The next provisioning pass writes the stamp.
func (r *Reconciler) reconcilePodSettings(ctx context.Context, cr *v1alpha1.Controller) bool {
	reader, ok := r.client.(podSettingsReader)
	if !ok {
		return false
	}
	raw, found, err := reader.GetStatefulSetPodSettings(ctx, controllerPrefix(cr), cr.Namespace)
	if err != nil {
		r.Logger.Warn("pod settings evaluation skipped", "controller", cr.Namespace+"/"+cr.Name, "error", err)
		return false
	}
	var live map[string]string
	if !found || json.Unmarshal([]byte(raw), &live) != nil {
		return false
	}
	desired := podSettingsStamp(&cr.Spec)
	var changed []string
	for _, name := range podSettingNames {
		if live[name] != desired[name] {
			changed = append(changed, name)
		}
	}
	if len(changed) == 0 {
		clearPodChangePending(cr)
		return false
	}
	list := strings.Join(changed, ", ")
	if isEmptyCell(cr) && r.enterProvisioning(ctx, cr, "re-provisioning an empty cell to apply "+list) {
		return true
	}
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:   v1alpha1.ConditionPodChangePending,
		Status: metav1.ConditionTrue,
		Reason: v1alpha1.ReasonPodSettingsChanged,
		Message: fmt.Sprintf("The running pod does not have the latest %s. Reprovision the controller to apply the change now. "+
			"The next pod roll or wake also applies it. A restart does not.", list),
	})
	return false
}

// clearPodChangePending ends a pending pod change. It writes nothing when the
// condition was never set.
func clearPodChangePending(cr *v1alpha1.Controller) {
	if findCondition(cr.Status.Conditions, v1alpha1.ConditionPodChangePending) == nil {
		return
	}
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:    v1alpha1.ConditionPodChangePending,
		Status:  metav1.ConditionFalse,
		Reason:  v1alpha1.ReasonPodSettingsApplied,
		Message: "the StatefulSet has the latest pod settings",
	})
}

// isEmptyCell reports whether cr is a cell that holds no tenant and no build
// of a tenant that left it. A released tenant stays in appliedTenants until
// the next items walk.
func isEmptyCell(cr *v1alpha1.Controller) bool {
	if !isCellController(cr) || len(cr.Status.PendingItemDeletions) > 0 {
		return false
	}
	cell := cr.Status.Cell
	return cell == nil || (len(cell.Tenants) == 0 && len(cell.AppliedTenants) == 0)
}

// enterProvisioning moves cr to Provisioning, so the next pass writes the
// StatefulSet. The pod rolls only when the template changes. A dangling class
// reference blocks provisioning, so cr then keeps its phase and the result is
// false.
func (r *Reconciler) enterProvisioning(ctx context.Context, cr *v1alpha1.Controller, message string) bool {
	if _, ok := r.resolveClassForCr(ctx, cr); !ok {
		return false
	}
	now := metav1Now()
	cr.Status.Phase = v1alpha1.ControllerPhaseProvisioning
	cr.Status.ProvisioningStartedAt = &now
	cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:               v1alpha1.ConditionProvisioning,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: now,
		Reason:             "ProvisioningStarted",
		Message:            message,
	})
	return true
}
