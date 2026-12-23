package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
)

// TestTenantAgentRoutes_NeedAPipelinesTenant proves that a binding on a namespace
// reaches no route, no session, and no output tool of a Tenant agent when the name
// team-a is not a pipelines Tenant. The pipelines read of the name still answers.
func TestTenantAgentRoutes_NeedAPipelinesTenant(t *testing.T) {
	namespaces := []string{"ns-a", "ns-b", "test-ns"}
	for _, tc := range []struct {
		name       string
		stored     *unstructured.Unstructured
		cached     map[string]*v1alpha1.Tenant
		controller string
		webhook    int
	}{
		{
			name:       "a Tenant with no pipelines",
			stored:     unplacedTenantObject("team-a", namespaces...),
			cached:     map[string]*v1alpha1.Tenant{"team-a": {Spec: v1alpha1.TenantSpec{Namespaces: namespaces}}},
			controller: "svc-a",
			webhook:    http.StatusForbidden,
		},
		{
			// The agent is in the release namespace, so it is accepted.
			name:       "a Controller of the name and no Tenant",
			controller: "team-a",
			webhook:    http.StatusNotFound,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, outsider, _ := resolverFixture(t, tc.stored, tc.controller)
			f.source.tenants = tc.cached
			session := "/assistant/sessions/" + f.newTenantSession(t, agent.StateRunning).ID.String()
			for _, c := range []struct {
				method, path string
				body         any
				want         int
			}{
				{http.MethodGet, "/pipelines/team-a", nil, http.StatusOK},
				{http.MethodGet, "/pipelines/team-a/agent", nil, http.StatusNotFound},
				{http.MethodGet, "/pipelines/team-a/agent/sessions", nil, http.StatusNotFound},
				{http.MethodGet, "/pipelines/team-a/agent/capabilities", nil, http.StatusNotFound},
				{http.MethodPost, "/pipelines/team-a/agent/run", map[string]any{}, http.StatusNotFound},
				{http.MethodGet, session, nil, http.StatusNotFound},
				{http.MethodPost, session + "/cancel", nil, http.StatusNotFound},
			} {
				if rec := f.do(t, outsider, c.method, c.path, c.body); rec.Code != c.want {
					t.Errorf("%s %s = %d %s, want %d", c.method, c.path, rec.Code, rec.Body, c.want)
				}
			}
			if n := len(f.events.events); n != 0 {
				t.Errorf("published %d events, want none", n)
			}

			f.source.items[0].Spec.Outputs = v1alpha1.TenantAgentOutputs{Webhook: true, Issues: &v1alpha1.TenantAgentIssueOutput{}}
			f.deps.ForgeRelay, f.deps.WebhookEnqueuer = &proposeRelay{}, unusedWebhookEnqueuer{}
			srv := NewServer(f.deps)
			if _, _, serr := srv.OpenIssue(context.Background(), outsider, OpenIssueArgs{Tenant: "team-a", Title: "t"}); serr == nil || serr.Status != http.StatusForbidden {
				t.Errorf("open_issue = %v, want 403", serr)
			}
			_, _, serr := srv.SendWebhook(context.Background(), outsider, SendWebhookArgs{Tenant: "team-a", Body: json.RawMessage(`{"a":1}`)})
			if serr == nil || serr.Status != tc.webhook {
				t.Errorf("send_webhook = %v, want %d", serr, tc.webhook)
			}
		})
	}
}
