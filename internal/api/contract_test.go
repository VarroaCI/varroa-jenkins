package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers/gorillamux"

	"github.com/varroaci/varroa-jenkins/api/openapi"
	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/apikey"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/signing"
)

// route represents one method×path template in the router manifest.
type route struct {
	Method string
	Path   string
}

// routeManifest is a hand-written mirror of router.go registrations plus the
// /healthz and /version stubs. Path templates use OpenAPI syntax.
// Update this when adding routes to router.go — the coverage gate catches drift.
var routeManifest = []route{
	// From router.go (paths handled via NewRouter, stripped of /api/v1 prefix)
	{Method: "GET", Path: "/api/v1/me"},
	{Method: "PUT", Path: "/api/v1/me/preferences"},
	{Method: "PUT", Path: "/api/v1/me/password"},
	{Method: "POST", Path: "/api/v1/logout"},
	// Assistant routes (api/openapi/paths/assistant.yaml).
	{Method: "POST", Path: "/api/v1/assistant/sessions"},
	{Method: "GET", Path: "/api/v1/assistant/sessions"},
	{Method: "GET", Path: "/api/v1/assistant/sessions/{id}"},
	{Method: "POST", Path: "/api/v1/assistant/sessions/{id}/messages"},
	{Method: "GET", Path: "/api/v1/assistant/sessions/{id}/events"},
	{Method: "POST", Path: "/api/v1/assistant/sessions/{id}/cancel"},
	{Method: "GET", Path: "/api/v1/assistant/approvals"},
	{Method: "POST", Path: "/api/v1/assistant/approvals/{id}/approve"},
	{Method: "POST", Path: "/api/v1/assistant/approvals/{id}/deny"},
	{Method: "GET", Path: "/api/v1/assistant/settings"},
	{Method: "PUT", Path: "/api/v1/assistant/settings"},
	{Method: "GET", Path: "/api/v1/assistant/providers"},
	{Method: "GET", Path: "/api/v1/me/assistant"},
	{Method: "PUT", Path: "/api/v1/me/assistant"},
	{Method: "PUT", Path: "/api/v1/me/assistant/key"},
	{Method: "DELETE", Path: "/api/v1/me/assistant/key"},
	// Auth OIDC endpoints (registered on top-level mux, not in router.go).
	{Method: "GET", Path: "/api/v1/auth/login"},
	{Method: "GET", Path: "/api/v1/callback"},
	// OAuth protocol routes (registered on the top-level mux by the OAuth
	// server, only while MCP OAuth is on).
	{Method: "GET", Path: "/api/v1/oauth/authorize"},
	{Method: "GET", Path: "/api/v1/oauth/authorize/{callback}"},
	{Method: "POST", Path: "/api/v1/oauth/token"},
	{Method: "POST", Path: "/api/v1/oauth/revoke"},
	{Method: "POST", Path: "/api/v1/oauth/register"},
	// OAuth consent request routes (router.go). Each answers 404 while the
	// OAuthAdmin dependency is nil.
	{Method: "GET", Path: "/api/v1/oauth/requests/{id}"},
	{Method: "POST", Path: "/api/v1/oauth/requests/{id}/approve"},
	{Method: "POST", Path: "/api/v1/oauth/requests/{id}/deny"},
	// OAuth grant and client routes (router.go and handleUsersDispatch).
	// Each answers 404 while the OAuthAdmin dependency is nil.
	{Method: "GET", Path: "/api/v1/me/oauth/grants"},
	{Method: "DELETE", Path: "/api/v1/me/oauth/grants/{id}"},
	{Method: "GET", Path: "/api/v1/users/{name}/oauth/grants"},
	{Method: "DELETE", Path: "/api/v1/users/{name}/oauth/grants/{id}"},
	{Method: "GET", Path: "/api/v1/oauth/clients"},
	{Method: "DELETE", Path: "/api/v1/oauth/clients/{key}"},
	{Method: "GET", Path: "/api/v1/me/apikeys"},
	{Method: "POST", Path: "/api/v1/me/apikeys"},
	{Method: "DELETE", Path: "/api/v1/me/apikeys/{prefix}"},
	{Method: "POST", Path: "/api/v1/me/apikeys/{prefix}/rotate"},
	{Method: "GET", Path: "/api/v1/auth-config"},
	{Method: "POST", Path: "/api/v1/login"},
	{Method: "GET", Path: "/api/v1/login"},
	{Method: "GET", Path: "/api/v1/auth/session"},
	{Method: "GET", Path: "/api/v1/users"},
	{Method: "POST", Path: "/api/v1/users"},
	{Method: "GET", Path: "/api/v1/identity-settings"},
	{Method: "GET", Path: "/api/v1/builtin-roles"},
	{Method: "GET", Path: "/api/v1/groups"},
	{Method: "POST", Path: "/api/v1/groups"},
	{Method: "GET", Path: "/api/v1/tenants"},
	{Method: "POST", Path: "/api/v1/tenants"},
	{Method: "GET", Path: "/api/v1/runners"},
	{Method: "POST", Path: "/api/v1/runners"},
	{Method: "GET", Path: "/api/v1/cellpools"},
	{Method: "GET", Path: "/api/v1/controllers"},
	{Method: "GET", Path: "/api/v1/clusters"},
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/controllers/{ns}"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/{name}"},
	{Method: "PATCH", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/{name}"},
	{Method: "DELETE", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/{name}"},
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/preflight"},
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/render"},
	{Method: "GET", Path: "/api/v1/roles"},
	{Method: "POST", Path: "/api/v1/roles"},
	{Method: "GET", Path: "/api/v1/rolebindings"},
	{Method: "POST", Path: "/api/v1/rolebindings"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/jenkinsroles"},
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/jenkinsroles"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/jenkinsrolebindings"},
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/jenkinsrolebindings"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/catalogsources"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/catalogitems"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/composedbundles"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/version-profiles"},
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/version-profiles"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/controller-classes"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/provisioning/config"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/namespaces/deployable"},
	{Method: "GET", Path: "/api/v1/activity"},
	{Method: "GET", Path: "/api/v1/search"},
	{Method: "GET", Path: "/api/v1/me/permissions"},
	{Method: "GET", Path: "/api/v1/features"},
	{Method: "GET", Path: "/api/v1/identity/.well-known/openid-configuration"},
	{Method: "GET", Path: "/api/v1/identity/jwks.json"},
	// Users sub-routes (dispatch-based)
	{Method: "PUT", Path: "/api/v1/users/{name}"},
	{Method: "DELETE", Path: "/api/v1/users/{name}"},
	{Method: "PUT", Path: "/api/v1/users/{name}/password"},
	{Method: "GET", Path: "/api/v1/users/{name}/apikeys"},
	{Method: "DELETE", Path: "/api/v1/users/{name}/apikeys/{prefix}"},
	// Groups sub-routes
	{Method: "PUT", Path: "/api/v1/groups/{name}"},
	{Method: "DELETE", Path: "/api/v1/groups/{name}"},
	// Tenants sub-routes
	{Method: "GET", Path: "/api/v1/tenants/{name}"},
	{Method: "PUT", Path: "/api/v1/tenants/{name}"},
	{Method: "DELETE", Path: "/api/v1/tenants/{name}"},
	{Method: "GET", Path: "/api/v1/runners/{name}"},
	{Method: "PATCH", Path: "/api/v1/runners/{name}"},
	{Method: "DELETE", Path: "/api/v1/runners/{name}"},
	{Method: "GET", Path: "/api/v1/cellpools/{name}"},
	{Method: "PATCH", Path: "/api/v1/cellpools/{name}"},
	// Controller sub-routes (cluster-scoped)
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/{name}/reconcile"},
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/{name}/hibernate"},
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/{name}/wake"},
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/{name}/approve"},
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/{name}/approve-deletion"},
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/{name}/break-glass"},
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/{name}/reprovision"},
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/{name}/restart"},
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/{name}/preview"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/{name}/yaml"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/{name}/logs"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/{name}/diff"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/{name}/plugins"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/{name}/jenkins-link"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/{name}/events"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/controllers/{ns}/{name}/mite/stream"},
	// RBAC sub-routes
	{Method: "GET", Path: "/api/v1/roles/{name}"},
	{Method: "PUT", Path: "/api/v1/roles/{name}"},
	{Method: "DELETE", Path: "/api/v1/roles/{name}"},
	{Method: "GET", Path: "/api/v1/rolebindings/{name}"},
	{Method: "PUT", Path: "/api/v1/rolebindings/{name}"},
	{Method: "DELETE", Path: "/api/v1/rolebindings/{name}"},
	// JenkinsRole/Binding sub-routes (cluster-scoped)
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/jenkinsroles/{name}"},
	{Method: "PUT", Path: "/api/v1/clusters/{cluster}/jenkinsroles/{name}"},
	{Method: "DELETE", Path: "/api/v1/clusters/{cluster}/jenkinsroles/{name}"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/jenkinsrolebindings/{name}"},
	{Method: "PUT", Path: "/api/v1/clusters/{cluster}/jenkinsrolebindings/{name}"},
	{Method: "DELETE", Path: "/api/v1/clusters/{cluster}/jenkinsrolebindings/{name}"},
	// Catalog sub-routes (cluster-scoped)
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/catalogsources/{ns}"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/catalogsources/{ns}/{name}"},
	{Method: "PUT", Path: "/api/v1/clusters/{cluster}/catalogsources/{ns}/{name}"},
	{Method: "DELETE", Path: "/api/v1/clusters/{cluster}/catalogsources/{ns}/{name}"},
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/catalogsources/{ns}/{name}/sync"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/catalogsources/{ns}/{name}/webhook"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/catalogitems/{ns}/{name}"},
	// Composed bundle sub-routes (cluster-scoped)
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/composedbundles/{ns}"},
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/composedbundles/validate"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/composedbundles/{ns}/{name}"},
	{Method: "PUT", Path: "/api/v1/clusters/{cluster}/composedbundles/{ns}/{name}"},
	{Method: "DELETE", Path: "/api/v1/clusters/{cluster}/composedbundles/{ns}/{name}"},
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/composedbundles/{ns}/{name}/pause"},
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/composedbundles/{ns}/{name}/resume"},
	{Method: "POST", Path: "/api/v1/clusters/{cluster}/composedbundles/{ns}/preview"},
	// Provisioning
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/provisioningdefaults/{name}"},
	{Method: "PUT", Path: "/api/v1/clusters/{cluster}/provisioningdefaults/{name}"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/version-profiles/{name}"},
	{Method: "PUT", Path: "/api/v1/clusters/{cluster}/version-profiles/{name}"},
	{Method: "DELETE", Path: "/api/v1/clusters/{cluster}/version-profiles/{name}"},
	{Method: "GET", Path: "/api/v1/clusters/{cluster}/controller-classes/{name}"},
	// Activity
	{Method: "GET", Path: "/api/v1/activity/stream"},
	// Streams
	{Method: "GET", Path: "/api/v1/stream/brood"},
	{Method: "POST", Path: "/api/v1/stream/ticket"},
	// Brood operations
	{Method: "POST", Path: "/api/v1/brood-operations"},
	{Method: "GET", Path: "/api/v1/brood-operations"},
	{Method: "POST", Path: "/api/v1/brood-operations/preview"},
	{Method: "GET", Path: "/api/v1/brood-operations/{ns}/{name}"},
	{Method: "DELETE", Path: "/api/v1/brood-operations/{ns}/{name}"},
	{Method: "POST", Path: "/api/v1/brood-operations/{ns}/{name}/suspend"},
	{Method: "GET", Path: "/api/v1/brood-operations/{ns}/{name}/stream"},
	// Brood schedules
	{Method: "POST", Path: "/api/v1/brood-schedules"},
	{Method: "GET", Path: "/api/v1/brood-schedules"},
	{Method: "GET", Path: "/api/v1/brood-schedules/{ns}/{name}"},
	{Method: "DELETE", Path: "/api/v1/brood-schedules/{ns}/{name}"},
	{Method: "POST", Path: "/api/v1/brood-schedules/{ns}/{name}/suspend"},
	// OpenAPI spec and docs
	{Method: "GET", Path: "/api/v1/openapi.json"},
	{Method: "GET", Path: "/api/v1/docs"},
	// Stubs outside /api/v1
	{Method: "GET", Path: "/healthz"},
	{Method: "GET", Path: "/version"},
	// MCP
	{Method: "GET", Path: "/api/v1/mcp"},
	{Method: "POST", Path: "/api/v1/mcp"},
	{Method: "DELETE", Path: "/api/v1/mcp"},
	// Update Center
	{Method: "GET", Path: "/api/v1/updatecenter"},
	{Method: "GET", Path: "/api/v1/updatecenter/plugins"},
	{Method: "POST", Path: "/api/v1/updatecenter/plugins"},
	// Fleet plugin inventory
	{Method: "GET", Path: "/api/v1/fleet/plugins"},
	{Method: "GET", Path: "/api/v1/fleet/plugins/{name}"},
	// Upgrade tracking
	{Method: "GET", Path: "/api/v1/version-candidates"},
	{Method: "GET", Path: "/api/v1/version-candidates/{name}"},
	{Method: "POST", Path: "/api/v1/version-candidates/{name}/promote"},
	// Pipelines
	{Method: "GET", Path: "/api/v1/pipelines"},
	{Method: "GET", Path: "/api/v1/pipelines/runs"},
	{Method: "GET", Path: "/api/v1/pipelines/overview"},
	{Method: "GET", Path: "/api/v1/pipelines/runs/stream"},
	{Method: "GET", Path: "/api/v1/pipelines/{tenant}"},
	{Method: "GET", Path: "/api/v1/pipelines/{tenant}/jobs/{job}"},
	{Method: "GET", Path: "/api/v1/pipelines/{tenant}/jobs/{job}/badge"},
	{Method: "GET", Path: "/api/v1/pipelines/{tenant}/jobs/{job}/branches"},
	{Method: "GET", Path: "/api/v1/pipelines/{tenant}/jobs/{job}/notes"},
	{Method: "GET", Path: "/api/v1/pipelines/{tenant}/jobs/{job}/runs"},
	{Method: "POST", Path: "/api/v1/pipelines/{tenant}/jobs/{job}/runs"},
	{Method: "POST", Path: "/api/v1/pipelines/{tenant}/jobs/{job}/scan"},
	{Method: "GET", Path: "/api/v1/pipelines/{tenant}/jobs/{job}/tests/{case}"},
	// Fleet locks (add-fleet-locks-view): the tenant read and the
	// fleet-wide read.
	{Method: "GET", Path: "/api/v1/pipelines/{tenant}/locks"},
	{Method: "GET", Path: "/api/v1/locks"},
	{Method: "GET", Path: "/api/v1/pipelines/{tenant}/secrets"},
	{Method: "POST", Path: "/api/v1/pipelines/{tenant}/markers/validate"},
	{Method: "POST", Path: "/api/v1/pipelines/{tenant}/lint"},
	{Method: "GET", Path: "/api/v1/pipelines/{tenant}/cell"},
	{Method: "POST", Path: "/api/v1/pipelines/{tenant}/propose"},
	{Method: "GET", Path: "/api/v1/pipelines/{tenant}/stream"},
	// Tenant agent routes (api/openapi/paths/tenantagents.yaml).
	{Method: "GET", Path: "/api/v1/pipelines/{tenant}/agent"},
	{Method: "GET", Path: "/api/v1/pipelines/{tenant}/agent/sessions"},
	{Method: "GET", Path: "/api/v1/pipelines/{tenant}/agent/capabilities"},
	{Method: "POST", Path: "/api/v1/pipelines/{tenant}/agent/run"},
	{Method: "GET", Path: "/api/v1/agents"},
	{Method: "PUT", Path: "/api/v1/agents/{namespace}/{name}/unattended"},
	// Agent task routes (api/openapi/paths/agenttasks.yaml).
	{Method: "GET", Path: "/api/v1/pipelines/{tenant}/tasks"},
	{Method: "GET", Path: "/api/v1/pipelines/{tenant}/tasks/{task}"},
	{Method: "GET", Path: "/api/v1/pipelines/{tenant}/tasks/{task}/runs"},
	{Method: "GET", Path: "/api/v1/agents/tasks"},
	{Method: "POST", Path: "/api/v1/pipelines/{tenant}/tasks"},
	{Method: "PUT", Path: "/api/v1/pipelines/{tenant}/tasks/{task}"},
	{Method: "DELETE", Path: "/api/v1/pipelines/{tenant}/tasks/{task}"},
	{Method: "PUT", Path: "/api/v1/agents/tasks/{namespace}/{name}/unattended"},
	{Method: "POST", Path: "/api/v1/pipelines/{tenant}/tasks/{task}/run"},
	{Method: "POST", Path: "/api/v1/pipelines/{tenant}/tasks/{task}/runs/{run}/cancel"},
	// Report routes of a run (api/openapi/paths/taskruns.yaml).
	{Method: "GET", Path: "/api/v1/task-runs/{run}/task"},
	{Method: "POST", Path: "/api/v1/task-runs/{run}/output"},
	{Method: "POST", Path: "/api/v1/task-runs/{run}/heartbeat"},
	{Method: "PUT", Path: "/api/v1/task-runs/{run}/result"},
	{Method: "PUT", Path: "/api/v1/task-runs/{run}/usage"},
	{Method: "PUT", Path: "/api/v1/task-runs/{run}/bundle"},
	{Method: "POST", Path: "/api/v1/task-runs/{run}/exit"},
	{Method: "GET", Path: "/api/v1/cells/usage"},
	{Method: "GET", Path: "/api/v1/cells/{namespace}/{name}/usage"},
	{Method: "GET", Path: "/api/v1/cells/{namespace}/{name}/grants"},
	{Method: "GET", Path: "/api/v1/runs/{run}"},
	{Method: "GET", Path: "/api/v1/runs/{run}/log"},
	{Method: "GET", Path: "/api/v1/runs/{run}/artifacts"},
	{Method: "GET", Path: "/api/v1/runs/{run}/artifacts/{path}"},
	{Method: "GET", Path: "/api/v1/runs/{run}/tests"},
	{Method: "GET", Path: "/api/v1/runs/{run}/changes"},
	{Method: "GET", Path: "/api/v1/runs/{run}/downstream"},
	{Method: "GET", Path: "/api/v1/runs/{run}/script"},
	{Method: "POST", Path: "/api/v1/runs/{run}/cancel"},
	{Method: "POST", Path: "/api/v1/runs/{run}/rerun"},
	{Method: "POST", Path: "/api/v1/runs/{run}/replay"},
	{Method: "POST", Path: "/api/v1/runs/{run}/dismiss"},
	{Method: "DELETE", Path: "/api/v1/runs/{run}/dismiss"},
	{Method: "POST", Path: "/api/v1/runs/{run}/notes/{note}/dismiss"},
	{Method: "DELETE", Path: "/api/v1/runs/{run}/notes/{note}/dismiss"},
	{Method: "GET", Path: "/api/v1/runs/{run}/restart"},
	{Method: "POST", Path: "/api/v1/runs/{run}/restart"},
	{Method: "GET", Path: "/api/v1/runs/{run}/notes"},
	{Method: "POST", Path: "/api/v1/runs/{run}/notes"},
	{Method: "POST", Path: "/api/v1/runs/{run}/inputs/{input}/proceed"},
	{Method: "POST", Path: "/api/v1/runs/{run}/inputs/{input}/abort"},
}

