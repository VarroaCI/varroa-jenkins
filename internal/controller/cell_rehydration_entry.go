package controller

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller/rehydrate"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// maxUnseededPaths bounds CellRehydrationEntry.Unseeded. It must equal the MaxItems marker on that field.
const maxUnseededPaths = 256

// maxUnseededBytesPerCell bounds the encoded size of the Unseeded lists of
// every entry of one cell, so the status stays far below the object size
// limit. Each path is measured as its length plus three JSON bytes (two
// quotes and a comma).
const maxUnseededBytesPerCell = 256 << 10

// maxDeferredPaths bounds CellRehydrationEntry.Deferred. It must equal the
// MaxItems marker on that field and on TenantRehydrationStatus.Deferred. The
// API server refuses the whole status write of the tick for a longer list.
const maxDeferredPaths = 256

// maxDeferredBytesPerCell bounds the encoded size of the Deferred lists of
// every entry of one cell. Each entry gets an equal share. A path is
// measured as in maxUnseededBytesPerCell.
const maxDeferredBytesPerCell = 256 << 10

// maxDeferredNames bounds the job paths that a give-up message names.
const maxDeferredNames = 5

// overdueResendInterval is the least time between a result and the next
// bundle for a tenant past its deadline whose bundle never applied.
const overdueResendInterval = 5 * time.Minute

// emptySelectionEntry implements task 6.0a: a tenant whose enumeration
// returns no job path is applied at once, with zero records, no
// deferred job, and no bundleId, so its Rehydrated condition reaches
// True/TenantRehydrated on this same tick instead of waiting forever —
// the applied predicate never reopens this case, so a tenant that never
// builds a bundle must never be left with Applied false.
func emptySelectionEntry(tenant string, generation int64, cellInstance string, now time.Time) v1alpha1.CellRehydrationEntry {
	at := metav1.NewTime(now)
	return v1alpha1.CellRehydrationEntry{
		Tenant: tenant, Generation: generation, CellInstance: cellInstance,
		Applied: true, At: &at,
	}
}

// preSendEntry implements task 6.1: the per-tenant entry the controller
// reconciler writes before it sends the command, with Applied false and
// Deferred empty. Records, Truncated, and UnseededJobs come from the
// tenant's own selection; bundleID from the bundle SelectForBundle and
// BuildBundle built for the whole cell. The entry carries no command ID:
// markRehydrationSent stamps it after a delivered push, so a result of a
// push that carried no bundle never matches it.
func preSendEntry(tenant, bundleID string, generation int64, cellInstance string, records int32, truncated bool, unseededJobs int32, now time.Time) v1alpha1.CellRehydrationEntry {
	at := metav1.NewTime(now)
	return v1alpha1.CellRehydrationEntry{
		Tenant: tenant, BundleID: bundleID,
		Generation: generation, CellInstance: cellInstance,
		Records: records, Truncated: truncated, UnseededJobs: unseededJobs,
		Applied: false, At: &at,
	}
}

// deadlineExceededPrefix opens the human-readable Error of a give-up entry.
// No code reads this text; seedAnswerOf reads DeadlineExceeded.
const deadlineExceededPrefix = "rehydration deadline exceeded"

// deadlineExceededMessage names the first still-deferred jobs in the
// RehydrationFailed message of a released give-up. total is the count of the
// deferred jobs, which can exceed the length of the list.
func deadlineExceededMessage(deferred []string, total int) string {
	if len(deferred) == 0 {
		return deadlineExceededPrefix
	}
	total = max(total, len(deferred))
	names := deferred[:min(len(deferred), maxDeferredNames)]
	msg := fmt.Sprintf(deadlineExceededPrefix+" with %d job(s) still deferred: %s",
		total, strings.Join(names, ", "))
	if rest := total - len(names); rest > 0 {
		msg += fmt.Sprintf(", and %d more", rest)
	}
	return msg + "; these jobs build with no seeded history"
}

// deadlineHeldMessage is the RehydrationFailed message of a tenant whose
// bundle never applied before its deadline. It names the hold, the cell, and
// the remedy. lastError is the failure of the last result, or empty.
func deadlineHeldMessage(cellKey string, deadline time.Duration, lastError string) string {
	msg := fmt.Sprintf(deadlineExceededPrefix+": no bundle applied on cell %s within %s, so every build of this tenant on the cell waits; "+
		"the operator sends the bundle again, and the builds start when it applies; if the hold stays, restart controller %s",
		cellKey, deadline, cellKey)
	if lastError != "" {
		msg += "; last error: " + truncate(lastError, 512)
	}
	return msg
}

