package cells

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

func intPtr(n int32) *int32 { return &n }

// TestMemberReasonRanksAStaleMember asserts the four-step rank of the
// member reasons: SlotPending, StandbyPending, MembersStale, MembersApplied.
func TestMemberReasonRanksAStaleMember(t *testing.T) {
	slot := func(n int32) *int32 { return &n }
	active := func(cell string, stale bool) MemberBinding {
		return MemberBinding{Cell: cell, Role: v1alpha1.TenantMemberRoleActive, Slot: slot(0), Applied: true, Stale: stale}
	}
	standby := func(cell string, stale bool) MemberBinding {
		return MemberBinding{Cell: cell, Role: v1alpha1.TenantMemberRoleStandby, Applied: true, Stale: stale}
	}
	cases := []struct {
		name    string
		members []MemberBinding
		slots   int32
		standby int32
		want    string
	}{
		{"slot short outranks a stale standby", []MemberBinding{standby("s", true)}, 2, 1, v1alpha1.TenantReasonSlotPending},
		{"standby short outranks a stale slot", []MemberBinding{active("a", true), active("b", false)}, 2, 1, v1alpha1.TenantReasonStandbyPending},
		{"full set with a stale member", []MemberBinding{active("a", false), active("b", true), standby("c", false)}, 2, 1, v1alpha1.TenantReasonMembersStale},
		{"full set with no stale member", []MemberBinding{active("a", false), active("b", false), standby("c", false)}, 2, 1, v1alpha1.TenantReasonMembersApplied},
		{"one member adds no reason", []MemberBinding{active("a", true)}, 1, 0, ""},
	}
	for _, tc := range cases {
		if got := memberReason(tc.members, tc.slots, tc.standby); got != tc.want {
			t.Errorf("%s: memberReason = %q, want %q", tc.name, got, tc.want)
		}
	}
	if !memberReasonRefines(v1alpha1.TenantReasonMembersStale) {
		t.Errorf("memberReasonRefines(MembersStale) = false, want true")
	}
}

// slotTenant builds a pipelines tenant asking for members active slots and
// standby warm members.
func slotTenant(members, standby int32) *v1alpha1.Tenant {
	tenant := testTenant()
	tenant.Spec.Pipelines.Members = &members
	tenant.Spec.Pipelines.Standby = &standby
	return tenant
}

// appliedCell is readyCell whose appliedTenants names the tenant, so the
// member reads as applied.
func appliedCell(name string, tenants ...string) CellCandidate {
	c := readyCell(name, tenants...)
	c.AppliedTenants = tenants
	c.Instance = "uid-" + name
	return c
}

// memberStatus builds one stored member entry.
func memberStatus(cell, role string, slot *int32) v1alpha1.TenantMemberStatus {
	return v1alpha1.TenantMemberStatus{
		Cell: cell, CellNamespace: "cells-ns", Role: role, Slot: slot, Applied: true,
	}
}

// findMember answers the decided member bound to cell.
func findMember(members []MemberBinding, cell string) *MemberBinding {
	for i := range members {
		if members[i].Cell == cell {
			return &members[i]
		}
	}
	return nil
}

// TestDesiredMembersBindsEverySlotAndStandby asserts a tenant asking for
// two slots and one standby takes three cells, one member each.
func TestDesiredMembersBindsEverySlotAndStandby(t *testing.T) {
	in := testInputs()
	tenant := slotTenant(2, 1)
	in.Cells = []CellCandidate{
		appliedCell("cell-a", tenant.Name), readyCell("cell-b"), readyCell("cell-c"),
	}
	status := placedStatus(3)
	slotZero := in.Cells[0]

	members, reason := desiredMembers(in, tenant, status, &slotZero, fixedNow)
	if len(members) != 3 {
		t.Fatalf("members = %d, want 3: %+v", len(members), members)
	}
	cells := map[string]bool{}
	for _, m := range members {
		if cells[m.Cell] {
			t.Fatalf("cell %s holds two members of one tenant", m.Cell)
		}
		cells[m.Cell] = true
	}
	if reason != v1alpha1.TenantReasonStandbyPending && reason != "" &&
		reason != v1alpha1.TenantReasonMembersApplied {
		t.Fatalf("reason = %q, want no pending slot", reason)
	}
}