func init() {
	// newContractServer wires no OAuthAdmin, as a BFF with MCP OAuth off
	// does, so each consent request, grant, and client route answers 404.
	const id = "abcdefghijklmnopqrstuvwxyz"
	const grantID = "0123456789abcdef0123456789abcdef"
	registerContractCases(
		contractCase{
			Name:       "getOAuthRequest-oauthOff",
			Method:     "GET",
			Path:       "/api/v1/oauth/requests/" + id,
			Claims:     adminClaims,
			WantStatus: http.StatusNotFound,
		},
		contractCase{
			Name:       "approveOAuthRequest-oauthOff",
			Method:     "POST",
			Path:       "/api/v1/oauth/requests/" + id + "/approve",
			Body:       map[string]string{"nonce": "n", "scope": "mcp:read"},
			Claims:     adminClaims,
			WantStatus: http.StatusNotFound,
		},
		contractCase{
			Name:       "listMyOAuthGrants-oauthOff",
			Method:     "GET",
			Path:       "/api/v1/me/oauth/grants",
			Claims:     adminClaims,
			WantStatus: http.StatusNotFound,
		},
		contractCase{
			Name:       "revokeMyOAuthGrant-oauthOff",
			Method:     "DELETE",
			Path:       "/api/v1/me/oauth/grants/" + grantID,
			Claims:     adminClaims,
			WantStatus: http.StatusNotFound,
		},
		contractCase{
			Name:       "listUserOAuthGrants-oauthOff",
			Method:     "GET",
			Path:       "/api/v1/users/alice/oauth/grants",
			Claims:     adminClaims,
			WantStatus: http.StatusNotFound,
		},
		contractCase{
			Name:       "revokeUserOAuthGrant-oauthOff",
			Method:     "DELETE",
			Path:       "/api/v1/users/alice/oauth/grants/" + grantID,
			Claims:     adminClaims,
			WantStatus: http.StatusNotFound,
		},
		contractCase{
			Name:       "listOAuthClients-oauthOff",
			Method:     "GET",
			Path:       "/api/v1/oauth/clients",
			Claims:     adminClaims,
			WantStatus: http.StatusNotFound,
		},
		contractCase{
			Name:       "deleteOAuthClient-oauthOff",
			Method:     "DELETE",
			Path:       "/api/v1/oauth/clients/" + grantID,
			Claims:     adminClaims,
			WantStatus: http.StatusNotFound,
		},
		contractCase{
			Name:       "denyOAuthRequest-oauthOff",
			Method:     "POST",
			Path:       "/api/v1/oauth/requests/" + id + "/deny",
			Body:       map[string]string{"nonce": "n"},
			Claims:     adminClaims,
			WantStatus: http.StatusNotFound,
		},
	)
}

