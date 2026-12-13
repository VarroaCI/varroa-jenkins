package controller

import (
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller/cells"
)

// TestTenantReconciler_PlacementMovedPublishesOnMoveOnly checks that a first bind
// yields no event, that a move to another cell yields one, and that an
// unchanged cell yields none.
func TestTenantReconciler_PlacementMovedPublishesOnMoveOnly(t *testing.T) {
	bound := &v1alpha1.TenantPlacementStatus{Cluster: "core", Cell: "cell-b", CellNamespace: "varroa-system"}

	if _, ok := placementMovedEvent("team-a", "", bound); ok {
		t.Fatal("a first bind must publish nothing")
	}
	if _, ok := placementMovedEvent("team-a", "cell-b", bound); ok {
		t.Fatal("an unchanged cell must publish nothing")
	}
	ev, ok := placementMovedEvent("team-a", "cell-a", bound)
	if !ok {
		t.Fatal("a move must publish one event")
	}
	if ev.Type != "tenant.placement_moved" || ev.Source != "operator" || ev.Reason != "cell-a" ||
		ev.Controller != "cell-b" || ev.Namespace != "varroa-system" || ev.ItemPath != "team-a" || ev.Tenant != "team-a" {
		t.Errorf("event = %+v", ev)
	}
}

// TestTenantPassEvent_TagsOnlyAnEventThatNamesATenant checks that a
// placement-pass event that names a tenant carries it with the tenant folder
// as its item path, and that an event that names none carries neither.
func TestTenantPassEvent_TagsOnlyAnEventThatNamesATenant(t *testing.T) {
	placed := tenantPassEvent(cells.ActivityEvent{Type: "tenant.placed", Message: "tenant payments placed on cell cells/cell-1", Tenant: "payments"})
	if placed.Tenant != "payments" || placed.ItemPath != "payments" || placed.Source != "operator" || placed.Type != "tenant.placed" {
		t.Errorf("tenant.placed event = %+v, want tenant payments and item path payments from the operator", placed)
	}
	purge := tenantPassEvent(cells.ActivityEvent{Type: "tenant.purge_failed", Message: "cluster core tenant payments: schedule purge failed 10 times"})
	if purge.Tenant != "" || purge.ItemPath != "" {
		t.Errorf("tenant.purge_failed event = %+v, want no tenant and no item path", purge)
	}
}
