package api

import (
	"errors"
	"net/http"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// TestTenantTag_NamesOnlyAPathOfAPipelinesTenant asserts the tag names the
// tenant only for a pipelines tenant and an item path in its folder. Every
// other case keeps the item path and names no tenant.
func TestTenantTag_NamesOnlyAPathOfAPipelinesTenant(t *testing.T) {
	payments := TenantRef{Cluster: "core", Namespace: "cells", Controller: "cell-1", Tenant: "payments", TenantName: "payments", Folder: "payments"}
	controller := TenantRef{Cluster: "core", Namespace: "ns-a", Controller: "ctrl-a", Tenant: "ns-a/ctrl-a", TenantName: "ctrl-a"}
	disagrees := TenantRef{Tenant: "payments", Folder: "billing"}
	cases := []struct {
		name       string
		ref        TenantRef
		itemPath   string
		wantTenant string
	}{
		{"a job of the tenant", payments, "payments/app", "payments"},
		{"a nested job of the tenant", payments, "payments/folder/app", "payments"},
		{"the tenant folder", payments, "payments", "payments"},
		{"a job of another tenant", payments, "billing/app", ""},
		{"a folder that only starts with the tenant name", payments, "payments-old/app", ""},
		{"no item path", payments, "", ""},
		{"a controller tenant", controller, "svc/main", ""},
		{"a reference whose folder is not its tenant", disagrees, "billing/app", ""},
		{"a dot-dot segment that leaves the folder", payments, "payments/jobs-a/../other", ""},
		{"a dot-dot segment that enters another folder", payments, "payments/../billing/deploy", ""},
		{"an empty segment", payments, "payments//deploy", ""},
		{"a dot segment", payments, "payments/./deploy", ""},
		{"a trailing slash", payments, "payments/deploy/", ""},
		{"a clean job path of the tenant", payments, "payments/jobs-a/deploy", "payments"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tenantTag(tc.ref, tc.itemPath)
			if got.Tenant != tc.wantTenant || got.ItemPath != tc.itemPath {
				t.Fatalf("tenantTag = %+v, want tenant %q and item path %q", got, tc.wantTenant, tc.itemPath)
			}
		})
	}
}

// TestStoredTenantTag_ParsesTheStoredValue asserts a stored tenant value
// names the tenant only when it is a pipelines tenant.
func TestStoredTenantTag_ParsesTheStoredValue(t *testing.T) {
	cases := []struct {
		tenant, itemPath, wantTenant string
	}{
		{"payments", "payments/app", "payments"},
		{"payments", "payments", "payments"},
		{"ns-a/ctrl-a", "svc/main", ""},
		{"", "payments/app", ""},
		{"a/b/c", "a/b/c/app", ""},
	}
	for _, tc := range cases {
		got := storedTenantTag(tc.tenant, tc.itemPath)
		if got.Tenant != tc.wantTenant || got.ItemPath != tc.itemPath {
			t.Errorf("storedTenantTag(%q, %q) = %+v, want tenant %q", tc.tenant, tc.itemPath, got, tc.wantTenant)
		}
	}
}

// TestTenantTag_ApplyKeepsEveryOtherField asserts Apply sets the tenant and
// the item path and keeps the rest of the event.
func TestTenantTag_ApplyKeepsEveryOtherField(t *testing.T) {
	in := activity.Event{Type: "pipeline.run_requested", Cluster: "member-b", Message: "m", ItemPath: "old"}
	got := TenantTag{Tenant: "payments", ItemPath: "payments/app"}.Apply(in)
	want := activity.Event{Type: "pipeline.run_requested", Cluster: "member-b", Message: "m", Tenant: "payments", ItemPath: "payments/app"}
	if got != want {
		t.Fatalf("Apply = %+v, want %+v", got, want)
	}
}