// TestDesiredMembersReportsSlotPendingOnAFullPool asserts a pool with one
// free cell leaves slot 1 empty and reports SlotPending, and that
// SlotPending outranks StandbyPending.
func TestDesiredMembersReportsSlotPendingOnAFullPool(t *testing.T) {
	in := testInputs()
	tenant := slotTenant(2, 1)
	in.Cells = []CellCandidate{appliedCell("cell-a", tenant.Name)}
	status := placedStatus(3)
	slotZero := in.Cells[0]

	members, reason := desiredMembers(in, tenant, status, &slotZero, fixedNow)
	if len(members) != 1 {
		t.Fatalf("members = %d, want 1: %+v", len(members), members)
	}
	if reason != v1alpha1.TenantReasonSlotPending {
		t.Fatalf("reason = %q, want SlotPending", reason)
	}
}

// TestDesiredMembersReportsStandbyPending asserts a tenant whose every
// active slot holds a cell, and whose standby does not, reports
// StandbyPending.
func TestDesiredMembersReportsStandbyPending(t *testing.T) {
	in := testInputs()
	tenant := slotTenant(2, 1)
	in.Cells = []CellCandidate{appliedCell("cell-a", tenant.Name), readyCell("cell-b")}
	status := placedStatus(3)
	slotZero := in.Cells[0]

	members, reason := desiredMembers(in, tenant, status, &slotZero, fixedNow)
	if len(members) != 2 {
		t.Fatalf("members = %d, want 2: %+v", len(members), members)
	}
	if reason != v1alpha1.TenantReasonStandbyPending {
		t.Fatalf("reason = %q, want StandbyPending", reason)
	}
}

// TestDesiredMembersReportsMembersApplied asserts every member's cell
// reporting the tenant applied answers MembersApplied.
func TestDesiredMembersReportsMembersApplied(t *testing.T) {
	in := testInputs()
	tenant := slotTenant(2, 0)
	in.Cells = []CellCandidate{appliedCell("cell-a", tenant.Name), appliedCell("cell-b", tenant.Name)}
	status := placedStatus(3)
	status.Placement.Members = []v1alpha1.TenantMemberStatus{
		memberStatus("cell-a", v1alpha1.TenantMemberRoleActive, intPtr(0)),
		memberStatus("cell-b", v1alpha1.TenantMemberRoleActive, intPtr(1)),
	}
	slotZero := in.Cells[0]

	_, reason := desiredMembers(in, tenant, status, &slotZero, fixedNow)
	if reason != v1alpha1.TenantReasonMembersApplied {
		t.Fatalf("reason = %q, want MembersApplied", reason)
	}
}

// TestDesiredMembersPromotesTheNewestAppliedStandby asserts the promotion
// choice: the standby with the newer applied time takes the empty slot.
func TestDesiredMembersPromotesTheNewestAppliedStandby(t *testing.T) {
	in := testInputs()
	tenant := slotTenant(2, 1)
	in.Cells = []CellCandidate{
		appliedCell("cell-a", tenant.Name),
		appliedCell("cell-old", tenant.Name),
		appliedCell("cell-new", tenant.Name),
	}
	status := placedStatus(3)
	status.Placement.Members = []v1alpha1.TenantMemberStatus{
		memberStatus("cell-a", v1alpha1.TenantMemberRoleActive, intPtr(0)),
		memberStatus("cell-old", v1alpha1.TenantMemberRoleStandby, nil),
		memberStatus("cell-new", v1alpha1.TenantMemberRoleStandby, nil),
	}
	older := fixedNow.Add(-time.Hour)
	newer := fixedNow.Add(-time.Minute)
	in.LastSync = &SyncCache{Members: []AnnounceMember{
		{Cell: "cell-old", Namespace: "cells-ns", Role: v1alpha1.TenantMemberRoleStandby, AppliedAt: &older},
		{Cell: "cell-new", Namespace: "cells-ns", Role: v1alpha1.TenantMemberRoleStandby, AppliedAt: &newer},
	}}
	slotZero := in.Cells[0]

	members, _ := desiredMembers(in, tenant, status, &slotZero, fixedNow)
	promoted := findMember(members, "cell-new")
	if promoted == nil || promoted.Role != v1alpha1.TenantMemberRoleActive ||
		promoted.Slot == nil || *promoted.Slot != 1 {
		t.Fatalf("cell-new did not take slot 1: %+v", members)
	}
	stayed := findMember(members, "cell-old")
	if stayed == nil || stayed.Role != v1alpha1.TenantMemberRoleStandby {
		t.Fatalf("cell-old did not stay a standby: %+v", members)
	}
}

