package controller

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

const (
	// pluginUnknownLimit is how long a cell waits for the first request of its
	// plugin. After it, the cell gets the Kubernetes Secrets with a declared id.
	pluginUnknownLimit = 2 * time.Minute
	// pluginWaitInterval is the longest time between two passes of a cell that
	// waits.
	pluginWaitInterval = 15 * time.Second
)

// ErrCellPluginUnknown is the answer to an approval while a cell waits for the
// first request of its plugin.
var ErrCellPluginUnknown = errors.New("The plugin of this cell is not known yet. Approve again in one minute.") //nolint:revive,staticcheck // a person reads this text

// pluginWait is the clock of one cell whose plugin is not known. It belongs to one
// pod, so a new mite process does not start it again.
type pluginWait struct {
	instance string
	since    time.Time
	// holds is true while a Kubernetes Secret of the cell has a declared id.
	holds bool
}

// over reports whether w reached the limit in the present pod of the cell.
func (w *pluginWait) over(cr *v1alpha1.Controller, now time.Time) bool {
	return w != nil && w.instance == cellInstanceOf(cr) && now.Sub(w.since) >= pluginUnknownLimit
}

func cellInstanceOf(cr *v1alpha1.Controller) string {
	if cr.Status.Cell == nil {
		return ""
	}
	return cr.Status.Cell.Instance
}

// pluginReadsDeclarations reads the field engine_credentials of the last snapshot.
// A value that this operator does not know has the meaning of an older plugin.
func pluginReadsDeclarations(snapshot *mitev1.StateSnapshot) (reads, known bool) {
	if snapshot == nil || snapshot.EngineCredentials == mitev1.EngineCredentialsPending {
		return false, false
	}
	return snapshot.EngineCredentials == mitev1.EngineCredentialsRead, true
}

// declaredCredentialKinds answers the kind of each declaration that a cell of the
// tenant serves, by its id. It is nil with the secrets engine off.
func (r *Reconciler) declaredCredentialKinds(tenant *v1alpha1.Tenant) map[string]string {
	if r.secretsState == nil {
		return nil
	}
	var kinds map[string]string
	for _, c := range cellDeclarations(tenant) {
		if kinds == nil {
			kinds = map[string]string{}
		}
		kinds[c.ID] = c.Kind
	}
	return kinds
}

// cellHasDeclarations reports whether a tenant that stays on cr has a declaration
// for its pipelines.
func (r *Reconciler) cellHasDeclarations(cr *v1alpha1.Controller, tenants []*v1alpha1.Tenant) bool {
	return slices.ContainsFunc(tenants, func(t *v1alpha1.Tenant) bool {
		return len(r.declaredCredentialKinds(t)) > 0 && !tenantIsDrainingFromCell(t, cr)
	})
}

// unservedWarning answers the warning of a tenant whose declarations the plugin of
// the cell does not serve. known is false for a plugin that made no request yet,
// and over says that the cell waited to the limit. The text names only the ids.
func unservedWarning(t *v1alpha1.Tenant, known, over bool) (v1alpha1.TenantWarning, bool) {
	declared := cellDeclarations(t)
	ids := make([]string, 0, len(declared))
	for _, c := range declared {
		ids = append(ids, c.ID)
	}
	if len(ids) == 0 || (!known && !over) {
		return v1alpha1.TenantWarning{}, false
	}
	slices.Sort(ids)
	list := strings.Join(ids, ", ")
	message := "The plugin of this cell cannot read the secrets engine. These declarations have no effect here: " + list + ". Use a newer image for the cell."
	if !known {
		message = "The plugin of this cell did not ask its mite. These declarations can have no effect here: " + list + ". Tell the operator of the cell."
	}
	return v1alpha1.TenantWarning{
		Tenant:  t.Name,
		Reason:  v1alpha1.TenantReasonCredentialSkipped,
		Message: message,
	}, true
}

// pluginUnknownCondition reports whether cr has the condition of a cell that waited
// to the limit.
func pluginUnknownCondition(cr *v1alpha1.Controller) bool {
	c := findCondition(cr.Status.Conditions, v1alpha1.ConditionReconcileBlocked)
	return c != nil && c.Status == metav1.ConditionTrue && c.Reason == v1alpha1.ReasonReconcileBlockedCellPluginUnknown
}

