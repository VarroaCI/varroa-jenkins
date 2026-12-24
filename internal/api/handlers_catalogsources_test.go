package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/rbac"
)

// scopedDeveloperAuthorizer builds an Authorizer for a caller whose
// varroa:developer VarroaRoleBinding is scoped to namespace "team-a" only,
// granting catalogsources read/create/update/delete plus catalogitems read.
func scopedDeveloperAuthorizer() *Authorizer {
	roles := []*v1alpha1.VarroaRole{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "developer"},
			Spec: v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{
				{Resources: []string{"catalogsources"}, Verbs: []string{"read", "create", "update", "delete"}},
				{Resources: []string{"catalogitems"}, Verbs: []string{"read"}},
			}},
		},
	}
	bindings := []*v1alpha1.VarroaRoleBinding{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "ns-scoped-developer"},
			Spec: v1alpha1.VarroaRoleBindingSpec{
				Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "dev-user"}},
				RoleRef:  "developer",
				Scope:    &v1alpha1.VarroaRoleBindingScope{Namespaces: []string{"team-a"}},
			},
		},
	}
	return NewAuthorizer(rbac.NewTestResolverWithRoles(roles, bindings), false)
}

var scopedDevClaims = &auth.Claims{Subject: "dev-user"}

func newCatalogSourcesTestServer() (*Server, *scopeTestConfigBrood) {
	brood := &scopeTestConfigBrood{}
	srv := NewServer(&Dependencies{
		Authorizer:  scopedDeveloperAuthorizer(),
		ConfigBrood: brood,
		Brood:       newStoreBrood(nil),
		Logger:      slog.Default(),
	})
	return srv, brood
}