// contractCase represents one golden exchange to validate against the spec.
type contractCase struct {
	Name   string
	Method string
	Path   string
	Body   any
	// RawBody and ContentType carry a non-JSON request body (e.g. a
	// multipart/form-data upload). When RawBody is set, Body is ignored.
	RawBody            []byte
	ContentType        string
	Claims             *auth.Claims
	WantStatus         int
	SkipSpecValidation bool
}

var contractCases []contractCase

// registerContractCases appends golden cases. Designed as an extensibility
// seam (coordinator seam 1): C2/C3 call this from other _test.go files.
func registerContractCases(cs ...contractCase) {
	contractCases = append(contractCases, cs...)
}

// newContractServer builds a test server that mounts the production router
// wrapped in the auth middleware, plus /healthz and /version stubs.
// Returns the server + the loaded spec.
func newContractServer(t *testing.T) (*httptest.Server, *openapi3.T) {
	t.Helper()

	client := newFakeResourceClient()
	client.namespaces["test-ns"] = true

	// Seed a test controller for detail/update/delete ops. Every stored
	// object carries a creationTimestamp, so the fixtures carry one too:
	// the controllers list reports it as the required createdAt field.
	created := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	client.controllers = map[string]*v1alpha1.Controller{
		"test-ctrl": {
			ObjectMeta: metav1.ObjectMeta{Name: "test-ctrl", Namespace: "test-ns", CreationTimestamp: created},
			Spec:       v1alpha1.ControllerSpec{Endpoint: "https://test.example.com"},
			Status:     v1alpha1.ControllerStatus{Phase: "Connected"},
		},
		// A wedged controller so the list response's attention projection is
		// validated against the schema.
		"blocked-ctrl": {
			ObjectMeta: metav1.ObjectMeta{Name: "blocked-ctrl", Namespace: "test-ns", CreationTimestamp: created},
			Spec:       v1alpha1.ControllerSpec{Endpoint: "https://blocked.example.com"},
			Status: v1alpha1.ControllerStatus{
				Phase: v1alpha1.ControllerPhaseProvisioning,
				Conditions: []v1alpha1.ControllerCondition{{
					Type:    v1alpha1.ConditionReconcileBlocked,
					Status:  metav1.ConditionTrue,
					Reason:  "PluginConflict",
					Message: "plugin kubernetes requested at A conflicts with profile lock B",
				}},
			},
		},
		// A cell, so the cell grants read has a real cell to answer for.
		"test-cell": {
			ObjectMeta: metav1.ObjectMeta{Name: "test-cell", Namespace: "test-ns", CreationTimestamp: created},
			Spec:       v1alpha1.ControllerSpec{Cell: &v1alpha1.CellSpec{Enabled: true, MaxTenants: 10}},
			Status: v1alpha1.ControllerStatus{
				Phase: "Connected",
				Cell:  &v1alpha1.CellStatus{Tenants: []string{"payments"}},
			},
		},
	}
	// Initialize CRD maps for RBAC, catalog, composed bundles
	client.roles = map[string]*v1alpha1.VarroaRole{}
	client.roleBindings = map[string]*v1alpha1.VarroaRoleBinding{}
	client.jenkinsRoles = map[string]*v1alpha1.JenkinsRole{}
	client.jenkinsRoleBindings = map[string]*v1alpha1.JenkinsRoleBinding{}
	client.catalogSources = map[string]*v1alpha1.CatalogSource{}
	client.catalogItems = map[string]*v1alpha1.CatalogItem{}
	client.composedBundles = map[string]*v1alpha1.ComposedBundle{}
	// Seed one of each for detail/get operations
	client.roles["admin"] = &v1alpha1.VarroaRole{
		ObjectMeta: metav1.ObjectMeta{Name: "admin", ResourceVersion: contractAdminRoleVersion},
		Spec: v1alpha1.VarroaRoleSpec{
			APIRules: []v1alpha1.APIRule{{Resources: []string{"*"}, Verbs: []string{"*"}}},
		},
	}
	crdstore.MustSeed(client.crdStore, client.roles["admin"])
	client.roleBindings["admin-binding"] = &v1alpha1.VarroaRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "admin-binding", ResourceVersion: contractAdminBindingVersion},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "Group", Name: "admins"}},
			RoleRef:  "admin",
		},
		// The status exercises the federation schema on the read paths.
		Status: v1alpha1.VarroaRoleBindingStatus{
			ObservedGeneration: 1,
			Federation: []v1alpha1.BindingFederationStatus{
				{Cluster: "member-c", State: v1alpha1.BindingFederated, Reason: "Federated", Message: "JenkinsRoleBinding varroa-fed-admin-0123456789ab", LastTransitionTime: metav1.NewTime(time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC))},
				{Cluster: "edge", State: v1alpha1.BindingFailed, Reason: "HiveUnavailable", Message: "offline", LastTransitionTime: metav1.NewTime(time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC))},
			},
		},
	}
	crdstore.MustSeed(client.crdStore, client.roleBindings["admin-binding"])
	client.jenkinsRoles["global-admin"] = &v1alpha1.JenkinsRole{
		ObjectMeta: metav1.ObjectMeta{Name: "global-admin"},
		Spec:       v1alpha1.JenkinsRoleSpec{RoleType: "Global", Permissions: []string{"Overall.Administer"}},
	}
	crdstore.MustSeed(client.crdStore, client.jenkinsRoles["global-admin"])
	client.jenkinsRoleBindings["global-admin-binding"] = &v1alpha1.JenkinsRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "global-admin-binding"},
		Spec: v1alpha1.JenkinsRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "admin"}},
			RoleRef:  "global-admin",
		},
	}
	crdstore.MustSeed(client.crdStore, client.jenkinsRoleBindings["global-admin-binding"])
	client.catalogSources["test-src"] = &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "test-src", Namespace: "test-ns"},
		Spec: v1alpha1.CatalogSourceSpec{
			RepoURL: "https://example.com/repo",
			Path:    "catalog",
			Webhook: &v1alpha1.CatalogSourceWebhookSpec{Enabled: true},
		},
		Status: v1alpha1.CatalogSourceStatus{
			LastSyncTrigger:        v1alpha1.CatalogSyncTriggerPoll,
			LastHandledSyncRequest: "a",
			ObservedGeneration:     1,
		},
	}
	crdstore.MustSeed(client.crdStore, client.catalogSources["test-src"])
	client.catalogItems["test-item"] = &v1alpha1.CatalogItem{
		ObjectMeta: metav1.ObjectMeta{Name: "test-item", Namespace: "test-ns"},
		Spec: v1alpha1.CatalogItemSpec{
			SourceRef: "test-src",
			Type:      "plugin",
			Path:      "plugins/my-plugin.yaml",
		},
	}
	crdstore.MustSeed(client.crdStore, client.catalogItems["test-item"])
	client.composedBundles["test-bundle"] = &v1alpha1.ComposedBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "test-bundle", Namespace: "test-ns"},
		Spec: v1alpha1.ComposedBundleSpec{
			Inputs: []v1alpha1.ComposedInput{
				{ItemRef: &v1alpha1.ComposedItemRef{Name: "test-item", Namespace: "test-ns"}},
			},
		},
	}
	crdstore.MustSeed(client.crdStore, client.composedBundles["test-bundle"])
	crdstore.MustSeed(client.crdStore, &v1alpha1.Runner{
		ObjectMeta: metav1.ObjectMeta{Name: "test-runner"},
		Spec:       v1alpha1.RunnerSpec{Tenant: "test-tenant", Launcher: "inbound", RemoteFS: "/var/j"},
		Status:     v1alpha1.RunnerStatus{Token: "deadbeefdeadbeefdeadbeefdeadbeef"},
	})
	// The signed-in admin's User, so PUT /me/preferences has a row to update.
	crdstore.MustSeed(client.crdStore, &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "admin-user", Namespace: "test-ns"},
		Spec:       v1alpha1.UserSpec{Email: "admin@test.com"},
	})
	// A placed pipelines Tenant, so the landing-page list answers one row
	// for the response schema to check.
	// A plain Tenant at a known version, so the PUT contract cases can fence on it.
	crdstore.MustSeed(client.crdStore, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "contract-put-tenant", ResourceVersion: contractTenantVersion},
		Spec:       v1alpha1.TenantSpec{Members: []string{"user"}, Namespaces: []string{"ns"}},
	})
	crdstore.MustSeed(client.crdStore, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "contract-tenant"},
		Spec:       v1alpha1.TenantSpec{Namespaces: []string{"test-ns"}, Pipelines: &v1alpha1.TenantPipelinesSpec{Profile: "lts", AgentNamespace: "test-ns"}},
		Status: v1alpha1.TenantStatus{Placement: &v1alpha1.TenantPlacementStatus{
			Cluster: "core", Cell: "test-cell", CellNamespace: "test-ns", Generation: 1,
		}},
	})
	crdstore.MustSeed(client.crdStore, &v1alpha1.CellPool{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pool"},
		Spec: v1alpha1.CellPoolSpec{
			ProfileRef:        "lts-2-555",
			Warm:              1,
			MaxCells:          4,
			MaxTenantsPerCell: 10,
		},
		Status: v1alpha1.CellPoolStatus{
			WarmCells: 1,
			Conditions: []metav1.Condition{{
				Type:               v1alpha1.CellPoolConditionPoolReady,
				Status:             metav1.ConditionTrue,
				Reason:             v1alpha1.CellPoolReasonReady,
				LastTransitionTime: metav1.Now(),
			}},
		},
	})
	// The class carries a condition, so the class read responses check the
	// Condition schema.
	crdstore.MustSeed(client.crdStore, &v1alpha1.ControllerClass{
		ObjectMeta: metav1.ObjectMeta{Name: "contract-class", CreationTimestamp: created},
		Spec:       v1alpha1.ControllerClassSpec{IngressClassName: "nginx"},
		Status: v1alpha1.ControllerClassStatus{Conditions: []metav1.Condition{{
			Type:               "Ready",
			Status:             metav1.ConditionTrue,
			ObservedGeneration: 1,
			LastTransitionTime: created,
			Reason:             "Accepted",
			Message:            "The class is valid.",
		}}},
	})

	// Create a KeyVerifier for API key operations.
	// Only the admin caller has a User object, so an operator create answers 409.
	keyStore := newFakeKeyStore()
	keyStore.addUser(adminClaims.Subject)
	kv := apikey.NewVerifier(keyStore, "test-ns")

	// Create a TicketIssuer for stream/ticket.
	signer, err := signing.New()
	if err != nil {
		t.Fatalf("signing.New: %v", err)
	}
	ticketIssuer := auth.NewTicketIssuer(signer, "https://bff.test", 30*time.Second)
	ticketVerifier := auth.NewTicketVerifier(signer.PublicKey(), "https://bff.test")

	// Create a controller-runtime client for CRD operations (used by preview).
	crClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()

	identityEngine, _ := publishedEngine(t, "https://varroa.example.test/api/v1/identity")
	deps := &Dependencies{
		Client:            client,
		Store:             storeFromFake(client),
		CRClient:          crClient,
		Authorizer:        adminTestAuthorizer(),
		KeyVerifier:       kv,
		TicketIssuer:      ticketIssuer,
		OperatorNamespace: "test-ns",
		Logger:            slog.Default(),
		Brood:             newFakeBrood(client),
		BroodOps:          &stubBroodOps{},
		AgentTasks:        true,
		SecretsEngine:     true,
		SecretsEngines:    func() []*v1alpha1.SecretsEngine { return []*v1alpha1.SecretsEngine{identityEngine} },
		BroodSchedules:    &stubBroodSchedules{listResp: []bus.BroodScheduleResponse{{Namespace: "test-ns", Name: "test-sched"}}},
		ConfigBrood:       &stubConfigBrood{client: client},
		IdentityConfig: IdentityConfig{
			Mode:         "local",
			CookieDomain: "example.com",
			DefaultRead:  true,
		},
	}

	// Contract-test auth provider: accepts "valid-admin-token" → adminClaims.
	mockAuth := &stubProvider{
		mode:   auth.AuthModeLocal,
		cookie: "example.com",
	}
	// Override Verify to return adminClaims for our test token.
	mockAuth.verifyFn = func(token string) (*auth.Claims, error) {
		if token == "valid-admin-token" {
			return adminClaims, nil
		}
		if token == "valid-op-token" {
			return operatorClaims, nil
		}
		if token == "valid-local-token" {
			return localSessionClaims, nil
		}
		return nil, http.ErrAbortHandler
	}

	rootMux := http.NewServeMux()
	// Wrap the router in the auth middleware.
	apiHandler := auth.AuthMiddleware(mockAuth, kv, ticketVerifier, nil, nil, NewRouter(deps), slog.Default())
	rootMux.Handle("/api/v1/", apiHandler)

	// Stub /healthz — returns 200 text/plain.
	rootMux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	})

	// Stub /version — returns N7 JSON.
	rootMux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]string{"component": "bff", "version": "test"})
	})

	srv := httptest.NewServer(rootMux)

	// Load the embedded spec.
	loader := &openapi3.Loader{IsExternalRefsAllowed: false}
	doc, err := loader.LoadFromData(openapi.SpecJSON)
	if err != nil {
		t.Fatalf("load spec: %v", err)
	}

	return srv, doc
}