// TestPromotionBreaksATieByCellName asserts two standbys with the same
// applied time promote the lower cell name.
func TestPromotionBreaksATieByCellName(t *testing.T) {
	at := fixedNow
	standbys := []MemberBinding{
		{Cell: "cell-z", Namespace: "cells-ns", Role: v1alpha1.TenantMemberRoleStandby, Applied: true, Ready: true, AppliedAt: &at},
		{Cell: "cell-b", Namespace: "cells-ns", Role: v1alpha1.TenantMemberRoleStandby, Applied: true, Ready: true, AppliedAt: &at},
	}
	chosen := takePromotionSource(&standbys, map[string]bool{})
	if chosen == nil || chosen.Cell != "cell-b" {
		t.Fatalf("chosen = %+v, want cell-b", chosen)
	}
	if len(standbys) != 1 || standbys[0].Cell != "cell-z" {
		t.Fatalf("the remaining standbys = %+v, want cell-z alone", standbys)
	}
}

// TestPromotionSkipsAnUnappliedStandby asserts a standby whose cell does
// not report the tenant applied is no promotion source, so the slot falls
// through to the existing move path.
func TestPromotionSkipsAnUnappliedStandby(t *testing.T) {
	standbys := []MemberBinding{
		{Cell: "cell-b", Namespace: "cells-ns", Role: v1alpha1.TenantMemberRoleStandby, Ready: true, Applied: false},
	}
	if chosen := takePromotionSource(&standbys, map[string]bool{}); chosen != nil {
		t.Fatalf("an unapplied standby was promoted: %+v", chosen)
	}
}

// TestPromotionSkipsAStandbyThatIsNotReady asserts that a standby on a cell
// that is not ready takes no slot, also when its applied time is the newest.
// It stays a standby, and the ready one takes the slot.
func TestPromotionSkipsAStandbyThatIsNotReady(t *testing.T) {
	tenant := slotTenant(2, 2)
	older, newer := fixedNow.Add(-time.Hour), fixedNow.Add(-time.Minute)
	setup := func(cells ...CellCandidate) (Inputs, *v1alpha1.TenantStatus) {
		in := testInputs()
		in.Cells = cells
		status := placedStatus(3)
		status.Placement.Members = []v1alpha1.TenantMemberStatus{
			memberStatus("cell-a", v1alpha1.TenantMemberRoleActive, intPtr(0)),
			memberStatus("cell-down", v1alpha1.TenantMemberRoleStandby, nil),
			memberStatus("cell-up", v1alpha1.TenantMemberRoleStandby, nil),
		}
		in.LastSync = &SyncCache{Members: []AnnounceMember{
			{Cell: "cell-down", Namespace: "cells-ns", Role: v1alpha1.TenantMemberRoleStandby, AppliedAt: &newer},
			{Cell: "cell-up", Namespace: "cells-ns", Role: v1alpha1.TenantMemberRoleStandby, AppliedAt: &older},
		}}
		return in, status
	}
	slotZero := appliedCell("cell-a", tenant.Name)
	down := appliedCell("cell-down", tenant.Name)
	down.CellReady = false
	up := appliedCell("cell-up", tenant.Name)

	in, status := setup(slotZero, down, up)
	members, _ := desiredMembers(in, tenant, status, &slotZero, fixedNow)
	if m := findMember(members, "cell-up"); m == nil || m.slotValue() != 1 {
		t.Errorf("cell-up did not take slot 1: %+v", members)
	}
	if m := findMember(members, "cell-down"); m == nil || m.Role != v1alpha1.TenantMemberRoleStandby {
		t.Errorf("cell-down did not stay a standby: %+v", members)
	}
	if got := promotionCellForSlotZero(in, tenant, status); got == nil || got.Name != "cell-up" {
		t.Errorf("promotion for slot 0 = %+v, want cell-up", got)
	}

	in, status = setup(slotZero, down)
	members, reason := desiredMembers(in, tenant, status, &slotZero, fixedNow)
	if m := findMember(members, "cell-down"); m == nil || m.Role != v1alpha1.TenantMemberRoleStandby {
		t.Errorf("cell-down did not stay a standby with no other cell: %+v", members)
	}
	if reason != v1alpha1.TenantReasonSlotPending {
		t.Errorf("reason = %q, want SlotPending", reason)
	}
	if replacementExists(in, tenant, []MemberBinding{newMember(in, tenant, down,
		v1alpha1.TenantMemberRoleStandby, nil, fixedNow)}, map[string]bool{"cells-ns/cell-a": true}) {
		t.Error("a standby that is not ready counts as a replacement")
	}
}

