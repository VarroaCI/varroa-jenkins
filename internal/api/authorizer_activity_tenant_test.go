package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/api/sse"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/rbac"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// tenantActivityRoles holds a pipelines reader, a pipelines writer with no
// read, and a cell reader with controllers read only.
func tenantActivityRoles() []*v1alpha1.VarroaRole {
	return []*v1alpha1.VarroaRole{
		{ObjectMeta: metav1.ObjectMeta{Name: "pipelines-reader"}, Spec: v1alpha1.VarroaRoleSpec{
			APIRules: []v1alpha1.APIRule{{Resources: []string{"pipelines"}, Verbs: []string{"read"}}},
		}},
		{ObjectMeta: metav1.ObjectMeta{Name: "pipelines-writer"}, Spec: v1alpha1.VarroaRoleSpec{
			APIRules: []v1alpha1.APIRule{{Resources: []string{"pipelines"}, Verbs: []string{"write"}}},
		}},
		{ObjectMeta: metav1.ObjectMeta{Name: "cell-reader"}, Spec: v1alpha1.VarroaRoleSpec{
			APIRules: []v1alpha1.APIRule{{Resources: []string{"controllers"}, Verbs: []string{"read"}}},
		}},
	}
}

func tenantActivityBinding(role string, scope *v1alpha1.VarroaRoleBindingScope) *v1alpha1.VarroaRoleBinding {
	return &v1alpha1.VarroaRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "b"},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "reader"}},
			RoleRef:  role,
			Scope:    scope,
		},
	}
}

// tenantActivityEvents names one event per answer the tenant branch gives.
// Every event is on the shared cell cells/cell-1, which hosts payments and
// billing.
var tenantActivityEvents = map[string]activity.Event{
	"own tenant job":           {Cluster: "core", Namespace: "cells", Controller: "cell-1", Type: "build.claim_vetoed", Tenant: "payments", ItemPath: "payments/app"},
	"own tenant other job":     {Cluster: "core", Namespace: "cells", Controller: "cell-1", Type: "build.failed", Tenant: "payments", ItemPath: "payments/deploy"},
	"own tenant folder":        {Cluster: "core", Namespace: "cells", Controller: "cell-1", Type: "tenant.placement_moved", Tenant: "payments", ItemPath: "payments"},
	"own tenant, no item path": {Cluster: "core", Namespace: "cells", Controller: "cell-1", Type: "tenant.webhook_failed", Tenant: "payments"},
	"own tenant, global":       {Cluster: "core", Type: "fleetlock.wait_exceeded", Tenant: "payments", ItemPath: "payments/app"},
	"other tenant job":         {Cluster: "core", Namespace: "cells", Controller: "cell-1", Type: "build.failed", Tenant: "billing", ItemPath: "billing/app"},
	"cross-tenant item path":   {Cluster: "core", Namespace: "cells", Controller: "cell-1", Type: "build.claim_vetoed", Tenant: "payments", ItemPath: "billing/app"},
	"cell event, no tenant":    {Cluster: "core", Namespace: "cells", Controller: "cell-1", Type: "connected"},
	"cell event with job path": {Cluster: "core", Namespace: "cells", Controller: "cell-1", Type: "item.updated", ItemPath: "payments/app"},
	"synthetic tenant value":   {Cluster: "core", Namespace: "cells", Controller: "cell-1", Type: "build.failed", Tenant: "cells/cell-1", ItemPath: "app"},
	"global event, no tenant":  {Cluster: "core", Type: "user.created"},
}