// stubConfigBrood implements ConfigBrood over the test client for contract tests.
type stubConfigBrood struct {
	client *fakeResourceClient
}

func (f *stubConfigBrood) ListComposedBundles(ctx context.Context, cluster, ns string) ([]json.RawMessage, error) {
	items, err := f.client.ListComposedBundleCRDs(ctx, ns)
	if err != nil {
		return nil, err
	}
	raw := make([]json.RawMessage, len(items))
	for i, cr := range items {
		r, _ := json.Marshal(cr)
		raw[i] = r
	}
	return raw, nil
}
func (f *stubConfigBrood) GetComposedBundle(ctx context.Context, cluster, ns, name string) (json.RawMessage, error) {
	cr, err := f.client.GetComposedBundleCRD(ctx, name, ns)
	if err != nil {
		return nil, err
	}
	return json.Marshal(cr)
}
func (f *stubConfigBrood) CreateComposedBundle(ctx context.Context, cluster, ns, name string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}
func (f *stubConfigBrood) UpdateComposedBundle(ctx context.Context, cluster, ns, name string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}
func (f *stubConfigBrood) DeleteComposedBundle(ctx context.Context, cluster, ns, name string) error {
	return nil
}
func (f *stubConfigBrood) PauseComposedBundle(ctx context.Context, cluster, ns, name string, paused bool) error {
	// Check bundle exists - return not_found for missing bundles
	_, err := f.client.GetComposedBundleCRD(ctx, name, ns)
	if err != nil {
		return &BroodError{Code: bus.CodeNotFound, Msg: "bundle not found"}
	}
	return nil
}
func (f *stubConfigBrood) ComposeBundle(ctx context.Context, cluster, ns string, spec json.RawMessage) (*bus.BundleComposePreview, error) {
	return &bus.BundleComposePreview{
		Errors:              []string{},
		Warnings:            []string{},
		Missing:             []string{},
		Drifted:             []string{},
		UnresolvedVariables: []string{},
	}, nil
}
func (f *stubConfigBrood) ListCatalogItems(ctx context.Context, cluster, ns string, filter CatalogItemFilter) ([]json.RawMessage, error) {
	items, err := f.client.ListCatalogItemCRDs(ctx, ns, "")
	if err != nil {
		return nil, err
	}
	raw := make([]json.RawMessage, len(items))
	for i, cr := range items {
		r, _ := json.Marshal(controller.ProjectCatalogItemSummary(cr))
		raw[i] = r
	}
	return raw, nil
}
func (f *stubConfigBrood) GetCatalogItem(ctx context.Context, cluster, ns, name string) (json.RawMessage, error) {
	cr, err := f.client.GetCatalogItemCRD(ctx, name, ns)
	if err != nil {
		return nil, err
	}
	return json.Marshal(cr)
}
func (f *stubConfigBrood) ListCatalogSources(ctx context.Context, cluster, ns string) ([]json.RawMessage, error) {
	items, err := f.client.ListCatalogSourceCRDs(ctx, ns)
	if err != nil {
		return nil, err
	}
	raw := make([]json.RawMessage, len(items))
	for i, cr := range items {
		r, _ := json.Marshal(cr)
		raw[i] = r
	}
	return raw, nil
}
func (f *stubConfigBrood) GetCatalogSource(ctx context.Context, cluster, ns, name string) (json.RawMessage, error) {
	cr, err := f.client.GetCatalogSourceCRD(ctx, name, ns)
	if err != nil {
		return nil, err
	}
	return json.Marshal(cr)
}
func (f *stubConfigBrood) CreateCatalogSource(ctx context.Context, cluster, ns, name string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}
func (f *stubConfigBrood) UpdateCatalogSource(ctx context.Context, cluster, ns, name string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}
func (f *stubConfigBrood) DeleteCatalogSource(ctx context.Context, cluster, ns, name string) error {
	return nil
}
func (f *stubConfigBrood) SyncCatalogSource(ctx context.Context, cluster string, req bus.CatalogSyncRequest) error {
	return nil
}
func (f *stubConfigBrood) ListJenkinsRoles(ctx context.Context, cluster string) ([]json.RawMessage, error) {
	items, err := f.client.ListJenkinsRoleCRDs(ctx)
	if err != nil {
		return nil, err
	}
	raw := make([]json.RawMessage, len(items))
	for i, cr := range items {
		r, _ := json.Marshal(cr)
		raw[i] = r
	}
	return raw, nil
}
func (f *stubConfigBrood) GetJenkinsRole(ctx context.Context, cluster, name string) (json.RawMessage, error) {
	cr, err := f.client.GetJenkinsRoleCRD(ctx, name)
	if err != nil {
		return nil, err
	}
	return json.Marshal(cr)
}
func (f *stubConfigBrood) CreateJenkinsRole(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}
func (f *stubConfigBrood) UpdateJenkinsRole(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}
func (f *stubConfigBrood) DeleteJenkinsRole(ctx context.Context, cluster, name string) error {
	return nil
}
func (f *stubConfigBrood) ListJenkinsRoleBindings(ctx context.Context, cluster string) ([]json.RawMessage, error) {
	items, err := f.client.ListJenkinsRoleBindingCRDs(ctx)
	if err != nil {
		return nil, err
	}
	raw := make([]json.RawMessage, len(items))
	for i, cr := range items {
		r, _ := json.Marshal(cr)
		raw[i] = r
	}
	return raw, nil
}
func (f *stubConfigBrood) GetJenkinsRoleBinding(ctx context.Context, cluster, name string) (json.RawMessage, error) {
	cr, err := f.client.GetJenkinsRoleBindingCRD(ctx, name)
	if err != nil {
		return nil, err
	}
	return json.Marshal(cr)
}
func (f *stubConfigBrood) CreateJenkinsRoleBinding(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}
func (f *stubConfigBrood) UpdateJenkinsRoleBinding(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}
func (f *stubConfigBrood) DeleteJenkinsRoleBinding(ctx context.Context, cluster, name string) error {
	return nil
}