// TestDesiredMembersScaleDownReleasesTheHighestSlots asserts a scale from
// three slots to two keeps slots 0 and 1, so the surviving indexes stay
// dense.
func TestDesiredMembersScaleDownReleasesTheHighestSlots(t *testing.T) {
	in := testInputs()
	tenant := slotTenant(2, 0)
	in.Cells = []CellCandidate{
		appliedCell("cell-a", tenant.Name), appliedCell("cell-b", tenant.Name), drainedHolder("cell-c", tenant.Name),
	}
	status := placedStatus(3)
	status.Placement.Members = []v1alpha1.TenantMemberStatus{
		memberStatus("cell-a", v1alpha1.TenantMemberRoleActive, intPtr(0)),
		memberStatus("cell-b", v1alpha1.TenantMemberRoleActive, intPtr(1)),
		memberStatus("cell-c", v1alpha1.TenantMemberRoleActive, intPtr(2)),
	}
	slotZero := in.Cells[0]

	members, _ := desiredMembers(in, tenant, status, &slotZero, fixedNow)
	if len(members) != 2 {
		t.Fatalf("members = %d, want 2: %+v", len(members), members)
	}
	if findMember(members, "cell-c") != nil {
		t.Fatalf("the highest slot was not released: %+v", members)
	}
	slots := map[int32]bool{}
	for _, m := range members {
		if m.Slot == nil {
			t.Fatalf("an active member carries no slot: %+v", m)
		}
		slots[*m.Slot] = true
	}
	if !slots[0] || !slots[1] {
		t.Fatalf("the surviving slots are not 0 and 1: %+v", slots)
	}
}

// TestDesiredMembersCountsAStandbyAgainstCapacity asserts a standby
// consumes one unit of its cell's maxTenantsPerCell: a cell already at its
// cap is no candidate.
func TestDesiredMembersCountsAStandbyAgainstCapacity(t *testing.T) {
	in := testInputs()
	in.MaxTenantsDefault = 1
	tenant := slotTenant(1, 1)
	full := readyCell("cell-b", "other-tenant")
	in.Cells = []CellCandidate{appliedCell("cell-a", tenant.Name), full}
	status := placedStatus(3)
	slotZero := in.Cells[0]

	members, reason := desiredMembers(in, tenant, status, &slotZero, fixedNow)
	if len(members) != 1 {
		t.Fatalf("members = %d, want 1: a full cell is no candidate: %+v", len(members), members)
	}
	if reason != v1alpha1.TenantReasonStandbyPending {
		t.Fatalf("reason = %q, want StandbyPending", reason)
	}
}

// TestDesiredMembersNeverPicksACellHoldingAMember asserts the added
// selection test: a cell that already holds a member of this tenant is
// never selected for a second slot.
func TestDesiredMembersNeverPicksACellHoldingAMember(t *testing.T) {
	in := testInputs()
	tenant := slotTenant(2, 0)
	in.Cells = []CellCandidate{appliedCell("cell-a", tenant.Name)}
	status := placedStatus(3)
	slotZero := in.Cells[0]

	members, _ := desiredMembers(in, tenant, status, &slotZero, fixedNow)
	if len(members) != 1 {
		t.Fatalf("members = %d, want 1: the one cell already holds slot 0: %+v", len(members), members)
	}
}

