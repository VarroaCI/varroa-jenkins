package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// TestObjectActivityEvent_Shape pins the type and the message of every
// object event. The message holds the kind label and the name only.
func TestObjectActivityEvent_Shape(t *testing.T) {
	kinds := []ObjectKind{ObjectTenant, ObjectRunner, ObjectVersionProfile, ObjectProvisioningDefaults}
	changes := []AccessChange{AccessCreated, AccessUpdated, AccessDeleted}
	for _, k := range kinds {
		for _, c := range changes {
			e := ObjectActivityEvent(k, c, "n")
			if want := string(k) + "." + string(c); e.Type != want {
				t.Errorf("%s/%s: Type = %q, want %q", k, c, e.Type, want)
			}
			if objectKindLabel[k] == "" {
				t.Fatalf("%s: no label", k)
			}
			if want := objectKindLabel[k] + " n " + string(c); e.Message != want {
				t.Errorf("%s/%s: Message = %q, want %q", k, c, e.Message, want)
			}
			if e.Actor != "" || e.Source != "" || e.Cluster != "" || e.Controller != "" || e.Tenant != "" || e.ItemPath != "" {
				t.Errorf("%s/%s: builder set more than Type and Message: %+v", k, c, e)
			}
		}
	}
}

// assertObjectEvents checks that events are one event per change, in order,
// each built by ObjectActivityEvent, with the user source, the caller as
// actor, and cluster.
func assertObjectEvents(t *testing.T, events []activity.Event, kind ObjectKind, name, cluster string, changes ...AccessChange) {
	t.Helper()
	if len(events) != len(changes) {
		t.Fatalf("events = %d, want %d: %+v", len(events), len(changes), events)
	}
	wantActor := ActorFrom(publishClaims)
	for i, c := range changes {
		want := ObjectActivityEvent(kind, c, name)
		got := events[i]
		if got.Type != want.Type || got.Message != want.Message {
			t.Errorf("event %d = %q/%q, want %q/%q", i, got.Type, got.Message, want.Type, want.Message)
		}
		if got.Source != "user" || got.Actor != wantActor || got.Severity != "info" {
			t.Errorf("event %d Source/Actor/Severity = %q/%q/%q, want user/%q/info", i, got.Source, got.Actor, got.Severity, wantActor)
		}
		if got.Cluster != cluster {
			t.Errorf("event %d Cluster = %q, want %q", i, got.Cluster, cluster)
		}
		if got.Controller != "" || got.Tenant != "" || got.ItemPath != "" {
			t.Errorf("event %d is not a global event: %+v", i, got)
		}
	}
}

const tenantWriteBody = `{"name":"payments","members":["alice"],"namespaces":["payments"]}`