func (f *stubConfigBrood) GetProvisioningDefaults(ctx context.Context, cluster, name string) (json.RawMessage, error) {
	cr, err := f.client.GetProvisioningDefaultsCRD(ctx, name)
	if err != nil {
		return nil, err
	}
	return json.Marshal(cr)
}

func (f *stubConfigBrood) UpdateProvisioningDefaults(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}

func (f *stubConfigBrood) ListVersionProfiles(ctx context.Context, cluster string) ([]json.RawMessage, error) {
	items, err := f.client.ListJenkinsVersionProfileCRDs(ctx)
	if err != nil {
		return nil, err
	}
	raw := make([]json.RawMessage, len(items))
	for i, cr := range items {
		r, _ := json.Marshal(cr)
		raw[i] = r
	}
	return raw, nil
}

func (f *stubConfigBrood) GetVersionProfile(ctx context.Context, cluster, name string) (json.RawMessage, error) {
	cr, err := f.client.GetJenkinsVersionProfileCRD(ctx, name)
	if err != nil {
		return nil, err
	}
	return json.Marshal(cr)
}

func (f *stubConfigBrood) CreateVersionProfile(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}

func (f *stubConfigBrood) UpdateVersionProfile(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error) {
	return obj, nil
}

func (f *stubConfigBrood) DeleteVersionProfile(ctx context.Context, cluster, name string) error {
	return nil
}