// TestDesiredMembersDropsAnEvacuatingCell asserts a member whose cell is
// evacuating leaves the set, and the slot takes a fresh candidate.
func TestDesiredMembersDropsAnEvacuatingCell(t *testing.T) {
	in := testInputs()
	tenant := slotTenant(2, 0)
	evacuating := appliedCell("cell-b", tenant.Name)
	evacuating.Evacuate = true
	in.Cells = []CellCandidate{appliedCell("cell-a", tenant.Name), evacuating, readyCell("cell-c")}
	status := placedStatus(3)
	status.Placement.Members = []v1alpha1.TenantMemberStatus{
		memberStatus("cell-a", v1alpha1.TenantMemberRoleActive, intPtr(0)),
		memberStatus("cell-b", v1alpha1.TenantMemberRoleActive, intPtr(1)),
	}
	slotZero := in.Cells[0]

	members, _ := desiredMembers(in, tenant, status, &slotZero, fixedNow)
	if findMember(members, "cell-b") != nil {
		t.Fatalf("an evacuating cell kept its member: %+v", members)
	}
	if findMember(members, "cell-c") == nil {
		t.Fatalf("slot 1 did not take a fresh candidate: %+v", members)
	}
}

// TestPlaceAppliesEveryMemberOnItsCell asserts the pass names the tenant
// on every member's cell, so the tenant's items and its placement
// rehydration seed apply on each of them.
func TestPlaceAppliesEveryMemberOnItsCell(t *testing.T) {
	in := testInputs()
	tenant := slotTenant(2, 1)
	in.Cells = []CellCandidate{
		appliedCell("cell-a", tenant.Name), readyCell("cell-b"), readyCell("cell-c"),
	}
	status := placedStatus(3)

	out, err := Place(context.Background(), in, tenant, status)
	if err != nil {
		t.Fatalf("Place: %v", err)
	}
	patched := map[string]bool{}
	for _, p := range out.CellPatches {
		patched[p.Name] = true
		if !containsString(p.Tenants, tenant.Name) {
			t.Fatalf("the patch for %s does not name the tenant: %+v", p.Name, p.Tenants)
		}
	}
	if !patched["cell-b"] || !patched["cell-c"] {
		t.Fatalf("the pass named the tenant on %v, want cell-b and cell-c as well", patched)
	}
	if len(status.Placement.Members) != 3 {
		t.Fatalf("status members = %+v, want three", status.Placement.Members)
	}
}

// TestPlaceReportsSlotPendingOnTheCondition asserts the member reason
// reaches the Placed condition, and that it outranks the reason the
// existing keep path set.
func TestPlaceReportsSlotPendingOnTheCondition(t *testing.T) {
	in := testInputs()
	tenant := slotTenant(2, 0)
	in.Cells = []CellCandidate{appliedCell("cell-a", tenant.Name)}
	status := placedStatus(3)

	if _, err := Place(context.Background(), in, tenant, status); err != nil {
		t.Fatalf("Place: %v", err)
	}
	cond := condition(status)
	if cond == nil || cond.Reason != v1alpha1.TenantReasonSlotPending {
		t.Fatalf("condition = %+v, want SlotPending", cond)
	}
	if cond.Status != metav1.ConditionFalse {
		t.Fatalf("status = %q, want False", cond.Status)
	}
}

// TestPlaceKeepsTenantPlacedForASingleMemberTenant asserts a tenant that
// asks for one member and no standby keeps today's reason, so every
// earlier rule is unchanged for it.
func TestPlaceKeepsTenantPlacedForASingleMemberTenant(t *testing.T) {
	in := testInputs()
	tenant := testTenant()
	in.Cells = []CellCandidate{appliedCell("cell-a", tenant.Name)}
	status := placedStatus(3)

	if _, err := Place(context.Background(), in, tenant, status); err != nil {
		t.Fatalf("Place: %v", err)
	}
	cond := condition(status)
	if cond == nil || cond.Reason != v1alpha1.TenantReasonTenantPlaced {
		t.Fatalf("condition = %+v, want TenantPlaced", cond)
	}
}
