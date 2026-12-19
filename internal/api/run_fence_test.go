package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// fencedTenantAuthorizer answers an Authorizer over the Tenant payments,
// created at created. A zero created means that no Tenant object of that
// name exists, as after a delete with no new object.
//
// The users member and auditor are members of the Tenant (role dev: read and
// write). The user scoped holds dev through a binding scoped to payments.
// The user admin holds dev through a binding with no scope. The user auditor
// also holds the role reader through a binding with no scope.
func fencedTenantAuthorizer(created time.Time) *Authorizer {
	var tenants []*v1alpha1.Tenant
	if !created.IsZero() {
		tenants = append(tenants, &v1alpha1.Tenant{
			ObjectMeta: metav1.ObjectMeta{Name: "payments", CreationTimestamp: metav1.NewTime(created)},
			Spec: v1alpha1.TenantSpec{RoleRef: "dev", Subjects: []v1alpha1.SubjectRef{
				{Kind: "User", Name: "member"}, {Kind: "User", Name: "auditor"},
			}},
		})
	}
	binding := func(name, subject, role string, scope *v1alpha1.VarroaRoleBindingScope) *v1alpha1.VarroaRoleBinding {
		return &v1alpha1.VarroaRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1alpha1.VarroaRoleBindingSpec{
				Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: subject}},
				RoleRef:  role,
				Scope:    scope,
			},
		}
	}
	bindings := []*v1alpha1.VarroaRoleBinding{
		binding("scoped", "scoped", "dev", &v1alpha1.VarroaRoleBindingScope{Tenants: []v1alpha1.TenantScope{{Name: "payments"}}}),
		binding("admin", "admin", "dev", nil),
		binding("auditor", "auditor", "reader", nil),
	}
	return NewAuthorizer(testResolverWithTenants(pipelinesRoles(), bindings, tenants), false)
}

// fenceCreated is the creation time of the present Tenant object payments in
// the authorizer tests of this file.
var fenceCreated = time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

// TestCanReadRun_FencesRunsOfAnEarlierTenantObject asserts that a grant from
// the Tenant membership or from a tenant-scoped binding reads no run created
// before the end of the creation second of the present Tenant object, and that
// a grant with no scope reads every run. A run with no created_at counts as
// older than the fence.
func TestCanReadRun_FencesRunsOfAnEarlierTenantObject(t *testing.T) {
	a := fencedTenantAuthorizer(fenceCreated)
	runs := map[string]time.Time{
		"old":    fenceCreated.Add(-time.Hour),
		"inside": fenceCreated.Add(100 * time.Millisecond),
		"fresh":  fenceCreated.Add(time.Second),
		"zero":   {},
	}
	want := map[string]map[string]bool{
		"member":  {"old": false, "inside": false, "fresh": true, "zero": false},
		"scoped":  {"old": false, "inside": false, "fresh": true, "zero": false},
		"admin":   {"old": true, "inside": true, "fresh": true, "zero": true},
		"auditor": {"old": true, "inside": true, "fresh": true, "zero": true},
	}
	for subject, rows := range want {
		claims := &auth.Claims{Subject: subject}
		for name, createdAt := range runs {
			row := RunTenantRow{Tenant: "payments", JobPath: "payments/app", CreatedAt: createdAt}
			if got := a.CanReadRun(claims, row); got != rows[name] {
				t.Errorf("%s reads the %s run = %v, want %v", subject, name, got, rows[name])
			}
		}
	}
}

// TestCanReadRun_DeletedTenantKeepsItsBindings asserts that with no Tenant
// object of the name, no fence applies: a tenant-scoped binding still reads
// the runs of the deleted Tenant, and the deleted membership reads nothing.
func TestCanReadRun_DeletedTenantKeepsItsBindings(t *testing.T) {
	a := fencedTenantAuthorizer(time.Time{})
	row := RunTenantRow{Tenant: "payments", JobPath: "payments/app", CreatedAt: fenceCreated.Add(-time.Hour)}
	if !a.CanReadRun(&auth.Claims{Subject: "scoped"}, row) {
		t.Error("the tenant-scoped binding lost the runs of a deleted Tenant with no new object")
	}
	if a.CanReadRun(&auth.Claims{Subject: "member"}, row) {
		t.Error("a member of the deleted Tenant still reads its runs")
	}
}