func (f *stubConfigBrood) ViewVersionProfiles(ctx context.Context, cluster string) ([]bus.VersionProfileView, error) {
	items, err := f.client.ListJenkinsVersionProfileCRDs(ctx)
	if err != nil {
		return nil, err
	}
	views := make([]bus.VersionProfileView, 0, len(items))
	for _, cr := range items {
		raw, _ := json.Marshal(cr)
		views = append(views, bus.VersionProfileView{Item: raw})
	}
	return views, nil
}

// TestContract runs every registered golden case through request+response
// validation against the spec, then runs the two coverage gates.
func TestContract(t *testing.T) {
	srv, doc := newContractServer(t)
	defer srv.Close()

	router, err := gorillamux.NewRouter(doc)
	if err != nil {
		t.Fatalf("create router: %v", err)
	}

	// Load the spec for the coverage check.
	specDoc, err := (&openapi3.Loader{IsExternalRefsAllowed: false}).LoadFromData(openapi.SpecJSON)
	if err != nil {
		t.Fatalf("load spec: %v", err)
	}

	// Declare validation input variables used across request+response validation.
	var (
		reqValidationInput *openapi3filter.RequestValidationInput
	)

	// Use a noop auth func for security scheme validation.
	authFunc := openapi3filter.NoopAuthenticationFunc

	for _, c := range contractCases {
		c := c
		t.Run(c.Name, func(t *testing.T) {
			var bodyReader io.Reader
			switch {
			case c.RawBody != nil:
				bodyReader = bytes.NewReader(c.RawBody)
			case c.Body != nil:
				js, err := json.Marshal(c.Body)
				if err != nil {
					t.Fatalf("marshal body: %v", err)
				}
				bodyReader = strings.NewReader(string(js))
			}

			// Build a request targeting the test server.
			fullURL := srv.URL + c.Path
			req, err := http.NewRequest(c.Method, fullURL, bodyReader)
			if err != nil {
				t.Fatalf("create request: %v", err)
			}
			switch {
			case c.RawBody != nil && c.ContentType != "":
				req.Header.Set("Content-Type", c.ContentType)
			case c.Body != nil:
				req.Header.Set("Content-Type", "application/json")
			}

			// Inject auth claims via context if provided.
			if c.Claims != nil {
				req = req.WithContext(contextWithClaims(req.Context(), c.Claims))
				// Also set the bearer header for the auth middleware.
				token := "valid-admin-token"
				switch c.Claims {
				case operatorClaims:
					token = "valid-op-token"
				case localSessionClaims:
					token = "valid-local-token"
				}
				req.Header.Set("Authorization", "Bearer "+token)
			}

			// Validate the request against the spec (skip SSE/opaque ops).
			if !c.SkipSpecValidation {
				route, pathParams, err := router.FindRoute(req)
				if err != nil {
					t.Fatalf("route not found: %v (path: %s %s)", err, c.Method, c.Path)
				}

				reqValidationInput = &openapi3filter.RequestValidationInput{
					Request:    req,
					Route:      route,
					PathParams: pathParams,
					Options: &openapi3filter.Options{
						AuthenticationFunc: authFunc,
					},
				}
				if err := openapi3filter.ValidateRequest(context.Background(), reqValidationInput); err != nil {
					t.Fatalf("request validation: %v", err)
				}
			}

			// Execute the request against the test server.
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("request failed: %v", err)
			}
			defer resp.Body.Close()

			// Read body for status assertion and N1 check.
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read body: %v", err)
			}

			// Assert status code.
			if resp.StatusCode != c.WantStatus {
				t.Errorf("expected status %d, got %d; body: %s", c.WantStatus, resp.StatusCode, string(body))
			}

			// Validate the response against the spec.
			if !c.SkipSpecValidation {
				// Replace the consumed body.
				resp.Body = io.NopCloser(bytes.NewReader(body))
				// IncludeResponseStatus fails a status that the operation
				// does not declare. Without it, the validator accepts that
				// status and checks no body.
				respValidationInput := &openapi3filter.ResponseValidationInput{
					RequestValidationInput: reqValidationInput,
					Status:                 resp.StatusCode,
					Header:                 resp.Header,
					Body:                   resp.Body,
					Options:                &openapi3filter.Options{IncludeResponseStatus: true},
				}
				if err := openapi3filter.ValidateResponse(context.Background(), respValidationInput); err != nil {
					t.Fatalf("response validation: %v (status %d)", err, resp.StatusCode)
				}
			}

			// N1 check: error responses must have application/json content type.
			if c.WantStatus >= 400 {
				ct := resp.Header.Get("Content-Type")
				if !strings.HasPrefix(ct, "application/json") && !c.SkipSpecValidation {
					t.Errorf("expected Content-Type application/json for error %d, got %q", c.WantStatus, ct)
				}
			}
		})
	}

	// Coverage gate 1: every spec operation (minus excluded IDs) has >=1 case.
	t.Run("coverage-gate-1-operations-covered", func(t *testing.T) {
		excludedIDs := map[string]bool{
			"streamActivity":         true,
			"streamBrood":            true,
			"streamControllerEvents": true,
			"streamControllerMite":   true,
			"mcpPost":                true,
			"mcpGet":                 true,
			"mcpDelete":              true,
			"getDocs":                true,
			"getDocsAsset":           true,
			"getOpenAPISpec":         true,
			"authLogin":              true,
			"authCallback":           true,
			"browserLogin":           true,
			"oauthAuthorize":         true,
			"oauthAuthorizeCallback": true,
			"oauthToken":             true,
			"oauthRevoke":            true,
			"oauthRegister":          true,
			// Registered here so the manifest gate passes, but it answers
			// 501 until section 5 (the log stream) replaces the stub. A case
			// belongs here only until that section replaces the stub.
			"streamRunLog": true,
		}

		covered := make(map[string]bool)
		for _, c := range contractCases {
			if !c.SkipSpecValidation {
				specOp := findSpecOperation(specDoc, c.Method, c.Path)
				if specOp != "" {
					covered[specOp] = true
				}
			}
		}

		var missing []string
		for specPath, pathItem := range specDoc.Paths.Map() {
			for _, op := range pathItem.Operations() {
				if excludedIDs[op.OperationID] {
					continue
				}
				if !covered[op.OperationID] {
					missing = append(missing, op.OperationID)
				}
			}
			_ = specPath
		}

		if len(missing) > 0 {
			t.Errorf("update api/openapi/ + contract_test.go together\n  missing cases for: %v", missing)
		}
	})

	// Coverage gate 2: every routeManifest entry matches a spec path+method.
	t.Run("coverage-gate-2-manifest-matches-spec", func(t *testing.T) {
		var unmapped []string
		for _, r := range routeManifest {
			found := false
			for specPath, pathItem := range specDoc.Paths.Map() {
				for method := range pathItem.Operations() {
					if strings.EqualFold(method, r.Method) && specPath == r.Path {
						found = true
						break
					}
				}
				if found {
					break
				}
			}
			if !found {
				unmapped = append(unmapped, r.Method+" "+r.Path)
			}
		}
		if len(unmapped) > 0 {
			t.Errorf("update api/openapi/ + contract_test.go together\n  unmatched manifest entries: %v", unmapped)
		}
	})
}