// TestCanReadActivityEvent_TenantBranch lists, for each grant shape, the
// events of tenantActivityEvents that the caller reads. Every event that a
// row does not list must be denied, so the table also proves that the
// tenant branch reads no event of another tenant, no cell event without a
// tenant, and no event whose item path is outside the tenant folder.
func TestCanReadActivityEvent_TenantBranch(t *testing.T) {
	payments := []v1alpha1.TenantScope{{Name: "payments"}}
	tests := []struct {
		name     string
		bindings []*v1alpha1.VarroaRoleBinding
		tenants  []*v1alpha1.Tenant
		claims   *auth.Claims
		reads    []string
	}{
		{
			name:     "tenant-scoped pipelines reader",
			bindings: []*v1alpha1.VarroaRoleBinding{tenantActivityBinding("pipelines-reader", &v1alpha1.VarroaRoleBindingScope{Tenants: payments})},
			claims:   &auth.Claims{Subject: "reader"},
			reads:    []string{"own tenant job", "own tenant other job", "own tenant folder", "own tenant, global"},
		},
		{
			name: "tenant-scoped reader narrowed to one job",
			bindings: []*v1alpha1.VarroaRoleBinding{tenantActivityBinding("pipelines-reader", &v1alpha1.VarroaRoleBindingScope{
				Tenants: []v1alpha1.TenantScope{{Name: "payments", Jobs: []string{"app"}}},
			})},
			claims: &auth.Claims{Subject: "reader"},
			reads:  []string{"own tenant job", "own tenant, global"},
		},
		{
			name: "tenant-scoped reader with the glob *",
			bindings: []*v1alpha1.VarroaRoleBinding{tenantActivityBinding("pipelines-reader", &v1alpha1.VarroaRoleBindingScope{
				Tenants: []v1alpha1.TenantScope{{Name: "payments", Jobs: []string{"*"}}},
			})},
			claims: &auth.Claims{Subject: "reader"},
			reads:  []string{"own tenant job", "own tenant other job", "own tenant, global"},
		},
		{
			name: "tenant-scoped reader with the glob **",
			bindings: []*v1alpha1.VarroaRoleBinding{tenantActivityBinding("pipelines-reader", &v1alpha1.VarroaRoleBindingScope{
				Tenants: []v1alpha1.TenantScope{{Name: "payments", Jobs: []string{"**"}}},
			})},
			claims: &auth.Claims{Subject: "reader"},
			reads:  []string{"own tenant job", "own tenant other job", "own tenant, global"},
		},
		{
			name: "a glob grant beside a grant with no glob",
			bindings: []*v1alpha1.VarroaRoleBinding{
				tenantActivityBinding("pipelines-reader", &v1alpha1.VarroaRoleBindingScope{
					Tenants: []v1alpha1.TenantScope{{Name: "payments", Jobs: []string{"*"}}},
				}),
				{
					ObjectMeta: metav1.ObjectMeta{Name: "b2"},
					Spec: v1alpha1.VarroaRoleBindingSpec{
						Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "reader"}},
						RoleRef:  "pipelines-reader",
						Scope:    &v1alpha1.VarroaRoleBindingScope{Tenants: []v1alpha1.TenantScope{{Name: "payments"}}},
					},
				},
			},
			claims: &auth.Claims{Subject: "reader"},
			reads:  []string{"own tenant job", "own tenant other job", "own tenant folder", "own tenant, global"},
		},
		{
			name:     "tenant-scoped writer without read",
			bindings: []*v1alpha1.VarroaRoleBinding{tenantActivityBinding("pipelines-writer", &v1alpha1.VarroaRoleBindingScope{Tenants: payments})},
			claims:   &auth.Claims{Subject: "reader"},
		},
		{
			name: "Tenant member",
			tenants: []*v1alpha1.Tenant{{
				ObjectMeta: metav1.ObjectMeta{Name: "payments"},
				Spec:       v1alpha1.TenantSpec{RoleRef: "pipelines-reader", Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "reader"}}},
			}},
			claims: &auth.Claims{Subject: "reader"},
			reads:  []string{"own tenant job", "own tenant other job", "own tenant folder", "own tenant, global"},
		},
		{
			name:     "cluster-wide pipelines reader",
			bindings: []*v1alpha1.VarroaRoleBinding{tenantActivityBinding("pipelines-reader", nil)},
			claims:   &auth.Claims{Subject: "reader"},
			reads:    []string{"own tenant job", "own tenant other job", "own tenant folder", "own tenant, global", "other tenant job"},
		},
		{
			name:     "cell reader keeps every event of the cell",
			bindings: []*v1alpha1.VarroaRoleBinding{tenantActivityBinding("cell-reader", &v1alpha1.VarroaRoleBindingScope{Namespaces: []string{"cells"}})},
			claims:   &auth.Claims{Subject: "reader"},
			reads: []string{"own tenant job", "own tenant other job", "own tenant folder", "own tenant, no item path",
				"other tenant job", "cross-tenant item path", "cell event, no tenant", "cell event with job path", "synthetic tenant value"},
		},
		{
			name:     "nil claims",
			bindings: []*v1alpha1.VarroaRoleBinding{tenantActivityBinding("pipelines-reader", &v1alpha1.VarroaRoleBindingScope{Tenants: payments})},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := NewAuthorizer(testResolverWithTenants(tenantActivityRoles(), tt.bindings, tt.tenants), false)
			want := map[string]bool{}
			for _, name := range tt.reads {
				if _, ok := tenantActivityEvents[name]; !ok {
					t.Fatalf("test table names unknown event %q", name)
				}
				want[name] = true
			}
			scope := a.ActivityScope(tt.claims)
			for name, e := range tenantActivityEvents {
				got := a.CanReadActivityEvent(tt.claims, e, "core")
				if got != want[name] {
					t.Errorf("event %q: CanReadActivityEvent = %v, want %v", name, got, want[name])
				}
				if got && !scope.Admits(e) {
					t.Errorf("event %q: the predicate admits it, but scope %+v does not", name, scope)
				}
			}
		})
	}
}