// seedAppliedOn reports whether the tenant's bundle applied earlier on this
// placement. Such a tenant is released at its deadline.
func seedAppliedOn(e *v1alpha1.CellRehydrationEntry, p rehydrationPlacement) bool {
	return e != nil && e.Applied && e.Generation == p.Generation && e.CellInstance == p.CellInstance
}

// overdueEntry marks the entry of a tenant past its deadline whose bundle
// never applied on this placement. The tenant stays held and pending. The
// entry keeps its command ID, so a late result still applies, and it keeps
// its time, which paces the resend. A marked entry stays unchanged.
func overdueEntry(tenant string, existing *v1alpha1.CellRehydrationEntry, p rehydrationPlacement, cellKey string, deadline time.Duration, now time.Time) *v1alpha1.CellRehydrationEntry {
	if existing == nil || existing.Generation != p.Generation || existing.CellInstance != p.CellInstance {
		at := metav1.NewTime(now)
		return &v1alpha1.CellRehydrationEntry{
			Tenant: tenant, Generation: p.Generation, CellInstance: p.CellInstance,
			Error: deadlineHeldMessage(cellKey, deadline, ""), DeadlineExceeded: true, At: &at,
		}
	}
	if existing.DeadlineExceeded {
		return existing
	}
	out := existing.DeepCopy()
	out.Error = deadlineHeldMessage(cellKey, deadline, existing.Error)
	out.DeadlineExceeded = true
	return out
}

// overdueResting reports whether an overdue tenant waits for its next
// bundle. The last send or result is less than overdueResendInterval old.
func overdueResting(e *v1alpha1.CellRehydrationEntry, now time.Time) bool {
	return e != nil && e.CommandID != "" && e.At != nil && now.Sub(e.At.Time) < overdueResendInterval
}

// carryAppliedSeed keeps the applied flag, the deferred list, and the
// unseeded list of an existing entry for the same generation and cell
// instance. The seed of an earlier apply stays on the cell while a resend
// is outstanding. The Error of the existing entry is not carried here;
// carryRehydrationError carries it.
func carryAppliedSeed(next v1alpha1.CellRehydrationEntry, existing *v1alpha1.CellRehydrationEntry) v1alpha1.CellRehydrationEntry {
	if existing == nil || !existing.Applied ||
		existing.Generation != next.Generation || existing.CellInstance != next.CellInstance {
		return next
	}
	next.Applied = true
	next.Deferred = append([]string(nil), existing.Deferred...)
	next.DeferredJobs = existing.DeferredJobs
	next.Unseeded = append([]string(nil), existing.Unseeded...)
	return next
}

// carryRehydrationError keeps the Error and the give-up flag of an existing
// entry for the same generation and cell instance. A resend keeps the
// failure of the last result, so the status shows it until a later result
// clears it.
func carryRehydrationError(next v1alpha1.CellRehydrationEntry, existing *v1alpha1.CellRehydrationEntry) v1alpha1.CellRehydrationEntry {
	if existing == nil || existing.Generation != next.Generation || existing.CellInstance != next.CellInstance {
		return next
	}
	next.Error = existing.Error
	next.DeadlineExceeded = existing.DeadlineExceeded
	return next
}

// seedAnswer is the seed state of one tenant on one member cell: the cell
// instance the tenant may build on, and the job paths still pending a
// seed on that instance.
type seedAnswer struct {
	instance string
	pending  []string
}

// seedAnswerOf returns the seed answer that the Tenant reconciler reads from
// one rehydration entry. An entry that is not applied answers no instance,
// which holds every build on the member until its seed lands. An applied
// entry answers its instance and its pending jobs, the deferred and the
// unseeded paths, so only those jobs wait. A released give-up is applied
// with an error and answers no pending jobs, so they build with no seeded
// history. The release reads DeadlineExceeded, never the Error text. An
// applied entry whose unseeded or deferred list is shorter than its count
// lost paths, so it holds the whole tenant until the deadline.
func seedAnswerOf(e *v1alpha1.CellRehydrationEntry) seedAnswer {
	pending := rehydrate.PendingJobPaths(e.Deferred, e.Unseeded)
	switch {
	case !e.Applied:
		return seedAnswer{pending: pending}
	case e.DeadlineExceeded:
		return seedAnswer{instance: e.CellInstance}
	case int(e.UnseededJobs) > len(e.Unseeded), int(e.DeferredJobs) > len(e.Deferred):
		return seedAnswer{pending: pending}
	default:
		return seedAnswer{instance: e.CellInstance, pending: pending}
	}
}

