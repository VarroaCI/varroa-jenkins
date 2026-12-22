package controller

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// deferredPaths answers n job paths of tenant.
func deferredPaths(tenant string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s/repos/app/PR-%d", tenant, i)
	}
	return out
}

// crdMaxItems reads the maxItems of the list at path in a generated CRD.
func crdMaxItems(t *testing.T, file string, path ...string) int64 {
	t.Helper()
	raw, err := os.ReadFile("../../charts/varroa/crds/" + file)
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	node := *crd.Spec.Versions[0].Schema.OpenAPIV3Schema
	for _, name := range path {
		if node.Type == "array" {
			node = *node.Items.Schema
		}
		next, ok := node.Properties[name]
		if !ok {
			t.Fatalf("%s: no property %q in %v", file, name, path)
		}
		node = next
	}
	if node.MaxItems == nil {
		t.Fatalf("%s: %v has no maxItems", file, path)
	}
	return *node.MaxItems
}

// TestRehydrationListLimitsMatchTheCRDs pins the list bounds to the CRD
// markers. The API server refuses the whole status write for a longer list,
// and the tick then loses the mite's result.
func TestRehydrationListLimitsMatchTheCRDs(t *testing.T) {
	cases := []struct {
		file string
		path []string
		want int64
	}{
		{"varroa.dev_controllers.yaml", []string{"status", "cell", "rehydration", "deferred"}, maxDeferredPaths},
		{"varroa.dev_controllers.yaml", []string{"status", "cell", "rehydration", "unseeded"}, maxUnseededPaths},
		{"varroa.dev_tenants.yaml", []string{"status", "rehydration", "deferred"}, maxDeferredPaths},
	}
	for _, tc := range cases {
		if got := crdMaxItems(t, tc.file, tc.path...); got != tc.want {
			t.Errorf("%s %v: maxItems = %d, want %d", tc.file, tc.path, got, tc.want)
		}
	}
}

// TestApplyRehydrationResult_BoundsTheDeferredList pins the bound of the
// deferred list. A list within the bound holds only its own jobs. A longer
// list is cut, and its count holds the whole tenant until the deadline.
func TestApplyRehydrationResult_BoundsTheDeferredList(t *testing.T) {
	apply := func(n int) v1alpha1.CellRehydrationEntry {
		entries := []v1alpha1.CellRehydrationEntry{
			{Tenant: "a", CommandID: "c1", Generation: 1, CellInstance: "uid-1"},
			{Tenant: "b", CommandID: "c1", Generation: 1, CellInstance: "uid-1"},
		}
		out := applyRehydrationResult(entries, "c1", true, "", map[string][]string{"a": deferredPaths("a", n)}, nil, nil, rehydrationTestNow)
		if !rehydrationApplied(&out[1], 1, "uid-1") {
			t.Fatalf("n=%d: tenant b = %+v, want applied", n, out[1])
		}
		return out[0]
	}

	fits := apply(75)
	if len(fits.Deferred) != 75 || fits.DeferredJobs != 75 {
		t.Fatalf("deferred = %d of %d, want 75 of 75", len(fits.Deferred), fits.DeferredJobs)
	}
	if got := seedAnswerOf(&fits); got.instance != "uid-1" || len(got.pending) != 75 {
		t.Fatalf("answer = (%q, %d pending), want (uid-1, 75)", got.instance, len(got.pending))
	}

	over := apply(300)
	if len(over.Deferred) != maxDeferredPaths || over.DeferredJobs != 300 || !over.Applied {
		t.Fatalf("deferred = %d of %d, applied %v; want 256 of 300, applied", len(over.Deferred), over.DeferredJobs, over.Applied)
	}
	if got := seedAnswerOf(&over); got.instance != "" {
		t.Fatalf("a cut list answers instance %q, want none", got.instance)
	}
	gaveUp := expiredEntry(rehydrationTenantState{
		tenant: &v1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "a"}}, existing: &over,
		placement: rehydrationPlacement{Generation: 1, CellInstance: "uid-1"},
	}, rehydrationTestNow)
	if got := seedAnswerOf(&gaveUp); got.instance != "uid-1" || len(got.pending) != 0 {
		t.Fatalf("the give-up answers (%q, %d pending), want (uid-1, 0)", got.instance, len(got.pending))
	}
	if !strings.Contains(gaveUp.Error, "300 job(s)") || !strings.Contains(gaveUp.Error, "and 295 more") {
		t.Fatalf("message = %q, want the full count and the rest", gaveUp.Error)
	}
}