// tenantReaderServer serves GET /activity and the live stream for a caller
// whose only grant is a tenant-scoped pipelines read on payments.
func tenantReaderServer(backfill activity.Backfill, broadcaster sse.EventSource) *Server {
	bindings := []*v1alpha1.VarroaRoleBinding{tenantActivityBinding("pipelines-reader",
		&v1alpha1.VarroaRoleBindingScope{Tenants: []v1alpha1.TenantScope{{Name: "payments"}}})}
	return NewServer(&Dependencies{
		Backfill:    backfill,
		Broadcaster: broadcaster,
		Authorizer:  NewAuthorizer(testResolverWithTenants(tenantActivityRoles(), bindings, nil), false),
		Logger:      slog.Default(),
	})
}

// tenantReaderEvents holds one event of each answer the tenant reader gets
// on GET /activity and on the live stream.
func tenantReaderEvents() []activity.Event {
	now := time.Now().UTC()
	return []activity.Event{
		{Timestamp: now, Cluster: "core", Namespace: "cells", Controller: "cell-1", Source: "operator", Type: "command.failed", Tenant: "payments", ItemPath: "payments/app", Message: "own"},
		{Timestamp: now, Cluster: "core", Namespace: "cells", Controller: "cell-1", Source: "recorder", Type: "build.failed", Tenant: "billing", ItemPath: "billing/app", Message: "other"},
		{Timestamp: now, Cluster: "core", Namespace: "cells", Controller: "cell-1", Source: "mite", Type: "connected", Message: "cell"},
	}
}