// seedAnswersOf maps each tenant of a cell to its seed answer. A cell with
// no status, or a tenant with no entry, answers the zero value.
func seedAnswersOf(cr *v1alpha1.Controller) map[string]seedAnswer {
	out := map[string]seedAnswer{}
	if cr == nil || cr.Status.Cell == nil {
		return out
	}
	for i := range cr.Status.Cell.Rehydration {
		e := &cr.Status.Cell.Rehydration[i]
		out[e.Tenant] = seedAnswerOf(e)
	}
	return out
}

// CellSeedStateChanged reports whether a Controller update changed the seed
// answer of any tenant on a cell. The Controller informer handler calls it
// on every replica. A true answer wakes the Tenant ticker, which reads the same
// answers through memberSeedReader. Only the instance and the pending job
// paths count. A change of the entry time alone is false.
func CellSeedStateChanged(oldCR, newCR *v1alpha1.Controller) bool {
	if newCR == nil || !v1alpha1.IsCell(newCR) || newCR.Status.Cell == nil {
		return false
	}
	oldAnswers := seedAnswersOf(oldCR)
	newAnswers := seedAnswersOf(newCR)
	for tenant, now := range newAnswers {
		prev := oldAnswers[tenant]
		if prev.instance != now.instance || !slices.Equal(prev.pending, now.pending) {
			return true
		}
	}
	for tenant, prev := range oldAnswers {
		if _, ok := newAnswers[tenant]; ok {
			continue
		}
		if prev.instance != "" || len(prev.pending) > 0 {
			return true
		}
	}
	return false
}

// boundDeferred sets e.Deferred to the first of the paths that fit
// maxDeferredPaths and byteLimit, and e.DeferredJobs to the full count. The
// list keeps at least one path, so a tenant with a deferred job never reads
// as fully applied.
func boundDeferred(e v1alpha1.CellRehydrationEntry, paths []string, byteLimit int) v1alpha1.CellRehydrationEntry {
	e.DeferredJobs = int32(len(paths))
	size, n := 0, 0
	for _, p := range paths {
		size += len(p) + 3
		if n == maxDeferredPaths || (n > 0 && size > byteLimit) {
			break
		}
		n++
	}
	e.Deferred = paths[:n:n]
	return e
}

// boundUnseeded sets e.Unseeded to the sorted, unique paths. A list above
// limit, or a carried list that was already incomplete, is dropped, and
// Applied is cleared so the whole tenant waits for the result.
func boundUnseeded(e v1alpha1.CellRehydrationEntry, paths []string, complete bool, limit int) v1alpha1.CellRehydrationEntry {
	p := rehydrate.PendingJobPaths(paths, nil)
	if !complete || len(p) > limit {
		e.Unseeded = nil
		e.Applied = false
		return e
	}
	e.Unseeded = p
	return e
}

// unseededBytes measures one entry's Unseeded list in encoded bytes: each
// path counts its length plus three JSON bytes.
func unseededBytes(e *v1alpha1.CellRehydrationEntry) int {
	n := 0
	for _, p := range e.Unseeded {
		n += len(p) + 3
	}
	return n
}

// capCellUnseeded keeps the sum of unseededBytes over entries within budget.
// While the total exceeds budget, it drops the entry with the largest size,
// ties by tenant name. Each dropped entry waits whole: boundUnseeded clears
// its list and Applied.
func capCellUnseeded(entries []v1alpha1.CellRehydrationEntry, budget int) {
	total := 0
	for i := range entries {
		total += unseededBytes(&entries[i])
	}
	if total <= budget {
		return
	}
	order := make([]int, len(entries))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool {
		ba, bb := unseededBytes(&entries[order[a]]), unseededBytes(&entries[order[b]])
		if ba != bb {
			return ba > bb
		}
		return entries[order[a]].Tenant < entries[order[b]].Tenant
	})
	for _, i := range order {
		if total <= budget {
			break
		}
		total -= unseededBytes(&entries[i])
		entries[i] = boundUnseeded(entries[i], nil, false, maxUnseededPaths)
	}
}