// TestRunReadFence_AnswersTheFenceOfTheGrants asserts the lower bound that a
// run list passes to the record store, for each grant shape.
func TestRunReadFence_AnswersTheFenceOfTheGrants(t *testing.T) {
	fence := fenceCreated.Add(time.Second)
	a := fencedTenantAuthorizer(fenceCreated)
	for subject, want := range map[string]time.Time{
		"member":  fence,
		"scoped":  fence,
		"admin":   {},
		"auditor": {},
	} {
		if got := a.runReadFence(&auth.Claims{Subject: subject}, "payments"); !got.Equal(want) {
			t.Errorf("RunReadFence(%s) = %v, want %v", subject, got, want)
		}
	}
	if got := fencedTenantAuthorizer(time.Time{}).runReadFence(&auth.Claims{Subject: "scoped"}, "payments"); !got.IsZero() {
		t.Errorf("RunReadFence with no Tenant object = %v, want the zero time", got)
	}
	if got := a.runReadFence(&auth.Claims{Subject: "admin"}, "cells/cell-1"); !got.IsZero() {
		t.Errorf("RunReadFence of a synthetic tenant = %v, want the zero time", got)
	}
}

// TestRunWriteFenced_RefusesAWriteThroughAnOlderRun asserts the write fence.
// A grant with no scope exempts a write only when it holds pipelines write:
// the auditor holds read alone with no scope, so its member grant meets the
// fence. Absent claims are refused. The fence decides no grant: the tenant
// write check does that before it.
func TestRunWriteFenced_RefusesAWriteThroughAnOlderRun(t *testing.T) {
	a := fencedTenantAuthorizer(fenceCreated)
	old := RunTenantRow{Tenant: "payments", JobPath: "payments/app", CreatedAt: fenceCreated.Add(-time.Hour)}
	fresh := RunTenantRow{Tenant: "payments", JobPath: "payments/app", CreatedAt: fenceCreated.Add(time.Minute)}
	for _, tc := range []struct {
		subject string
		row     RunTenantRow
		want    bool
	}{
		{"member", old, true},
		{"member", fresh, false},
		{"scoped", old, true},
		{"admin", old, false},
		{"auditor", old, true},
		{"", fresh, true},
	} {
		var claims *auth.Claims
		if tc.subject != "" {
			claims = &auth.Claims{Subject: tc.subject}
		}
		if got := a.runWriteFenced(claims, tc.row); got != tc.want {
			t.Errorf("runWriteFenced(%s, created %v) = %v, want %v", tc.subject, tc.row.CreatedAt, got, tc.want)
		}
	}
}

// fencedTenantServer answers a Server over the placed Tenant payments on the
// cell varroa-cells/cell-a, whose present object was created at created, and
// a record store that holds one run of the job payments/app before that time
// (r-old) and one after it (r-new).
func fencedTenantServer(t *testing.T, created time.Time) *Server {
	t.Helper()
	client := newFakeResourceClient()
	client.controllers = map[string]*v1alpha1.Controller{
		"cell-a": {ObjectMeta: metav1.ObjectMeta{Name: "cell-a", Namespace: "varroa-cells"}},
	}
	reader := newFakeRecordReader()
	for _, run := range []recordstore.Run{
		{RunID: "r-old", CreatedAt: created.Add(-time.Hour), Cluster: "core", Namespace: "varroa-cells", Cell: "cell-a",
			Tenant: "payments", JobPath: "payments/app", Status: "COMPLETED"},
		{RunID: "r-new", CreatedAt: created.Add(30 * time.Second), Cluster: "core", Namespace: "varroa-cells", Cell: "cell-a",
			Tenant: "payments", JobPath: "payments/app", Status: "COMPLETED"},
	} {
		reader.addRun(run)
	}
	authz := fencedTenantAuthorizer(created)
	store := storeFromFake(client)
	seedTenant(t, store, placedTenantObject("payments", "core", "varroa-cells", "cell-a"))
	brood := newFakeBrood(client)
	srv := NewServer(&Dependencies{
		Store:             store,
		Client:            client,
		Brood:             brood,
		Authorizer:        authz,
		RecordStore:       reader,
		TenantResolver:    NewTenantTenantResolver(store, brood, authz),
		Logger:            slog.Default(),
		OperatorNamespace: "test-ns",
	})
	return srv
}