// notePluginWait records what the connected phase knows about the plugin of a cell
// with a declaration, and answers whether the cell waited to the limit. holds says
// that a Kubernetes Secret has a declared id. A known plugin ends the wait, and the
// answer is then about the wait that ended.
//
// The clock is in memory. A new operator process has no entry, so the condition of
// the last one starts a wait that is already over.
func (r *Reconciler) notePluginWait(cr *v1alpha1.Controller, known, holds bool, now time.Time) (over bool) {
	r.pluginWaitMu.Lock()
	defer r.pluginWaitMu.Unlock()
	key := cr.Namespace + "/" + cr.Name
	wait := r.pluginWaitsByCell[key]
	if wait == nil && pluginUnknownCondition(cr) {
		wait = &pluginWait{instance: cellInstanceOf(cr), since: now.Add(-pluginUnknownLimit)}
	}
	if known {
		delete(r.pluginWaitsByCell, key)
		return wait.over(cr, now)
	}
	if wait == nil || wait.instance != cellInstanceOf(cr) {
		wait = &pluginWait{instance: cellInstanceOf(cr), since: now}
	}
	wait.holds = holds
	if r.pluginWaitsByCell == nil {
		r.pluginWaitsByCell = map[string]*pluginWait{}
	}
	r.pluginWaitsByCell[key] = wait
	return wait.over(cr, now)
}

// pluginLimitReached reports whether the declarations of cr have the warning of an
// unknown plugin. It covers a cell with no Secret too, and the first pass of a new
// operator process.
func (r *Reconciler) pluginLimitReached(cr *v1alpha1.Controller, now time.Time) bool {
	r.pluginWaitMu.Lock()
	defer r.pluginWaitMu.Unlock()
	wait := r.pluginWaitsByCell[cr.Namespace+"/"+cr.Name]
	return wait.over(cr, now) || (wait == nil && pluginUnknownCondition(cr))
}

// pluginWaitOver reports whether cr gets the Kubernetes Secrets with a declared id
// because its plugin is still not known. It reads only the memory of the operator.
func (r *Reconciler) pluginWaitOver(cr *v1alpha1.Controller, now time.Time) bool {
	r.pluginWaitMu.Lock()
	defer r.pluginWaitMu.Unlock()
	wait := r.pluginWaitsByCell[cr.Namespace+"/"+cr.Name]
	return wait.over(cr, now) && wait.holds
}

// pluginWaits reports whether cr sends no desired state now, because its plugin is
// not known.
func (r *Reconciler) pluginWaits(cr *v1alpha1.Controller, now time.Time) bool {
	r.pluginWaitMu.Lock()
	defer r.pluginWaitMu.Unlock()
	wait := r.pluginWaitsByCell[cr.Namespace+"/"+cr.Name]
	return wait != nil && wait.holds && wait.instance == cellInstanceOf(cr) && !wait.over(cr, now)
}

// keepsPluginUnknown reports whether a pass with no error leaves the condition of an
// unknown plugin in place.
func (r *Reconciler) keepsPluginUnknown(cr *v1alpha1.Controller) bool {
	return pluginUnknownCondition(cr) &&
		(cr.Status.Phase == v1alpha1.ControllerPhaseRunning || cr.Status.Phase == v1alpha1.ControllerPhaseConnected) &&
		r.pluginWaitOver(cr, r.pluginNow())
}

// forgetPluginWait drops the clock of one controller.
func (r *Reconciler) forgetPluginWait(key string) {
	r.pluginWaitMu.Lock()
	defer r.pluginWaitMu.Unlock()
	delete(r.pluginWaitsByCell, key)
}

// pluginNow is the clock of the plugin waits. A test replaces it.
func (r *Reconciler) pluginNow() time.Time {
	if r.pluginClock != nil {
		return r.pluginClock()
	}
	return time.Now()
}

// pluginUnknownMessage is the text of the condition of a cell that waited to the
// limit. The dashboard shows only one label, so the text of a failed start of
// Jenkins or of a failed plugin roll follows.
func pluginUnknownMessage(cr *v1alpha1.Controller) string {
	message := fmt.Sprintf("The plugin of cell %s/%s did not ask the mite for 2 minutes. The cell gets the Kubernetes Secrets with a declared id. "+
		"Use a newer image for the cell, or delete the Kubernetes Secret. Examine the start of Jenkins and the plugin varroa-mite-auth.", cr.Namespace, cr.Name)
	for _, typ := range []v1alpha1.ControllerConditionType{v1alpha1.ConditionJenkinsBootFailed, v1alpha1.ConditionPluginRollFailed} {
		if c := findCondition(cr.Status.Conditions, typ); c != nil && c.Status == metav1.ConditionTrue && c.Message != "" {
			message += " " + c.Message
		}
	}
	return message
}

// dropStalePendingRestart removes a pending change for other content when the
// present content is the delivered one. The content of a cell changes back when its
// plugin becomes known, and an approval of the pending change would then send
// nothing.
func dropStalePendingRestart(status *v1alpha1.ControllerStatus, contentHash string) {
	if p := status.PendingRestart; p != nil && contentHash != "" && p.ContentHash != contentHash && status.DesiredContentHash == contentHash {
		status.PendingRestart = nil
	}
}