// TestRESTTenantWrites_PublishActivity pins that a tenant create, update,
// and delete each publish one global event with source user.
func TestRESTTenantWrites_PublishActivity(t *testing.T) {
	srv, sink := publishTestServer(t)

	w := httptest.NewRecorder()
	srv.HandleTenants(w, withClaims(httptest.NewRequest(http.MethodPost, "/tenants", strings.NewReader(tenantWriteBody))))
	if w.Code != http.StatusCreated {
		t.Fatalf("create: status %d: %s", w.Code, w.Body.String())
	}

	stored, err := crdstore.Get[v1alpha1.Tenant](context.Background(), srv.deps.Store, "payments", "")
	if err != nil {
		t.Fatalf("read created tenant: %v", err)
	}
	update := `{"name":"payments","metadata":{"resourceVersion":"` + stored.ResourceVersion + `"},"displayName":"Payments","members":["alice"],"namespaces":["payments"]}`
	w = httptest.NewRecorder()
	srv.HandleTenantDispatch(w, withClaims(httptest.NewRequest(http.MethodPut, "/tenants/payments", strings.NewReader(update))))
	if w.Code != http.StatusOK {
		t.Fatalf("update: status %d: %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	srv.HandleTenantDispatch(w, withClaims(httptest.NewRequest(http.MethodDelete, "/tenants/payments", nil)))
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete: status %d: %s", w.Code, w.Body.String())
	}

	assertObjectEvents(t, sink.events, ObjectTenant, "payments", "", AccessCreated, AccessUpdated, AccessDeleted)
}

// TestRESTTenantWrites_RefusedWriteNoActivity pins that a refused tenant
// write publishes no event.
func TestRESTTenantWrites_RefusedWriteNoActivity(t *testing.T) {
	cases := []struct {
		name   string
		seed   bool
		noAuth bool
		method string
		path   string
		body   string
		want   int
	}{
		{"create without namespaces", false, false, http.MethodPost, "/tenants", `{"name":"payments","members":["alice"]}`, http.StatusBadRequest},
		{"create of an existing name", true, false, http.MethodPost, "/tenants", tenantWriteBody, http.StatusConflict},
		{"update with a stale version", true, false, http.MethodPut, "/tenants/payments", `{"name":"payments","metadata":{"resourceVersion":"999"},"members":["alice"],"namespaces":["payments"]}`, http.StatusConflict},
		{"delete without an authorizer", true, true, http.MethodDelete, "/tenants/payments", "", http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, sink := publishTestServer(t)
			if tc.seed {
				crdstore.MustSeed(srv.deps.Store.(*crdstore.Fake), &v1alpha1.Tenant{
					ObjectMeta: metav1.ObjectMeta{Name: "payments"},
					Spec:       v1alpha1.TenantSpec{Members: []string{"alice"}, Namespaces: []string{"payments"}},
				})
			}
			if tc.noAuth {
				srv.deps.Authorizer = nil
			}
			w := httptest.NewRecorder()
			r := withClaims(httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
			if tc.method == http.MethodPost {
				srv.HandleTenants(w, r)
			} else {
				srv.HandleTenantDispatch(w, r)
			}
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.want, w.Body.String())
			}
			if len(sink.events) != 0 {
				t.Errorf("events = %+v, want none", sink.events)
			}
		})
	}
}