// fencedRequest serves one GET request as subject.
func fencedRequest(handler func(http.ResponseWriter, *http.Request), subject, path string, pathValues map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range pathValues {
		req.SetPathValue(k, v)
	}
	req = req.WithContext(auth.ContextWithClaims(context.Background(), &auth.Claims{Subject: subject}))
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

// TestRunPaths_HideTheRunsOfAnEarlierTenantObject asserts that a member of
// the present Tenant object payments reads no run of the object before it:
// the run record answers 404, the run list leaves the run out, and a write
// through the run answers 404. A reader with a grant of no scope still reads
// the old run.
func TestRunPaths_HideTheRunsOfAnEarlierTenantObject(t *testing.T) {
	created := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	srv := fencedTenantServer(t, created)

	if rec := fencedRequest(srv.handleGetRun, "member", "/runs/r-old", map[string]string{"run": "r-old"}); rec.Code != http.StatusNotFound {
		t.Errorf("member GET /runs/r-old = %d, want 404", rec.Code)
	}
	if rec := fencedRequest(srv.handleGetRun, "member", "/runs/r-new", map[string]string{"run": "r-new"}); rec.Code != http.StatusOK {
		t.Errorf("member GET /runs/r-new = %d, body %s, want 200", rec.Code, rec.Body.String())
	}
	if rec := fencedRequest(srv.handleGetRun, "admin", "/runs/r-old", map[string]string{"run": "r-old"}); rec.Code != http.StatusOK {
		t.Errorf("admin GET /runs/r-old = %d, body %s, want 200", rec.Code, rec.Body.String())
	}

	rec := fencedRequest(srv.handleListRuns, "member", "/pipelines/payments/jobs/app/runs",
		map[string]string{"tenant": "payments", "job": "app"})
	if rec.Code != http.StatusOK {
		t.Fatalf("member run list = %d, body %s, want 200", rec.Code, rec.Body.String())
	}
	var list runListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode run list: %v", err)
	}
	if len(list.Items) != 1 || list.Items[0].RunID != "r-new" {
		t.Errorf("member run list = %+v, want r-new alone", list.Items)
	}

	if _, serr := srv.CancelRun(context.Background(), &auth.Claims{Subject: "member"}, "r-old"); serr == nil || serr.Status != http.StatusNotFound {
		t.Errorf("member cancel of r-old = %+v, want 404", serr)
	}
}

// TestRunScopes_CarryTheRunFence asserts that the fleet reads pass the run
// fence of each tenant to the record store as RunScope.Since.
func TestRunScopes_CarryTheRunFence(t *testing.T) {
	created := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	srv := fencedTenantServer(t, created)
	tenants := []readableTenant{{Refs: []TenantRef{{Cluster: "core", Tenant: "payments", TenantName: "payments", Folder: "payments"}}}}

	scopes, _ := srv.runScopes(&auth.Claims{Subject: "member"}, tenants)
	if len(scopes) != 1 || !scopes[0].Since.Equal(created.Add(time.Second)) {
		t.Errorf("member scopes = %+v, want one scope with Since %v", scopes, created.Add(time.Second))
	}
	scopes, _ = srv.runScopes(&auth.Claims{Subject: "admin"}, tenants)
	if len(scopes) != 1 || !scopes[0].Since.IsZero() {
		t.Errorf("admin scopes = %+v, want one scope with no Since", scopes)
	}
}

// TestRunStreamFilter_DropsRunsOfAnEarlierTenantObject asserts that the run
// stream of a member drops a notification whose run id carries a time before
// the fence, and a notification with no run id.
func TestRunStreamFilter_DropsRunsOfAnEarlierTenantObject(t *testing.T) {
	created := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	srv := fencedTenantServer(t, created)
	refs := []TenantRef{{Cluster: "core", Tenant: "payments", TenantName: "payments", Folder: "payments"}}
	note := func(runID string) recordstore.RunNotification {
		return recordstore.RunNotification{Kind: "run", Cluster: "core", Tenant: "payments", JobPath: "payments/app", RunID: runID}
	}

	member := srv.runStreamTenants(&auth.Claims{Subject: "member"}, refs)
	if allowRunNotification(member, note(uuidv7At(created.Add(-time.Hour)))) {
		t.Error("the member stream passes a run of the earlier Tenant object")
	}
	if !allowRunNotification(member, note(uuidv7At(created.Add(time.Minute)))) {
		t.Error("the member stream drops a run of the present Tenant object")
	}
	if allowRunNotification(member, note("")) {
		t.Error("the member stream passes a notification with no run id")
	}
	if admin := srv.runStreamTenants(&auth.Claims{Subject: "admin"}, refs); !allowRunNotification(admin, note(uuidv7At(created.Add(-time.Hour)))) {
		t.Error("the admin stream drops a run of the earlier Tenant object")
	}
}

// TestRedactRunLink_HidesARunOfAnEarlierTenantObject asserts that a run link
// to a run of the earlier Tenant object keeps its tenant alone for a member.
func TestRedactRunLink_HidesARunOfAnEarlierTenantObject(t *testing.T) {
	created := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	srv := fencedTenantServer(t, created)
	claims := &auth.Claims{Subject: "member"}

	old := RunLink{Tenant: "payments", JobPath: "payments/app", RunID: uuidv7At(created.Add(-time.Hour)), BuildNumber: 4}
	if got := srv.redactRunLink(claims, old); got != (RunLink{Tenant: "payments"}) {
		t.Errorf("link to the old run = %+v, want the tenant alone", got)
	}
	fresh := RunLink{Tenant: "payments", JobPath: "payments/app", RunID: uuidv7At(created.Add(time.Minute)), BuildNumber: 5}
	if got := srv.redactRunLink(claims, fresh); got != fresh {
		t.Errorf("link to the fresh run = %+v, want it unchanged", got)
	}
}