// TestHandleActivity_TenantReaderSeesOwnTenantEvents asserts GET /activity
// pushes the tenant into the scope and returns only the caller's tenant
// event of the shared cell.
func TestHandleActivity_TenantReaderSeesOwnTenantEvents(t *testing.T) {
	backfill := &fakeBackfill{events: tenantReaderEvents()}
	srv := tenantReaderServer(backfill, nil)
	req := httptest.NewRequest(http.MethodGet, "/activity", nil).
		WithContext(contextWithClaims(context.Background(), &auth.Claims{Subject: "reader"}))
	w := httptest.NewRecorder()

	srv.handleActivity(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if len(backfill.queries) != 1 || !reflect.DeepEqual(backfill.queries[0].Scope, activity.Scope{Tenants: []string{"payments"}}) {
		t.Fatalf("queries = %+v, want one query with the scope of tenant payments", backfill.queries)
	}
	var page struct {
		Items []activity.Event `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Message != "own" || page.Items[0].Tenant != "payments" {
		t.Fatalf("items = %+v, want only the own tenant event", page.Items)
	}
}

// TestHandleActivityStream_TenantReaderSeesOwnTenantEvents asserts the live
// stream sends the tenant reader only the event of its own tenant.
func TestHandleActivityStream_TenantReaderSeesOwnTenantEvents(t *testing.T) {
	events := tenantReaderEvents()
	ch := make(chan sse.Record, len(events))
	for _, e := range events {
		ch <- sse.Record{Event: e.Type, Data: e}
	}
	close(ch)
	srv := tenantReaderServer(nil, &fakeActivitySource{ch: ch})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/activity/stream", nil).
		WithContext(authContext(&auth.Claims{Subject: "reader"}))
	w := httptest.NewRecorder()

	srv.handleActivityStream(w, req)

	body := w.Body.String()
	if n := strings.Count(body, "event: activity\n"); n != 1 {
		t.Fatalf("activity frames = %d, want 1: %s", n, body)
	}
	if !strings.Contains(body, `"message":"own"`) || !strings.Contains(body, `"tenant":"payments"`) {
		t.Fatalf("stream does not hold the own tenant event: %s", body)
	}
}

// TestRunDismissEventsNameThePipelinesTenant asserts the failure and note
// dismiss events carry the run's pipelines tenant, and no tenant for a run
// of a controller with no cell role.
func TestRunDismissEventsNameThePipelinesTenant(t *testing.T) {
	cellRun := recordstore.Run{Cluster: "core", Namespace: "cells", Cell: "cell-1", Tenant: "payments", JobPath: "payments/app"}
	controllerRun := recordstore.Run{Cluster: "core", Namespace: "test-ns", Cell: "ci", Tenant: "test-ns/ci", JobPath: "svc/main"}
	for _, restore := range []bool{false, true} {
		if got := runDismissEvent(cellRun, restore).Tenant; got != "payments" {
			t.Errorf("run dismiss (restore %v) tenant = %q, want payments", restore, got)
		}
		if got := runNoteDismissEvent(cellRun, restore).Tenant; got != "payments" {
			t.Errorf("note dismiss (restore %v) tenant = %q, want payments", restore, got)
		}
		if got := runDismissEvent(controllerRun, restore).Tenant; got != "" {
			t.Errorf("run dismiss of a controller run (restore %v) tenant = %q, want none", restore, got)
		}
		if got := runNoteDismissEvent(controllerRun, restore).Tenant; got != "" {
			t.Errorf("note dismiss of a controller run (restore %v) tenant = %q, want none", restore, got)
		}
	}
}

// TestActivityScope_PushesTheJobPatternsOfANarrowedTenant asserts a tenant
// whose read grants all carry job globs leaves Scope.Tenants and enters
// Scope.TenantJobs with the patterns of PipelineReadJobPatterns, a tenant
// with an unrestricted read grant stays in Scope.Tenants, and a tenant with
// no read grant leaves the scope.
func TestActivityScope_PushesTheJobPatternsOfANarrowedTenant(t *testing.T) {
	claims := &auth.Claims{Subject: "reader"}
	bindings := []*v1alpha1.VarroaRoleBinding{
		tenantActivityBinding("pipelines-reader", &v1alpha1.VarroaRoleBindingScope{Tenants: []v1alpha1.TenantScope{
			{Name: "payments", Jobs: []string{"app"}},
			{Name: "billing"},
		}}),
	}
	a := NewAuthorizer(testResolverWithTenants(tenantActivityRoles(), bindings, nil), false)
	patterns, ok := a.PipelineReadJobPatterns(claims, TenantRef{Tenant: "payments", Folder: "payments"})
	if !ok || len(patterns) == 0 {
		t.Fatalf("setup: payments patterns = %v, %v", patterns, ok)
	}
	want := activity.Scope{
		Tenants:    []string{"billing"},
		TenantJobs: []activity.TenantJobs{{Tenant: "payments", Patterns: patterns}},
	}
	if got := a.ActivityScope(claims); !reflect.DeepEqual(got, want) {
		t.Fatalf("ActivityScope() = %+v, want %+v", got, want)
	}

	writer := NewAuthorizer(testResolverWithTenants(tenantActivityRoles(), []*v1alpha1.VarroaRoleBinding{
		tenantActivityBinding("pipelines-writer", &v1alpha1.VarroaRoleBindingScope{Tenants: []v1alpha1.TenantScope{{Name: "payments"}}}),
	}, nil), false)
	if got := writer.ActivityScope(claims); !reflect.DeepEqual(got, activity.Scope{}) {
		t.Fatalf("ActivityScope() of a writer with no read = %+v, want the zero scope", got)
	}
}

// recreatedTenantAuthorizer answers an Authorizer whose Tenant payments was
// created at created, with the user reader as its member, a tenant-scoped
// pipelines read binding for the user scoped, and a cell read binding for
// the user operator.
func recreatedTenantAuthorizer(created time.Time) *Authorizer {
	tenants := []*v1alpha1.Tenant{{
		ObjectMeta: metav1.ObjectMeta{Name: "payments", CreationTimestamp: metav1.NewTime(created)},
		Spec:       v1alpha1.TenantSpec{RoleRef: "pipelines-reader", Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "reader"}}},
	}}
	bindings := []*v1alpha1.VarroaRoleBinding{
		{ObjectMeta: metav1.ObjectMeta{Name: "scoped"}, Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "scoped"}}, RoleRef: "pipelines-reader",
			Scope: &v1alpha1.VarroaRoleBindingScope{Tenants: []v1alpha1.TenantScope{{Name: "payments"}}},
		}},
		{ObjectMeta: metav1.ObjectMeta{Name: "operator"}, Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "operator"}}, RoleRef: "cell-reader",
			Scope: &v1alpha1.VarroaRoleBindingScope{Namespaces: []string{"cells"}},
		}},
	}
	return NewAuthorizer(testResolverWithTenants(tenantActivityRoles(), bindings, tenants), false)
}

// TestCanReadActivityEvent_FencesEventsOfAnEarlierTenantObject asserts that
// a tenant event from before the creation time of the present Tenant object
// is not readable through a tenant grant, for a member and for a binding
// scoped to the tenant, and that a reader of the cell still reads it. The
// scope of ActivityScope carries the same time, so the SQL arm leaves the
// event out too.
func TestCanReadActivityEvent_FencesEventsOfAnEarlierTenantObject(t *testing.T) {
	created := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	a := recreatedTenantAuthorizer(created)
	old := activity.Event{Timestamp: created.Add(-time.Hour), Cluster: "core", Namespace: "cells", Controller: "cell-1",
		Type: "tenant.placement_moved", Tenant: "payments", ItemPath: "payments"}
	oldJob := activity.Event{Timestamp: created.Add(-time.Minute), Cluster: "core", Namespace: "cells", Controller: "cell-1",
		Type: "build.failed", Tenant: "payments", ItemPath: "payments/app"}
	fresh := activity.Event{Timestamp: created.Add(time.Minute), Cluster: "core", Namespace: "cells", Controller: "cell-1",
		Type: "build.failed", Tenant: "payments", ItemPath: "payments/app"}

	for _, subject := range []string{"reader", "scoped"} {
		claims := &auth.Claims{Subject: subject}
		for name, e := range map[string]activity.Event{"old folder event": old, "old job event": oldJob} {
			if a.CanReadActivityEvent(claims, e, "core") {
				t.Errorf("%s reads the %s of an earlier Tenant object", subject, name)
			}
		}
		if !a.CanReadActivityEvent(claims, fresh, "core") {
			t.Errorf("%s does not read the event of the present Tenant object", subject)
		}
		scope := a.ActivityScope(claims)
		if scope.Admits(oldJob) || !scope.Admits(fresh) {
			t.Errorf("%s scope %+v: Admits(old) = %v, Admits(fresh) = %v; want false and true",
				subject, scope, scope.Admits(oldJob), scope.Admits(fresh))
		}
	}
	if !a.CanReadActivityEvent(&auth.Claims{Subject: "operator"}, old, "core") {
		t.Error("the reader of the cell lost the old event of the cell")
	}
}

// TestHandleActivityStream_FencesEventsOfAnEarlierTenantObject asserts the
// live stream, which reads no SQL, sends a member of the present Tenant
// object only the event from after its creation.
func TestHandleActivityStream_FencesEventsOfAnEarlierTenantObject(t *testing.T) {
	created := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	events := []activity.Event{
		{Timestamp: created.Add(-time.Hour), Cluster: "core", Namespace: "cells", Controller: "cell-1", Source: "operator",
			Type: "tenant.placement_moved", Tenant: "payments", ItemPath: "payments", Message: "old"},
		{Timestamp: created.Add(30 * time.Second), Cluster: "core", Namespace: "cells", Controller: "cell-1", Source: "recorder",
			Type: "build.failed", Tenant: "payments", ItemPath: "payments/app", Message: "fresh"},
	}
	ch := make(chan sse.Record, len(events))
	for _, e := range events {
		ch <- sse.Record{Event: e.Type, Data: e}
	}
	close(ch)
	srv := NewServer(&Dependencies{
		Broadcaster: &fakeActivitySource{ch: ch},
		Authorizer:  recreatedTenantAuthorizer(created),
		Logger:      slog.Default(),
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/activity/stream", nil).
		WithContext(authContext(&auth.Claims{Subject: "reader"}))
	w := httptest.NewRecorder()

	srv.handleActivityStream(w, req)

	body := w.Body.String()
	if strings.Count(body, "event: activity\n") != 1 || !strings.Contains(body, `"message":"fresh"`) {
		t.Fatalf("stream = %s, want only the fresh event", body)
	}
}

// TestActivityScope_IsCanonical asserts ActivityScope sorts the patterns of a
// narrowed tenant and keeps each pattern once, whatever order the resolver
// answers the grants in, so the cursor key of one caller stays stable.
func TestActivityScope_IsCanonical(t *testing.T) {
	claims := &auth.Claims{Subject: "reader"}
	bindings := []*v1alpha1.VarroaRoleBinding{
		tenantActivityBinding("pipelines-reader", &v1alpha1.VarroaRoleBindingScope{Tenants: []v1alpha1.TenantScope{
			{Name: "payments", Jobs: []string{"z-job", "a-job"}},
		}}),
		{ObjectMeta: metav1.ObjectMeta{Name: "b2"}, Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "reader"}}, RoleRef: "pipelines-reader",
			Scope: &v1alpha1.VarroaRoleBindingScope{Tenants: []v1alpha1.TenantScope{{Name: "payments", Jobs: []string{"a-job"}}}},
		}},
	}
	a := NewAuthorizer(testResolverWithTenants(tenantActivityRoles(), bindings, nil), false)

	scope := a.ActivityScope(claims)
	if len(scope.TenantJobs) != 1 {
		t.Fatalf("TenantJobs = %+v, want one entry", scope.TenantJobs)
	}
	patterns := scope.TenantJobs[0].Patterns
	if len(patterns) != 2 || !slices.IsSorted(patterns) || !strings.Contains(patterns[0], "a-job") || !strings.Contains(patterns[1], "z-job") {
		t.Fatalf("patterns = %v, want the a-job and z-job patterns, sorted, each once", patterns)
	}
}

// TestCanReadActivityEvent_FenceCoversTheCreationSecond asserts an event in
// the creation second of the present Tenant object is refused through the
// event check and the scope, and that the scope carries the end of that
// second as its Since value for the SQL arm. Kubernetes stores the creation
// time in whole seconds, so an older object can record an event in that
// second.
func TestCanReadActivityEvent_FenceCoversTheCreationSecond(t *testing.T) {
	created := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	a := recreatedTenantAuthorizer(created)
	claims := &auth.Claims{Subject: "reader"}
	inside := activity.Event{Timestamp: created.Add(100 * time.Millisecond), Cluster: "core", Namespace: "cells", Controller: "cell-1",
		Type: "build.failed", Tenant: "payments", ItemPath: "payments/app"}
	after := inside
	after.Timestamp = created.Add(time.Second)

	if a.CanReadActivityEvent(claims, inside, "core") {
		t.Error("the event check admits an event of the creation second")
	}
	if !a.CanReadActivityEvent(claims, after, "core") {
		t.Error("the event check refuses an event after the creation second")
	}
	scope := a.ActivityScope(claims)
	want := []activity.TenantSince{{Tenant: "payments", At: created.Add(time.Second)}}
	if !reflect.DeepEqual(scope.Since, want) {
		t.Fatalf("Since = %+v, want %+v", scope.Since, want)
	}
	if scope.Admits(inside) || !scope.Admits(after) {
		t.Errorf("Admits(inside) = %v, Admits(after) = %v; want false and true", scope.Admits(inside), scope.Admits(after))
	}
}

// flippingTenantIndexer answers the old Tenant object on the first lookup and
// the new one on each later lookup, as an informer does when the new object
// arrives during one check.
type flippingTenantIndexer struct {
	cache.Indexer
	old, fresh *v1alpha1.Tenant
	gets       int
}

func (f *flippingTenantIndexer) GetByKey(string) (interface{}, bool, error) {
	f.gets++
	if f.gets == 1 {
		return f.old, true, nil
	}
	return f.fresh, true, nil
}

// TestCanReadActivityEvent_GrantRunsBeforeTheFence asserts a member of only
// the new Tenant object reads no event of the old object when the informer
// moves from the old object to the new one during the check. The grant
// decision reads the informer first, so the fence that follows is the fence
// of the same object or a newer one.
func TestCanReadActivityEvent_GrantRunsBeforeTheFence(t *testing.T) {
	oldCreated := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	newCreated := oldCreated.Add(time.Hour)
	events := map[string]activity.Event{
		"folder event": {Timestamp: oldCreated.Add(30 * time.Minute), Cluster: "core", Namespace: "cells", Controller: "cell-1",
			Type: "tenant.placement_moved", Tenant: "payments", ItemPath: "payments"},
		"job event": {Timestamp: oldCreated.Add(30 * time.Minute), Cluster: "core", Namespace: "cells", Controller: "cell-1",
			Type: "build.failed", Tenant: "payments", ItemPath: "payments/app"},
	}
	for name, e := range events {
		t.Run(name, func(t *testing.T) {
			idx := &flippingTenantIndexer{
				Indexer: cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}),
				old: &v1alpha1.Tenant{
					ObjectMeta: metav1.ObjectMeta{Name: "payments", CreationTimestamp: metav1.NewTime(oldCreated)},
					Spec:       v1alpha1.TenantSpec{RoleRef: "pipelines-reader", Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "old-member"}}},
				},
				fresh: &v1alpha1.Tenant{
					ObjectMeta: metav1.ObjectMeta{Name: "payments", CreationTimestamp: metav1.NewTime(newCreated)},
					Spec:       v1alpha1.TenantSpec{RoleRef: "pipelines-reader", Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "reader"}}},
				},
			}
			a := NewAuthorizer(testResolverWithTenantIndexer(tenantActivityRoles(), idx), false)
			if a.CanReadActivityEvent(&auth.Claims{Subject: "reader"}, e, "core") {
				t.Fatal("a member of only the new Tenant object reads an event of the old object")
			}
		})
	}
}

// testResolverWithTenantIndexer is testResolverWithTenants with no binding
// and a Tenant indexer the test supplies.
func testResolverWithTenantIndexer(roles []*v1alpha1.VarroaRole, tenantIdx cache.Indexer) *rbac.Resolver {
	roleIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, r := range roles {
		_ = roleIdx.Add(r)
	}
	empty := func(indexers cache.Indexers) *fakeInformer {
		return &fakeInformer{indexer: cache.NewIndexer(cache.MetaNamespaceKeyFunc, indexers)}
	}
	return rbac.NewResolver(&fakeInformer{indexer: roleIdx},
		empty(cache.Indexers{rbac.BySubjectIndex: rbac.SubjectIndexFunc}),
		empty(cache.Indexers{}),
		empty(cache.Indexers{rbac.JenkinsBySubjectIndex: rbac.JenkinsSubjectIndexFunc}),
		empty(cache.Indexers{}),
		&fakeInformer{indexer: tenantIdx}, false, []string{"sub", "preferred_username"})
}