// TestRESTRunnerWrites_PublishActivity pins that a runner create, patch,
// and delete each publish one global event with source user. A patch with
// no spec key writes nothing and publishes nothing.
func TestRESTRunnerWrites_PublishActivity(t *testing.T) {
	srv, sink := publishTestServer(t)
	crdstore.MustSeed(srv.deps.Store.(*crdstore.Fake), &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec:       v1alpha1.TenantSpec{Members: []string{"alice"}, Namespaces: []string{"payments"}},
	})

	create := `{"name":"mac-1","spec":{"tenant":"payments","launcher":"inbound","remoteFS":"/var/j"}}`
	w := httptest.NewRecorder()
	srv.HandleRunners(w, withClaims(httptest.NewRequest(http.MethodPost, "/runners", strings.NewReader(create))))
	if w.Code != http.StatusCreated {
		t.Fatalf("create: status %d: %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	srv.HandleRunnerDispatch(w, withClaims(httptest.NewRequest(http.MethodPatch, "/runners/mac-1", strings.NewReader(`{}`))))
	if w.Code != http.StatusOK {
		t.Fatalf("empty patch: status %d: %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	srv.HandleRunnerDispatch(w, withClaims(httptest.NewRequest(http.MethodPatch, "/runners/mac-1", strings.NewReader(`{"spec":{"numExecutors":2}}`))))
	if w.Code != http.StatusOK {
		t.Fatalf("patch: status %d: %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	srv.HandleRunnerDispatch(w, withClaims(httptest.NewRequest(http.MethodDelete, "/runners/mac-1", nil)))
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete: status %d: %s", w.Code, w.Body.String())
	}

	assertObjectEvents(t, sink.events, ObjectRunner, "mac-1", "", AccessCreated, AccessUpdated, AccessDeleted)
}

// TestRESTRunnerWrites_RefusedWriteNoActivity pins that a refused runner
// write publishes no event.
func TestRESTRunnerWrites_RefusedWriteNoActivity(t *testing.T) {
	cases := []struct {
		name   string
		method string
		path   string
		body   string
		want   int
	}{
		{"create for a missing tenant", http.MethodPost, "/runners", `{"name":"mac-2","spec":{"tenant":"nope","launcher":"inbound","remoteFS":"/var/j"}}`, http.StatusBadRequest},
		{"create of an existing name", http.MethodPost, "/runners", `{"name":"mac-1","spec":{"tenant":"payments","launcher":"inbound","remoteFS":"/var/j"}}`, http.StatusConflict},
		{"patch of an immutable field", http.MethodPatch, "/runners/mac-1", `{"spec":{"launcher":"ssh"}}`, http.StatusBadRequest},
		{"patch of a missing name", http.MethodPatch, "/runners/nope", `{"spec":{"numExecutors":2}}`, http.StatusNotFound},
		{"delete of a missing name", http.MethodDelete, "/runners/nope", "", http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, sink := publishTestServer(t)
			store := srv.deps.Store.(*crdstore.Fake)
			crdstore.MustSeed(store, &v1alpha1.Tenant{
				ObjectMeta: metav1.ObjectMeta{Name: "payments"},
				Spec:       v1alpha1.TenantSpec{Members: []string{"alice"}, Namespaces: []string{"payments"}},
			})
			crdstore.MustSeed(store, &v1alpha1.Runner{
				ObjectMeta: metav1.ObjectMeta{Name: "mac-1"},
				Spec:       v1alpha1.RunnerSpec{Tenant: "payments", Launcher: "inbound", RemoteFS: "/var/j"},
			})
			w := httptest.NewRecorder()
			r := withClaims(httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
			if tc.method == http.MethodPost {
				srv.HandleRunners(w, r)
			} else {
				srv.HandleRunnerDispatch(w, r)
			}
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.want, w.Body.String())
			}
			if len(sink.events) != 0 {
				t.Errorf("events = %+v, want none", sink.events)
			}
		})
	}
}

// echoObjectConfigBrood answers each version profile and provisioning
// defaults write with the body it got, or with err when err is set.
type echoObjectConfigBrood struct {
	ConfigBrood
	err error
}

func (b echoObjectConfigBrood) CreateVersionProfile(_ context.Context, _, _ string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, b.err
}

// generatedNameVersionProfileBrood returns a version profile whose name the
// request did not carry, as a create with generateName does.
type generatedNameVersionProfileBrood struct {
	echoObjectConfigBrood
}

func (generatedNameVersionProfileBrood) CreateVersionProfile(_ context.Context, _, _ string, _ json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{"metadata":{"name":"generated-lts"}}`), nil
}

func (b echoObjectConfigBrood) UpdateVersionProfile(_ context.Context, _, _ string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, b.err
}

func (b echoObjectConfigBrood) DeleteVersionProfile(_ context.Context, _, _ string) error {
	return b.err
}

func (b echoObjectConfigBrood) UpdateProvisioningDefaults(_ context.Context, _, _ string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, b.err
}

// TestRESTVersionProfileWrites_PublishActivity pins that a version profile
// create, update, and delete each publish the event of the MCP tool, on the
// cluster of the route.
func TestRESTVersionProfileWrites_PublishActivity(t *testing.T) {
	srv, sink := publishTestServer(t)
	srv.deps.ConfigBrood = echoObjectConfigBrood{}

	w := httptest.NewRecorder()
	srv.dispatchVersionProfiles(w, withClaims(httptest.NewRequest(http.MethodPost, "/clusters/member-b/version-profiles",
		strings.NewReader(`{"metadata":{"name":"lts"},"spec":{"version":"2.500"}}`))), "member-b", nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: status %d: %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	srv.dispatchVersionProfiles(w, withClaims(httptest.NewRequest(http.MethodPut, "/clusters/member-b/version-profiles/lts",
		strings.NewReader(`{"metadata":{"resourceVersion":"3"},"spec":{"version":"2.501"}}`))), "member-b", []string{"lts"})
	if w.Code != http.StatusOK {
		t.Fatalf("update: status %d: %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	srv.dispatchVersionProfiles(w, withClaims(httptest.NewRequest(http.MethodDelete, "/clusters/member-b/version-profiles/lts", nil)), "member-b", []string{"lts"})
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete: status %d: %s", w.Code, w.Body.String())
	}

	assertObjectEvents(t, sink.events, ObjectVersionProfile, "lts", "member-b", AccessCreated, AccessUpdated, AccessDeleted)
}

// TestRESTVersionProfileCreate_NamesReturnedObject pins that a create whose
// request holds no name publishes the name of the object the brood returned.
func TestRESTVersionProfileCreate_NamesReturnedObject(t *testing.T) {
	srv, sink := publishTestServer(t)
	srv.deps.ConfigBrood = generatedNameVersionProfileBrood{}

	w := httptest.NewRecorder()
	srv.dispatchVersionProfiles(w, withClaims(httptest.NewRequest(http.MethodPost, "/clusters/member-b/version-profiles",
		strings.NewReader(`{"spec":{"version":"2.500"}}`))), "member-b", nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: status %d: %s", w.Code, w.Body.String())
	}
	if len(sink.events) != 1 {
		t.Fatalf("events = %d, want 1: %+v", len(sink.events), sink.events)
	}
	if got, want := sink.events[0].Message, "JenkinsVersionProfile generated-lts created"; got != want {
		t.Errorf("Message = %q, want %q", got, want)
	}
}

// TestRESTProvisioningDefaultsUpdate_PublishesActivity pins that a
// provisioning defaults update publishes the event of the MCP tool, and
// that a refused update publishes none.
func TestRESTProvisioningDefaultsUpdate_PublishesActivity(t *testing.T) {
	srv, sink := publishTestServer(t)
	srv.deps.ConfigBrood = echoObjectConfigBrood{}
	body := `{"metadata":{"resourceVersion":"7"},"spec":{"rootDomain":"example.com"}}`

	w := httptest.NewRecorder()
	srv.dispatchProvisioningDefaults(w, withClaims(httptest.NewRequest(http.MethodPut, "/clusters/member-b/provisioningdefaults/varroa-defaults",
		strings.NewReader(body))), "member-b", []string{"varroa-defaults"})
	if w.Code != http.StatusOK {
		t.Fatalf("update: status %d: %s", w.Code, w.Body.String())
	}
	assertObjectEvents(t, sink.events, ObjectProvisioningDefaults, "varroa-defaults", "member-b", AccessUpdated)

	srv, sink = publishTestServer(t)
	srv.deps.ConfigBrood = echoObjectConfigBrood{err: &BroodError{Code: bus.CodeConflict, Msg: "changed after it was read"}}
	w = httptest.NewRecorder()
	srv.dispatchProvisioningDefaults(w, withClaims(httptest.NewRequest(http.MethodPut, "/clusters/member-b/provisioningdefaults/varroa-defaults",
		strings.NewReader(body))), "member-b", []string{"varroa-defaults"})
	if w.Code != http.StatusConflict {
		t.Fatalf("conflict: status %d: %s", w.Code, w.Body.String())
	}
	if len(sink.events) != 0 {
		t.Errorf("events = %+v, want none", sink.events)
	}
}

// TestRESTVersionProfileWrites_RefusedWriteNoActivity pins that a refused
// version profile write publishes no event.
func TestRESTVersionProfileWrites_RefusedWriteNoActivity(t *testing.T) {
	conflict := &BroodError{Code: bus.CodeConflict, Msg: "changed after it was read"}
	cases := []struct {
		name     string
		method   string
		segments []string
		body     string
		err      error
		noAuth   bool
		want     int
	}{
		{"create of an existing name", http.MethodPost, nil, `{"metadata":{"name":"lts"}}`, &BroodError{Code: bus.CodeConflict, Msg: "exists"}, false, http.StatusConflict},
		{"update with a stale version", http.MethodPut, []string{"lts"}, `{"metadata":{"resourceVersion":"1"}}`, conflict, false, http.StatusConflict},
		{"delete without an authorizer", http.MethodDelete, []string{"lts"}, "", nil, true, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, sink := publishTestServer(t)
			srv.deps.ConfigBrood = echoObjectConfigBrood{err: tc.err}
			if tc.noAuth {
				srv.deps.Authorizer = nil
			}
			w := httptest.NewRecorder()
			srv.dispatchVersionProfiles(w, withClaims(httptest.NewRequest(tc.method, "/clusters/core/version-profiles", strings.NewReader(tc.body))), "core", tc.segments)
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.want, w.Body.String())
			}
			if len(sink.events) != 0 {
				t.Errorf("events = %+v, want none", sink.events)
			}
		})
	}
}