// findSpecOperation looks up the operationId for a given method+path in the spec
// using the gorillamux router for template matching.
func findSpecOperation(doc *openapi3.T, method, path string) string {
	router, err := gorillamux.NewRouter(doc)
	if err != nil {
		return ""
	}
	// Build a minimal request just for route matching.
	req, err := http.NewRequest(method, "http://placeholder"+path, nil)
	if err != nil {
		return ""
	}
	route, _, err := router.FindRoute(req)
	if err != nil {
		return ""
	}
	if route != nil && route.Operation != nil {
		return route.Operation.OperationID
	}
	return ""
}

// fakeBrood is a simple Brood stub for contract tests.
type fakeBrood struct {
	local                    string
	client                   *fakeResourceClient
	discoverNamespacesResp   *bus.NamespacesListResponse
	discoverNamespacesErr    error
	discoverNamespacesCalled bool
	// controllerLogResp and controllerLogErr answer ControllerLog. The default
	// is one boot line.
	controllerLogResp *bus.ControllersLogsResponse
	controllerLogErr  error
	// updatePatch captures the last raw patch handed to Update, so tests can
	// assert exactly what the handler forwards to the bus.
	updatePatch json.RawMessage
}

func newFakeBrood(client *fakeResourceClient) Brood {
	return &fakeBrood{local: "core", client: client}
}

