package controller

import (
	"context"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// maxUnstoredResults is the count of unstored results at which a pass takes
// no more from the transport. The next results wait in the transport buffer.
const maxUnstoredResults = 64

// unstoredResult is a command result that a pass took from the transport and
// that no status write stored yet. A later pass applies it again to the status
// that it reads. The status effects of a result therefore must be safe to run
// again. Every other effect must run only while repeat is false.
//
// It lives in memory only, because its error text comes from Jenkins.
type unstoredResult struct {
	res *mitev1.CommandResult
	// takenAt is when the first pass took the result. A repeat keeps it, so
	// the result never looks newer than a later push or a later pod.
	takenAt metav1.Time
	repeat  bool
	// push is the rehydration push that the result answers. The first pass
	// consumes the in-flight record, so a repeat reads it here.
	push *rehydrationResultMatch
	// appliedTo is the object whose in-memory status has the result.
	appliedTo *v1alpha1.Controller
	// inHistory is true when a write that reported a failure did store the
	// apply history with this result. Such a result must not enter it again.
	inHistory bool
}

// takeCommandResults answers the results that the status of cr does not have:
// first the unstored results of earlier passes, then the new results of the
// transport. It keeps each one until writeTickStatus stores the status of cr.
//
// One write stores the whole history of its pass or nothing. The read history
// therefore equals the history of the failed pass exactly when that write
// reached the store, or when the pass changed nothing. The content of one
// result is no proof, because two results of a pass can be equal.
//
// A pass whose ctx has ended takes nothing. A pass whose ctx ends during the
// drain gets its new results and keeps none of them. No write stores the
// status of such a pass, so those results are lost, as on a restart. A shard
// release cancels ctx before ForgetUnowned runs, so a result that is kept
// after that call would come back when this replica gets the shard again.
func (r *Reconciler) takeCommandResults(ctx context.Context, cr *v1alpha1.Controller) []*unstoredResult {
	if ctx.Err() != nil {
		return nil
	}
	key := cr.Namespace + "/" + cr.Name
	r.unstoredResultsMu.Lock()
	kept := slices.Clone(r.unstoredResults[key])
	r.unstoredResultsMu.Unlock()
	var out []*unstoredResult
	for _, u := range kept {
		if u.appliedTo != cr {
			u.inHistory = u.inHistory || sameHistory(u.appliedTo.Status.ApplyHistory, cr.Status.ApplyHistory)
			u.repeat, u.appliedTo = true, cr
			out = append(out, u)
		}
	}
	if len(kept) >= maxUnstoredResults {
		return out
	}
	now := metav1.Now()
	for _, res := range r.miteTransport.DrainResults(cr.Namespace, cr.Name) {
		u := &unstoredResult{res: res, takenAt: now, appliedTo: cr}
		kept = append(kept, u)
		out = append(out, u)
	}
	if len(kept) > 0 {
		r.unstoredResultsMu.Lock()
		defer r.unstoredResultsMu.Unlock()
		if ctx.Err() != nil {
			return out
		}
		if r.unstoredResults == nil {
			r.unstoredResults = make(map[string][]*unstoredResult)
		}
		r.unstoredResults[key] = kept
	}
	return out
}

// dropStoredResults drops each result that the status of cr has. The caller
// has stored that status. A write that comes before the drain of its pass
// drops nothing.
func (r *Reconciler) dropStoredResults(cr *v1alpha1.Controller) {
	key := cr.Namespace + "/" + cr.Name
	r.unstoredResultsMu.Lock()
	defer r.unstoredResultsMu.Unlock()
	left := slices.DeleteFunc(r.unstoredResults[key], func(u *unstoredResult) bool { return u.appliedTo == cr })
	if len(left) == 0 {
		delete(r.unstoredResults, key)
		return
	}
	r.unstoredResults[key] = left
}

// sameHistory reports whether two histories hold the same apply attempts. A
// stored time holds whole seconds only.
func sameHistory(a, b []v1alpha1.ApplyResult) bool {
	return slices.EqualFunc(a, b, func(x, y v1alpha1.ApplyResult) bool {
		return sameOutcome(&x, y) && x.Instance == y.Instance && x.Timestamp.Unix() == y.Timestamp.Unix()
	})
}