// withoutPaths returns paths minus drop, or nil when nothing is left.
func withoutPaths(paths, drop []string) []string {
	if len(drop) == 0 {
		return paths
	}
	gone := make(map[string]bool, len(drop))
	for _, p := range drop {
		gone[p] = true
	}
	var out []string
	for _, p := range paths {
		if !gone[p] {
			out = append(out, p)
		}
	}
	return out
}

// applyRehydrationResult implements task 6.2: it updates only the
// entries whose CommandID matches commandID. A whole-bundle
// rehydrationError applies to every one of them, because the mite
// applies the rehydration section as one unit; each tenant otherwise
// gets its own deferred job paths (already partitioned by
// partitionJobPathsByTenant). A deferred job does not clear Applied: the
// flag is derived from success and the error only. A successful apply
// removes the tenant's covered job paths from its unseeded list, because
// the mite now holds their number seeds. A failed apply keeps the list.
//
// A failed reload of one of a tenant's jobs sets that tenant's Error and
// keeps Applied: the seed is on the cell, so the tenant builds, and a resend
// reloads the job until a result clears the Error. The reload failures of
// other tenants never reach this tenant's Error.
// A reload failure does not keep the covered paths: the seed writes ran
// before the reloads, so the mite holds every number seed.
func applyRehydrationResult(entries []v1alpha1.CellRehydrationEntry, commandID string, success bool, rehydrationError string, deferredByTenant, coveredByTenant map[string][]string, reloadFailedByTenant map[string][]*mitev1.RehydrationReloadFailure, now time.Time) []v1alpha1.CellRehydrationEntry {
	out := make([]v1alpha1.CellRehydrationEntry, len(entries))
	at := metav1.NewTime(now)
	for i, e := range entries {
		if e.CommandID != commandID {
			out[i] = e
			continue
		}
		e = boundDeferred(e, deferredByTenant[e.Tenant], maxDeferredBytesPerCell/len(entries))
		e.Error = rehydrationError
		// A result replaces the give-up.
		e.DeadlineExceeded = false
		// A job whose reload failed keeps its seed unconfirmed: it stays in
		// the unseeded list, so the next push resends it and reloads it. A
		// later result that does not name the job cannot clear the failure.
		reloadFailed := map[string]bool{}
		if failures := reloadFailedByTenant[e.Tenant]; len(failures) > 0 {
			messages := make([]string, 0, len(failures))
			for _, f := range failures {
				reloadFailed[f.Item] = true
				messages = append(messages, "reload "+f.Item+": "+f.Error)
			}
			msg := strings.Join(messages, "; ")
			if e.Error != "" {
				msg = e.Error + "; " + msg
			}
			e.Error = msg
		}
		e.Applied = success && rehydrationError == ""
		if e.Applied {
			var covered []string
			for _, p := range coveredByTenant[e.Tenant] {
				if !reloadFailed[p] {
					covered = append(covered, p)
				}
			}
			e.Unseeded = withoutPaths(e.Unseeded, covered)
		}
		e.At = &at
		out[i] = e
	}
	return out
}

// partitionReloadFailuresByTenant attributes each reload failure to the
// tenant that owns its item, by the same prefix rule as
// partitionJobPathsByTenant. Each message names the item and its error. An
// item that matches no tenant is dropped.
func partitionReloadFailuresByTenant(failures []*mitev1.RehydrationReloadFailure, tenants []string) map[string][]*mitev1.RehydrationReloadFailure {
	out := make(map[string][]*mitev1.RehydrationReloadFailure, len(tenants))
	for _, f := range failures {
		if f == nil {
			continue
		}
		for _, tenant := range tenants {
			if f.Item == tenant || strings.HasPrefix(f.Item, tenant+"/") {
				out[tenant] = append(out[tenant], f)
				break
			}
		}
	}
	return out
}

// partitionJobPathsByTenant attributes a flat job-path list across every
// tenant of one cell, because one command covers every tenant on it. It
// uses each path's owning tenant, by that tenant's own job-path prefix (a
// pipelines tenant's jobs all live under its own top-level folder, its
// Tenant name). It serves the deferred list of DesiredStateResult
// (task 6.2) and the covered job paths of a number-only push.
func partitionJobPathsByTenant(jobPaths []string, tenants []string) map[string][]string {
	out := make(map[string][]string, len(tenants))
	for _, path := range jobPaths {
		for _, tenant := range tenants {
			if path == tenant || strings.HasPrefix(path, tenant+"/") {
				out[tenant] = append(out[tenant], path)
				break
			}
		}
	}
	return out
}