func (f *fakeBrood) LocalCluster() string { return f.local }

func (f *fakeBrood) Clusters(ctx context.Context) ([]ClusterInfo, error) {
	return []ClusterInfo{{ClusterInfo: bus.ClusterInfo{Name: f.local, State: bus.ClusterStateActive}, Core: true, Healthy: true}}, nil
}

func (f *fakeBrood) IsKnown(ctx context.Context, cluster string) bool { return true }

func (f *fakeBrood) ListAll(ctx context.Context, ns, clusterFilter string) ([]ClusterController, []ClusterFanoutStatus, error) {
	items, err := f.client.ListControllerCRDs(ctx, ns)
	if err != nil {
		return nil, []ClusterFanoutStatus{{Name: f.local, OK: false, Error: err.Error()}}, err
	}
	cc := make([]ClusterController, len(items))
	for i, cr := range items {
		cc[i] = ClusterController{Cluster: f.local, CR: cr}
	}
	return cc, []ClusterFanoutStatus{{Name: f.local, OK: true}}, nil
}

func (f *fakeBrood) Get(ctx context.Context, cluster, ns, name string) (*v1alpha1.Controller, error) {
	return f.client.GetControllerCRD(ctx, name, ns)
}

func (f *fakeBrood) Create(ctx context.Context, cluster string, req ControllersCreateArgs) (*v1alpha1.Controller, []bus.Check, error) {
	var cr v1alpha1.Controller
	if err := json.Unmarshal(req.Controller, &cr); err != nil {
		return nil, nil, err
	}
	// Production create persists via ApplyControllerSpecSSA (brood create);
	// the fake's SSA stub does not store new objects, so record the controller
	// here the same way the removed ApplyControllerCRD stub did, keeping the
	// created object visible to the fake's subsequent Get/List. Both the map
	// and the crdstore fake are seeded: the local-cluster read path
	// (getController) reads the crdstore fake, while List/Get through Brood
	// read the map.
	if f.client.controllers == nil {
		f.client.controllers = map[string]*v1alpha1.Controller{}
	}
	f.client.controllers[cr.Name] = cr.DeepCopy()
	if f.client.crdStore != nil {
		crdstore.MustSeed(f.client.crdStore, cr.DeepCopy())
	}
	return &cr, nil, nil
}

func (f *fakeBrood) Preflight(ctx context.Context, cluster string, req ControllersCreateArgs) ([]bus.Check, error) {
	return nil, nil
}

func (f *fakeBrood) Update(ctx context.Context, cluster, ns, name string, patch json.RawMessage, fieldManager string, force bool) (*v1alpha1.Controller, []bus.Check, []bus.UnappliedRemoval, error) {
	f.updatePatch = patch
	existing, err := f.client.GetControllerCRD(ctx, name, ns)
	if err != nil {
		return nil, nil, nil, err
	}
	var patchMap map[string]interface{}
	if err := json.Unmarshal(patch, &patchMap); err != nil {
		return nil, nil, nil, err
	}
	existingJSON, _ := json.Marshal(existing)
	var merged map[string]interface{}
	json.Unmarshal(existingJSON, &merged)
	if spec, ok := patchMap["spec"].(map[string]interface{}); ok && spec["version"] == contractPreflightFailVersion {
		return nil, []bus.Check{{ID: "version", Status: "fail", Message: "unknown version"}}, nil,
			&BroodError{Code: bus.CodeInvalid, Msg: "preflight failed"}
	}
	controller.MergeMap(merged, patchMap)
	mergedJSON, _ := json.Marshal(merged)
	var updated v1alpha1.Controller
	json.Unmarshal(mergedJSON, &updated)
	// Extract sparse spec for SSA.
	var specPatch map[string]any
	if specRaw, ok := patchMap["spec"]; ok {
		specJSON, _ := json.Marshal(specRaw)
		json.Unmarshal(specJSON, &specPatch)
	}
	// Mirror the brood path (command_crud.go): the seam returns the requested
	// removals that did not take effect, tested against the applied object's
	// unstructured spec.
	_, unapplied, err := f.client.ApplyControllerSpecSSA(ctx, ns, name, specPatch, fieldManager, force)
	if err != nil {
		return nil, nil, nil, err
	}
	return &updated, nil, unapplied, nil
}

func (f *fakeBrood) Delete(ctx context.Context, cluster, ns, name string) error {
	return f.client.DeleteControllerCRD(ctx, name, ns)
}

func (f *fakeBrood) DeletePod(ctx context.Context, cluster, ns, name string) error { return nil }
func (f *fakeBrood) Drain(ctx context.Context, cluster, requestedBy string) (string, error) {
	if cluster == f.local {
		return "", &BroodError{Code: bus.CodeInvalid, Msg: "the core cluster cannot be drained"}
	}
	return "draining", nil
}
func (f *fakeBrood) DrainCancel(ctx context.Context, cluster, requestedBy string) (string, error) {
	return "", &BroodError{Code: bus.CodeConflict, Msg: "cluster is not draining"}
}
func (f *fakeBrood) StateOf(ctx context.Context, cluster string) (string, error) {
	return "active", nil
}

func (f *fakeBrood) DiscoverNamespaces(ctx context.Context, cluster string) (*bus.NamespacesListResponse, error) {
	f.discoverNamespacesCalled = true
	if f.discoverNamespacesResp != nil || f.discoverNamespacesErr != nil {
		return f.discoverNamespacesResp, f.discoverNamespacesErr
	}
	return &bus.NamespacesListResponse{}, nil
}

func (f *fakeBrood) ControllerLog(ctx context.Context, cluster string, req bus.ControllersLogsRequest) (*bus.ControllersLogsResponse, error) {
	if f.controllerLogErr != nil || f.controllerLogResp != nil {
		return f.controllerLogResp, f.controllerLogErr
	}
	return &bus.ControllersLogsResponse{Log: []byte("2026-12-04T05:00:00.000000000Z boot line\n")}, nil
}

func (f *fakeBrood) PreviewController(context.Context, string, bus.ControllersPreviewRequest) (*bus.ControllersPreviewResponse, error) {
	return &bus.ControllersPreviewResponse{Resources: map[string]bus.PreviewedResource{
		bus.PreviewStatefulSet: {State: bus.PreviewStateBase, Before: "a: 1\n", After: "a: 2\n"},
		bus.PreviewIngress:     {State: bus.PreviewStateNotBuilt, Message: "A headless controller has no Ingress."},
	}}, nil
}

// contractTenantVersion is the stored resourceVersion of contract-put-tenant.
const contractTenantVersion = "300"

// contractPreflightFailVersion makes the fake operator fail the preflight of
// a patch. The fake answers the refusal with the checks, as the operator does.
const contractPreflightFailVersion = "contract-preflight-fail"

func (f *stubConfigBrood) CatalogDoor(context.Context, string, string, string, string) (bus.CatalogDoorResponse, error) {
	return bus.CatalogDoorResponse{}, nil
}

func (f *stubConfigBrood) CatalogWebhook(context.Context, string, string, string) (bus.CatalogWebhookResponse, error) {
	return bus.CatalogWebhookResponse{Enabled: true, Ready: true, Token: "tok", SecretName: "test-src-catalog-webhook"}, nil
}