func TestDispatchCatalogSources_ScopedDeveloper_CreateOwnNamespace(t *testing.T) {
	srv, brood := newCatalogSourcesTestServer()
	body, _ := json.Marshal(map[string]interface{}{"metadata": map[string]string{"name": "src"}})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/clusters/core/catalogsources?namespace=team-a", strings.NewReader(string(body)))
	srv.dispatchCatalogSources(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", nil)

	if w.Code != http.StatusCreated {
		t.Errorf("create own-ns: expected 201, got %d: %s", w.Code, w.Body.String())
	}
	if !brood.createCatalogSourceCalled {
		t.Error("ConfigBrood.CreateCatalogSource was not called")
	}
}

func TestDispatchCatalogSources_ScopedDeveloper_CreateOtherNamespace(t *testing.T) {
	srv, brood := newCatalogSourcesTestServer()
	body, _ := json.Marshal(map[string]interface{}{"metadata": map[string]string{"name": "src"}})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/clusters/core/catalogsources?namespace=team-b", strings.NewReader(string(body)))
	srv.dispatchCatalogSources(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", nil)

	if w.Code != http.StatusForbidden {
		t.Errorf("create other-ns: expected 403, got %d: %s", w.Code, w.Body.String())
	}
	if brood.createCatalogSourceCalled {
		t.Error("ConfigBrood.CreateCatalogSource must not be called when authz denies")
	}
}

func TestDispatchCatalogSources_ScopedDeveloper_PutOwnNamespace(t *testing.T) {
	srv, brood := newCatalogSourcesTestServer()
	body, _ := json.Marshal(map[string]interface{}{"metadata": map[string]string{"name": "src"}})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/clusters/core/catalogsources/team-a/src", strings.NewReader(string(body)))
	srv.dispatchCatalogSources(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", []string{"team-a", "src"})

	if w.Code != http.StatusOK {
		t.Errorf("put own-ns: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if !brood.updateCatalogSourceCalled {
		t.Error("ConfigBrood.UpdateCatalogSource was not called")
	}
}

func TestDispatchCatalogSources_ScopedDeveloper_PutOtherNamespace(t *testing.T) {
	srv, brood := newCatalogSourcesTestServer()
	body, _ := json.Marshal(map[string]interface{}{"metadata": map[string]string{"name": "src"}})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/clusters/core/catalogsources/team-b/src", strings.NewReader(string(body)))
	srv.dispatchCatalogSources(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", []string{"team-b", "src"})

	if w.Code != http.StatusForbidden {
		t.Errorf("put other-ns: expected 403, got %d: %s", w.Code, w.Body.String())
	}
	if brood.updateCatalogSourceCalled {
		t.Error("ConfigBrood.UpdateCatalogSource must not be called when authz denies")
	}
}

func TestDispatchCatalogSources_ScopedDeveloper_DeleteOwnNamespace(t *testing.T) {
	srv, brood := newCatalogSourcesTestServer()

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/clusters/core/catalogsources/team-a/src", nil)
	srv.dispatchCatalogSources(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", []string{"team-a", "src"})

	if w.Code != http.StatusNoContent {
		t.Errorf("delete own-ns: expected 204, got %d: %s", w.Code, w.Body.String())
	}
	if !brood.deleteCatalogSourceCalled {
		t.Error("ConfigBrood.DeleteCatalogSource was not called")
	}
}

func TestDispatchCatalogSources_ScopedDeveloper_DeleteOtherNamespace(t *testing.T) {
	srv, brood := newCatalogSourcesTestServer()

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/clusters/core/catalogsources/team-b/src", nil)
	srv.dispatchCatalogSources(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", []string{"team-b", "src"})

	if w.Code != http.StatusForbidden {
		t.Errorf("delete other-ns: expected 403, got %d: %s", w.Code, w.Body.String())
	}
	if brood.deleteCatalogSourceCalled {
		t.Error("ConfigBrood.DeleteCatalogSource must not be called when authz denies")
	}
}

func TestDispatchCatalogSources_ScopedDeveloper_SyncOwnNamespace(t *testing.T) {
	srv, brood := newCatalogSourcesTestServer()

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/clusters/core/catalogsources/team-a/src/sync", nil)
	srv.dispatchCatalogSources(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", []string{"team-a", "src", "sync"})

	if w.Code != http.StatusAccepted {
		t.Errorf("sync own-ns: expected 202, got %d: %s", w.Code, w.Body.String())
	}
	if !brood.syncCatalogSourceCalled {
		t.Error("ConfigBrood.SyncCatalogSource was not called")
	}
}

func TestDispatchCatalogSources_SyncSendsNoTrigger(t *testing.T) {
	srv, brood := newCatalogSourcesTestServer()

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/clusters/core/catalogsources/team-a/src/sync", nil)
	srv.dispatchCatalogSources(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", []string{"team-a", "src", "sync"})

	if w.Code != http.StatusAccepted {
		t.Fatalf("sync: expected 202, got %d: %s", w.Code, w.Body.String())
	}
	if brood.syncRequest.Trigger != "" {
		t.Errorf("trigger = %q, want empty for a user request", brood.syncRequest.Trigger)
	}
	if brood.syncRequest.Namespace != "team-a" || brood.syncRequest.Name != "src" {
		t.Errorf("request = %+v, want team-a/src", brood.syncRequest)
	}
}

func TestDispatchCatalogSources_ScopedDeveloper_SyncOtherNamespace(t *testing.T) {
	srv, brood := newCatalogSourcesTestServer()

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/clusters/core/catalogsources/team-b/src/sync", nil)
	srv.dispatchCatalogSources(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", []string{"team-b", "src", "sync"})

	if w.Code != http.StatusForbidden {
		t.Errorf("sync other-ns: expected 403, got %d: %s", w.Code, w.Body.String())
	}
	if brood.syncCatalogSourceCalled {
		t.Error("ConfigBrood.SyncCatalogSource must not be called when authz denies")
	}
}

// TestDispatchCatalogSources_ScopedDeveloper_GetOtherNamespaceForbidden pins
// down that a single-item GET outside the caller's readable namespaces answers
// 403 before the store is read.
func reservedSourceBody(t *testing.T) string {
	t.Helper()
	body, err := json.Marshal(map[string]interface{}{"metadata": map[string]string{"name": v1alpha1.UpdateCenterCatalogSourceName}})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestDispatchCatalogSources_ReservedName_CreateRefused(t *testing.T) {
	srv, brood := newCatalogSourcesTestServer()

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/clusters/core/catalogsources?namespace=team-a", strings.NewReader(reservedSourceBody(t)))
	srv.dispatchCatalogSources(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", nil)

	if w.Code != http.StatusConflict {
		t.Errorf("create reserved (query ns): expected 409, got %d: %s", w.Code, w.Body.String())
	}
	if brood.createCatalogSourceCalled {
		t.Error("ConfigBrood.CreateCatalogSource must not be called for the reserved name")
	}
}

func TestDispatchCatalogSources_ReservedName_CreatePathNamespaceRefused(t *testing.T) {
	srv, brood := newCatalogSourcesTestServer()

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/clusters/core/catalogsources/team-a", strings.NewReader(reservedSourceBody(t)))
	srv.dispatchCatalogSources(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", []string{"team-a"})

	if w.Code != http.StatusConflict {
		t.Errorf("create reserved (path ns): expected 409, got %d: %s", w.Code, w.Body.String())
	}
	if brood.createCatalogSourceCalled {
		t.Error("ConfigBrood.CreateCatalogSource must not be called for the reserved name")
	}
}

func TestDispatchCatalogSources_ReservedName_PutRefused(t *testing.T) {
	srv, brood := newCatalogSourcesTestServer()

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/clusters/core/catalogsources/team-a/"+v1alpha1.UpdateCenterCatalogSourceName, strings.NewReader(reservedSourceBody(t)))
	srv.dispatchCatalogSources(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", []string{"team-a", v1alpha1.UpdateCenterCatalogSourceName})

	if w.Code != http.StatusConflict {
		t.Errorf("put reserved: expected 409, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "reconciled by the operator") {
		t.Errorf("put reserved: body should name the operator owner, got %s", w.Body.String())
	}
	if brood.updateCatalogSourceCalled {
		t.Error("ConfigBrood.UpdateCatalogSource must not be called for the reserved name")
	}
}

func TestDispatchCatalogSources_ReservedName_DeleteRefused(t *testing.T) {
	srv, brood := newCatalogSourcesTestServer()

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/clusters/core/catalogsources/team-a/"+v1alpha1.UpdateCenterCatalogSourceName, nil)
	srv.dispatchCatalogSources(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", []string{"team-a", v1alpha1.UpdateCenterCatalogSourceName})

	if w.Code != http.StatusConflict {
		t.Errorf("delete reserved: expected 409, got %d: %s", w.Code, w.Body.String())
	}
	if brood.deleteCatalogSourceCalled {
		t.Error("ConfigBrood.DeleteCatalogSource must not be called for the reserved name")
	}
}

func TestDispatchCatalogSources_ReservedName_SyncAllowed(t *testing.T) {
	srv, _ := newCatalogSourcesTestServer()

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/clusters/core/catalogsources/team-a/"+v1alpha1.UpdateCenterCatalogSourceName+"/sync", nil)
	srv.dispatchCatalogSources(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", []string{"team-a", v1alpha1.UpdateCenterCatalogSourceName, "sync"})

	if w.Code != http.StatusAccepted {
		t.Errorf("sync reserved: expected 202, got %d: %s", w.Code, w.Body.String())
	}
}

func TestDispatchCatalogSources_ReservedName_UnauthorizedStill403(t *testing.T) {
	srv, brood := newCatalogSourcesTestServer()

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/clusters/core/catalogsources/team-b/"+v1alpha1.UpdateCenterCatalogSourceName, strings.NewReader(reservedSourceBody(t)))
	srv.dispatchCatalogSources(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", []string{"team-b", v1alpha1.UpdateCenterCatalogSourceName})

	if w.Code != http.StatusForbidden {
		t.Errorf("put reserved in other ns: expected 403 (authz before guard), got %d: %s", w.Code, w.Body.String())
	}
	if brood.updateCatalogSourceCalled {
		t.Error("ConfigBrood.UpdateCatalogSource must not be called when authz denies")
	}
}

func TestDispatchCatalogSources_ScopedDeveloper_GetOtherNamespaceForbidden(t *testing.T) {
	srv, _ := newCatalogSourcesTestServer()

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/clusters/core/catalogsources/team-b/src", nil)
	srv.dispatchCatalogSources(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", []string{"team-b", "src"})

	if w.Code != http.StatusForbidden {
		t.Errorf("get other-ns: expected 403, got %d: %s", w.Code, w.Body.String())
	}
}

func TestDispatchCatalogSources_ScopedDeveloper_GetOperatorNamespaceAllowed(t *testing.T) {
	srv := NewServer(&Dependencies{
		Authorizer:        scopedDeveloperAuthorizer(),
		ConfigBrood:       &scopeTestConfigBrood{},
		Brood:             newStoreBrood(nil),
		OperatorNamespace: "varroa-system",
		Logger:            slog.Default(),
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/clusters/core/catalogsources/varroa-system/platform", nil)
	srv.dispatchCatalogSources(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", []string{"varroa-system", "platform"})

	if w.Code != http.StatusOK {
		t.Errorf("get operator-ns: expected 200, got %d: %s", w.Code, w.Body.String())
	}
}

func TestDispatchCatalogSources_ScopedDeveloper_ListFiltersNamespaces(t *testing.T) {
	brood := &scopeTestConfigBrood{
		sources: []json.RawMessage{
			scopeTestBundleRaw("team-a", "a"),
			scopeTestBundleRaw("team-b", "b"),
			scopeTestBundleRaw("varroa-system", "platform"),
		},
	}
	srv := NewServer(&Dependencies{
		Authorizer:        scopedDeveloperAuthorizer(),
		ConfigBrood:       brood,
		Brood:             newStoreBrood(nil),
		OperatorNamespace: "varroa-system",
		Logger:            slog.Default(),
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/clusters/core/catalogsources", nil)
	srv.dispatchCatalogSources(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", nil)

	if w.Code != http.StatusOK {
		t.Fatalf("list: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	got := scopedBundleListNamespaces(t, w.Body.Bytes())
	if len(got) != 2 || got[0] != "team-a" || got[1] != "varroa-system" {
		t.Errorf("list namespaces = %v, want [team-a varroa-system]", got)
	}
}

func TestDispatchCatalogItems_ScopedDeveloper_ListFiltersNamespaces(t *testing.T) {
	brood := &scopeTestConfigBrood{
		items: []json.RawMessage{
			scopeTestBundleRaw("team-a", "a"),
			scopeTestBundleRaw("team-b", "b"),
			scopeTestBundleRaw("varroa-system", "platform"),
		},
	}
	srv := NewServer(&Dependencies{
		Authorizer:        scopedDeveloperAuthorizer(),
		ConfigBrood:       brood,
		Brood:             newStoreBrood(nil),
		OperatorNamespace: "varroa-system",
		Logger:            slog.Default(),
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/clusters/core/catalogitems", nil)
	srv.dispatchCatalogItems(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", nil)

	if w.Code != http.StatusOK {
		t.Fatalf("list: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	got := scopedBundleListNamespaces(t, w.Body.Bytes())
	if len(got) != 2 || got[0] != "team-a" || got[1] != "varroa-system" {
		t.Errorf("list namespaces = %v, want [team-a varroa-system]", got)
	}
}

func TestDispatchCatalogItems_ScopedDeveloper_GetOtherNamespaceForbidden(t *testing.T) {
	srv, _ := newCatalogSourcesTestServer()

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/clusters/core/catalogitems/team-b/item", nil)
	srv.dispatchCatalogItems(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", []string{"team-b", "item"})

	if w.Code != http.StatusForbidden {
		t.Errorf("get other-ns: expected 403, got %d: %s", w.Code, w.Body.String())
	}
}

// webhookGet sends one GET of the webhook address of team-a/src.
func webhookGet(srv *Server, claims *auth.Claims, ns string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/clusters/core/catalogsources/"+ns+"/src/webhook", nil)
	srv.dispatchCatalogSources(w, req.WithContext(contextWithClaims(req.Context(), claims)), "core", []string{ns, "src", "webhook"})
	return w
}

func TestDispatchCatalogSources_Webhook_OwnNamespace(t *testing.T) {
	srv, brood := newCatalogSourcesTestServer()
	brood.webhook = bus.CatalogWebhookResponse{Enabled: true, Ready: true, Token: "tok", SecretName: "src-catalog-webhook"}

	w := webhookGet(srv, scopedDevClaims, "team-a")

	if w.Code != http.StatusOK {
		t.Fatalf("webhook own-ns: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	var out CatalogSourceWebhook
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if want := v1alpha1.CatalogWebhookPath("tok", "core", "team-a", "src"); out.Path != want {
		t.Errorf("path = %q, want %q", out.Path, want)
	}
	if out.URL != "" {
		t.Errorf("url = %q, want none without a dashboard origin", out.URL)
	}
}

func TestDispatchCatalogSources_Webhook_DashboardURL(t *testing.T) {
	brood := &scopeTestConfigBrood{webhook: bus.CatalogWebhookResponse{Enabled: true, Ready: true, Token: "tok"}}
	srv := NewServer(&Dependencies{
		Authorizer:   scopedDeveloperAuthorizer(),
		ConfigBrood:  brood,
		Brood:        newStoreBrood(nil),
		Logger:       slog.Default(),
		DashboardURL: "https://varroa.example.com/",
	})

	w := webhookGet(srv, scopedDevClaims, "team-a")

	var out CatalogSourceWebhook
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	want := "https://varroa.example.com" + v1alpha1.CatalogWebhookPath("tok", "core", "team-a", "src")
	if out.URL != want {
		t.Errorf("url = %q, want %q", out.URL, want)
	}
}

func TestDispatchCatalogSources_Webhook_OtherNamespaceForbidden(t *testing.T) {
	srv, brood := newCatalogSourcesTestServer()

	w := webhookGet(srv, scopedDevClaims, "team-b")

	if w.Code != http.StatusForbidden {
		t.Errorf("webhook other-ns: expected 403, got %d", w.Code)
	}
	if brood.webhookCalls != 0 {
		t.Errorf("ConfigBrood.CatalogWebhook was called %d times, want 0", brood.webhookCalls)
	}
}

func TestDispatchCatalogSources_Webhook_ReaderForbidden(t *testing.T) {
	roles := []*v1alpha1.VarroaRole{{
		ObjectMeta: metav1.ObjectMeta{Name: "reader"},
		Spec: v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{
			{Resources: []string{"catalogsources"}, Verbs: []string{"read"}},
		}},
	}}
	bindings := []*v1alpha1.VarroaRoleBinding{{
		ObjectMeta: metav1.ObjectMeta{Name: "ns-reader"},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "dev-user"}},
			RoleRef:  "reader",
			Scope:    &v1alpha1.VarroaRoleBindingScope{Namespaces: []string{"team-a"}},
		},
	}}
	brood := &scopeTestConfigBrood{webhook: bus.CatalogWebhookResponse{Enabled: true, Ready: true, Token: "tok"}}
	srv := NewServer(&Dependencies{
		Authorizer:  NewAuthorizer(rbac.NewTestResolverWithRoles(roles, bindings), false),
		ConfigBrood: brood,
		Brood:       newStoreBrood(nil),
		Logger:      slog.Default(),
	})

	w := webhookGet(srv, scopedDevClaims, "team-a")

	if w.Code != http.StatusForbidden {
		t.Errorf("webhook reader: expected 403, got %d", w.Code)
	}
	if brood.webhookCalls != 0 {
		t.Errorf("ConfigBrood.CatalogWebhook was called %d times, want 0", brood.webhookCalls)
	}
}

func TestDispatchCatalogSources_Webhook_NotReady(t *testing.T) {
	srv, brood := newCatalogSourcesTestServer()
	brood.webhook = bus.CatalogWebhookResponse{Enabled: true, Ready: false, SecretName: "src-catalog-webhook"}

	w := webhookGet(srv, scopedDevClaims, "team-a")

	if w.Code != http.StatusOK {
		t.Fatalf("webhook not ready: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var out CatalogSourceWebhook
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Ready || out.Path != "" {
		t.Errorf("ready=%t path=%q, want not ready and no path", out.Ready, out.Path)
	}
	if out.SecretName != "src-catalog-webhook" {
		t.Errorf("secretName = %q, want the Secret name", out.SecretName)
	}
}

func TestDispatchCatalogSources_Webhook_PostRefused(t *testing.T) {
	srv, _ := newCatalogSourcesTestServer()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/clusters/core/catalogsources/team-a/src/webhook", nil)
	srv.dispatchCatalogSources(w, req.WithContext(contextWithClaims(req.Context(), scopedDevClaims)), "core", []string{"team-a", "src", "webhook"})

	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("webhook POST: expected 405, got %d", w.Code)
	}
}