// TestBoundDeferred_ByteLimit pins the byte bound and the one-path floor.
func TestBoundDeferred_ByteLimit(t *testing.T) {
	paths := []string{"a/1234567", "a/2345678", "a/3456789"} // 12 bytes each
	for _, tc := range []struct{ limit, want int }{{36, 3}, {35, 2}, {1, 1}} {
		e := boundDeferred(v1alpha1.CellRehydrationEntry{}, paths, tc.limit)
		if len(e.Deferred) != tc.want || e.DeferredJobs != 3 {
			t.Errorf("limit %d: kept %d of %d, want %d of 3", tc.limit, len(e.Deferred), e.DeferredJobs, tc.want)
		}
	}
	if e := boundDeferred(v1alpha1.CellRehydrationEntry{DeferredJobs: 4}, nil, 1); e.Deferred != nil || e.DeferredJobs != 0 {
		t.Errorf("no paths: %+v, want an empty list and a zero count", e)
	}
}

// expireRehydration moves the deadline anchor of tenant into the past.
func expireRehydration(rec *Reconciler, cr *v1alpha1.Controller, tenant string) {
	rec.numberCacheMu.Lock()
	defer rec.numberCacheMu.Unlock()
	key := cr.Namespace + "/" + cr.Name + "/" + tenant
	mark := rec.rehydrationPendingSince[key]
	mark.Since = time.Now().Add(-time.Hour)
	rec.rehydrationPendingSince[key] = mark
}

// TestReconcileConnected_LateResultReleasesAnOverdueTenant pins the hold of
// a bundle that never applied before the deadline. The condition message
// names the cell and the remedy, the push stays in flight, and its late
// result ends the hold.
func TestReconcileConnected_LateResultReleasesAnOverdueTenant(t *testing.T) {
	rec, tr, cr := newRehydrationCell(t, "cell-late", oneJobRecords, nil)
	push := tr.last.CommandId
	expireRehydration(rec, cr, "team-a")

	tick(t, rec, cr)
	held := entryFor(t, cr, "team-a")
	if held.Applied || !held.DeadlineExceeded || held.CommandID != push || tr.sends != 1 {
		t.Fatalf("entry = %+v after %d sends, want a held entry of the in-flight push", held, tr.sends)
	}
	for _, want := range []string{deadlineExceededPrefix, "every build of this tenant", "restart controller " + cr.Namespace + "/" + cr.Name} {
		if !strings.Contains(held.Error, want) {
			t.Errorf("message = %q, want %q in it", held.Error, want)
		}
	}
	if got := seedAnswerOf(&held); got.instance != "" {
		t.Fatalf("a held tenant answers instance %q, want none", got.instance)
	}

	tr.results = []*mitev1.CommandResult{rehydrationResult(cr, push, true, "")}
	tick(t, rec, cr)
	if e := entryFor(t, cr, "team-a"); !rehydrationApplied(&e, 1, "uid-1") || e.DeadlineExceeded {
		t.Fatalf("entry = %+v, want the late result applied", e)
	}
}

// TestReconcileConnected_OverdueTenantRetriesAtAnInterval pins the resend of
// an overdue tenant after a failed result: none inside the interval, one
// after it. The message keeps the failure of the last result.
func TestReconcileConnected_OverdueTenantRetriesAtAnInterval(t *testing.T) {
	rec, tr, cr := newRehydrationCell(t, "cell-overdue", oneJobRecords, nil)
	expireRehydration(rec, cr, "team-a")
	tr.results = []*mitev1.CommandResult{rehydrationResult(cr, tr.last.CommandId, false, "disk full")}

	tick(t, rec, cr)
	tr.results = nil
	tick(t, rec, cr)
	e := entryFor(t, cr, "team-a")
	if tr.sends != 1 || e.Applied || !e.DeadlineExceeded {
		t.Fatalf("sends = %d, entry = %+v; want no resend inside the interval", tr.sends, e)
	}
	if strings.Count(e.Error, "last error: disk full") != 1 {
		t.Fatalf("message = %q, want the last failure once", e.Error)
	}

	at := metav1.NewTime(time.Now().Add(-overdueResendInterval - time.Second))
	cr.Status.Cell.Rehydration[0].At = &at
	tick(t, rec, cr)
	if tr.sends != 2 || tr.last.Rehydration == nil {
		t.Fatalf("sends = %d, want a resend with a bundle after the interval", tr.sends)
	}
	if got := entryFor(t, cr, "team-a"); got.CommandID != tr.last.CommandId || !got.DeadlineExceeded {
		t.Fatalf("entry = %+v, want the new command and the give-up flag", got)
	}
	tr.results = []*mitev1.CommandResult{rehydrationResult(cr, tr.last.CommandId, true, "")}
	tick(t, rec, cr)
	if e := entryFor(t, cr, "team-a"); !rehydrationApplied(&e, 1, "uid-1") {
		t.Fatalf("entry = %+v, want applied", e)
	}
}
