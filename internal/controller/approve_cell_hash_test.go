package controller

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller/cells"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// approveChange approves the pending change of the cell. The mite then answers
// the push, and applies its JCasC when config is true.
func (s *cellStart) approveChange(action string, config bool) {
	s.t.Helper()
	if s.get().Status.PendingRestart == nil {
		s.t.Fatal("no change waits for an approval")
	}
	sends := s.tr.sends
	if err := s.rec.ApproveRestart(context.Background(), "", "ns", "mine", action, ""); err != nil {
		s.t.Fatalf("approve: %v", err)
	}
	if s.tr.sends != sends+1 {
		s.t.Fatalf("sends = %d, want one push for the approval", s.tr.sends-sends)
	}
	s.answer(config)
}

// TestApproveRestart_CellCountsTheApprovalAsApplied pins that the push of an
// approval carries the hash that the status stores. A cell with a pipelines
// tenant has tenant homes in that hash. Without the same hash, the operator
// waits for a result that never comes, and it holds each later home change.
func TestApproveRestart_CellCountsTheApprovalAsApplied(t *testing.T) {
	for _, action := range []string{"approve", "force", "reload"} {
		t.Run(action, func(t *testing.T) {
			s := newConnectedCell(t, v1alpha1.ReconciliationModeManual)
			s.change("")
			s.tick()
			s.approveChange(action, true)

			st := s.get().Status
			if st.LastApplyResult.Hash != st.DesiredStateHash {
				t.Errorf("result hash = %q, desiredStateHash = %q, want the same hash", st.LastApplyResult.Hash, st.DesiredStateHash)
			}
			if st.AppliedBundleHash != "version-2" {
				t.Errorf("appliedBundleHash = %q, want version-2", st.AppliedBundleHash)
			}

			s.rec.homesFunc = func(context.Context, cells.HomesRequest) (cells.HomesResult, error) {
				return cells.HomesResult{JobHomes: map[string]int32{"build": 1}}, nil
			}
			sends := s.tr.sends
			s.tick()
			if s.tr.sends != sends+1 {
				t.Fatalf("sends = %d, want one push for the home change", s.tr.sends-sends)
			}
			if homes := s.tr.lastDesired.TenantHomes; len(homes) != 1 || homes[0].JobHomes["build"] != 1 {
				t.Errorf("tenant homes = %+v, want the new home of the job", homes)
			}
			if s.get().Status.PendingRestart != nil {
				t.Error("the home change waits for an approval")
			}
		})
	}
}

// TestApproveRestart_CellSeedsATenantAfterItsApproval pins that a tenant that
// joins a manual-mode cell is applied after the approval, and that its build
// records follow with no second approval. The ledger grants no build of the
// tenant before the cell applies these records.
func TestApproveRestart_CellSeedsATenantAfterItsApproval(t *testing.T) {
	s := newConnectedCell(t, v1alpha1.ReconciliationModeManual)
	seedAgentToken(s.client, "billing")
	tenant := pipelinesTenant("billing")
	seedTenantBundleContent(s.client, tenant, "billing-bundle", nil)
	crdstore.MustSeed(s.client.store, tenant)
	seedClientCRDs(s.client)
	s.rec.SetRecordsFunc(func(_ context.Context, req cells.RecordsRequest) (cells.RecordsResult, error) {
		return cells.RecordsResult{Jobs: []cells.JobRecords{{JobPath: req.Tenant + "/build", NextBuildNumber: 5}}}, nil
	})
	s.update(func(cr *v1alpha1.Controller) { cr.Status.Cell.Tenants = []string{"billing", "payments"} })
	s.tick()
	s.approveChange("approve", true)

	if applied := s.get().Status.Cell.AppliedTenants; !slices.Contains(applied, "billing") {
		t.Errorf("applied tenants = %v, want billing", applied)
	}
	s.tick()
	seed := s.tr.lastDesired.Rehydration
	if seed == nil || !slices.ContainsFunc(seed.Files, func(f *mitev1.RehydrationFile) bool {
		return strings.HasPrefix(f.Path, "jobs/billing/")
	}) {
		t.Error("the build records of billing did not go to the cell")
	}
	if s.get().Status.PendingRestart != nil {
		t.Error("the build records wait for an approval")
	}
}

// TestApproveRestart_CellRaisesAFailedApprovalAgain pins that a failed apply
// of an approved change waits for an approval again.
func TestApproveRestart_CellRaisesAFailedApprovalAgain(t *testing.T) {
	s := newConnectedCell(t, v1alpha1.ReconciliationModeManual)
	s.change("")
	s.tick()
	s.approveChange("approve", false)
	if s.get().Status.PendingRestart == nil {
		t.Error("the failed change does not wait for an approval")
	}
}