// TestReleaseFleetLock_TagsTheHolderTenant asserts both force release events
// carry the tenant and the job path of the released row's own run. A lock
// that another tenant owns gives that owner no tag, and a holder of a
// controller tenant gives no tag.
func TestReleaseFleetLock_TagsTheHolderTenant(t *testing.T) {
	cases := []struct {
		name       string
		lockName   string
		tenant     string
		jobPath    string
		wantTenant string
	}{
		{"a lock of the holder's own tenant", "acme/deploy-prod", "acme", "acme/release", "acme"},
		{"a lock that another tenant exports", "platform/deploy-prod", "acme", "acme/release", "acme"},
		{"a holder of a controller tenant", "ns-a/ctrl-a/deploy-prod", "ns-a/ctrl-a", "svc/main", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name+", released", func(t *testing.T) {
			releaser := &fakeFleetLockReleaser{resp: recordstore.FleetLockForceReleaseResponse{
				Outcome: recordstore.FleetLockForceReleased, Cluster: "core", Tenant: tc.tenant, JobPath: tc.jobPath,
			}}
			srv, sink := releaseTestServer(t, releaser, releaseRule)
			reader := newFakeRecordReader()
			reader.allLocks = []recordstore.FleetLock{lockRow(tc.lockName, "run-1", tc.tenant, tc.jobPath, "releasing", lockTestBase)}
			srv.deps.RecordStore = reader
			if _, serr := srv.ReleaseFleetLock(t.Context(), testClaims(), tc.lockName, "run-1", "the old pod is gone", "user"); serr != nil {
				t.Fatalf("ReleaseFleetLock: %v", serr)
			}
			if len(sink.events) != 1 {
				t.Fatalf("activity events = %d, want 1", len(sink.events))
			}
			if e := sink.events[0]; e.Type != "fleetlock.force_released" || e.Tenant != tc.wantTenant || e.ItemPath != tc.jobPath {
				t.Fatalf("event = %+v, want tenant %q and item path %q", e, tc.wantTenant, tc.jobPath)
			}
		})
		t.Run(tc.name+", unconfirmed", func(t *testing.T) {
			srv, sink := releaseTestServer(t, &fakeFleetLockReleaser{err: errors.New("nats: timeout")}, releaseRule)
			reader := newFakeRecordReader()
			reader.allLocks = []recordstore.FleetLock{lockRow(tc.lockName, "run-1", tc.tenant, tc.jobPath, "releasing", lockTestBase)}
			srv.deps.RecordStore = reader
			_, serr := srv.ReleaseFleetLock(t.Context(), testClaims(), tc.lockName, "run-1", "the old pod is gone", "user")
			if serr == nil || serr.Status != http.StatusServiceUnavailable {
				t.Fatalf("ReleaseFleetLock error = %+v, want 503", serr)
			}
			if len(sink.events) != 1 {
				t.Fatalf("activity events = %d, want 1", len(sink.events))
			}
			if e := sink.events[0]; e.Type != "fleetlock.force_release_unconfirmed" || e.Tenant != tc.wantTenant || e.ItemPath != tc.jobPath {
				t.Fatalf("event = %+v, want tenant %q and item path %q", e, tc.wantTenant, tc.jobPath)
			}
		})
	}
}

// TestRequestTargetEvent asserts that Event copies the request fields and
// leaves the caller fields empty.
func TestRequestTargetEvent(t *testing.T) {
	reached := TenantRef{Cluster: "core", Namespace: "cells", Controller: "cell-b"}
	payments := TenantRef{Cluster: "core", Namespace: "cells", Controller: "cell-1", Tenant: "payments", TenantName: "payments", Folder: "payments"}
	got := requestTarget(reached, payments, "payments/app", activity.RunRequestedType, "m").Event()
	want := activity.Event{
		Type: activity.RunRequestedType, Message: "m", Cluster: "core",
		Namespace: "cells", Controller: "cell-b", Tenant: "payments", ItemPath: "payments/app",
	}
	if got != want {
		t.Fatalf("Event() = %+v, want %+v", got, want)
	}
	controller := TenantRef{Cluster: "core", Namespace: "ns-a", Controller: "ctrl-a", Tenant: "ns-a/ctrl-a", TenantName: "ctrl-a"}
	if e := requestTarget(controller, controller, "svc/main", activity.RunCancelRequestedType, "m").Event(); e.Tenant != "" || e.Controller != "ctrl-a" {
		t.Fatalf("controller tenant event = %+v, want no tenant and controller ctrl-a", e)
	}
}
