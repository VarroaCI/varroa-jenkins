package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// fencePresentTenant returns the present Tenant object team-a, created at fenceCreated.
func fencePresentTenant() []*v1alpha1.Tenant {
	return []*v1alpha1.Tenant{{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a", CreationTimestamp: metav1.NewTime(fenceCreated)},
	}}
}

// sessionIDs returns the ids of the items of a session list answer.
func sessionIDs(t *testing.T, rec *httptest.ResponseRecorder) []string {
	t.Helper()
	var page struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	decodeBody(t, rec, &page)
	out := make([]string, 0, len(page.Items))
	for _, it := range page.Items {
		out = append(out, it.ID)
	}
	return out
}

// TestTenantAgentSessions_ListFencesAnEarlierTenantObject proves that the
// session list of a Tenant hides the sessions of an earlier Tenant object of
// the same name, and that a cluster-wide auditor still reads them.
func TestTenantAgentSessions_ListFencesAnEarlierTenantObject(t *testing.T) {
	f := newTenantAgentFixtureWith(t, fencePresentTenant())
	old := f.newTenantSessionAt(t, "team-a", tenantAgentPrincipal, agent.StateCompleted, fenceCreated.Add(-time.Hour))
	inside := f.newTenantSessionAt(t, "team-a", tenantAgentPrincipal, agent.StateCompleted, fenceCreated.Add(100*time.Millisecond))
	fresh := f.newTenantSessionAt(t, "team-a", tenantAgentPrincipal, agent.StateCompleted, fenceCreated.Add(2*time.Second))

	rec := f.do(t, f.reader, http.MethodGet, "/pipelines/team-a/agent/sessions", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("reader list status = %d body = %s", rec.Code, rec.Body)
	}
	got := sessionIDs(t, rec)
	if len(got) != 1 || got[0] != fresh.ID.String() {
		t.Errorf("reader list = %v, want only the fresh session %s (old %s, inside %s hidden)",
			got, fresh.ID, old.ID, inside.ID)
	}

	rec = f.do(t, f.auditor, http.MethodGet, "/pipelines/team-a/agent/sessions", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("auditor list status = %d body = %s", rec.Code, rec.Body)
	}
	if got := sessionIDs(t, rec); len(got) != 3 {
		t.Errorf("auditor list holds %d sessions, want 3", len(got))
	}
}

// TestTenantAgentSessions_SessionRoutesFenceAnEarlierTenantObject proves that
// each session route answers 404 for a session of an earlier Tenant object, and
// that the fresh session of the present object stays open to its readers.
func TestTenantAgentSessions_SessionRoutesFenceAnEarlierTenantObject(t *testing.T) {
	f := newTenantAgentFixtureWith(t, fencePresentTenant())
	old, oldApproval := f.sessionWithApprovalAt(t, fenceCreated.Add(-time.Hour))
	fresh, freshApproval := f.sessionWithApprovalAt(t, fenceCreated.Add(2*time.Second))
	oldID := old.ID.String()

	for name, path := range map[string]string{
		"get":      "/assistant/sessions/" + oldID,
		"events":   "/assistant/sessions/" + oldID + "/events",
		"approval": "/assistant/approvals?session=" + oldID,
	} {
		if rec := f.do(t, f.reader, http.MethodGet, path, nil); rec.Code != http.StatusNotFound {
			t.Errorf("reader %s of the old session = %d, want 404", name, rec.Code)
		}
	}

	srv := NewServer(f.deps)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = req.WithContext(auth.ContextWithClaims(req.Context(), f.reader))
	if ok := srv.mintAssistantTicketAuthorized(rec, req, f.reader, oldID); ok || rec.Code != http.StatusNotFound {
		t.Errorf("reader ticket for the old session = %v/%d, want refused with 404", ok, rec.Code)
	}

	for name, path := range map[string]string{
		"approve": "/assistant/approvals/" + oldApproval + "/approve",
		"deny":    "/assistant/approvals/" + oldApproval + "/deny",
	} {
		if rec := f.do(t, f.writer, http.MethodPost, path, nil); rec.Code != http.StatusNotFound {
			t.Errorf("writer %s of the old session = %d, want 404", name, rec.Code)
		}
	}
	if rec := f.do(t, f.writer, http.MethodPost, "/assistant/sessions/"+oldID+"/cancel", nil); rec.Code != http.StatusNotFound {
		t.Errorf("writer cancel of the old session = %d, want 404", rec.Code)
	}
	if got := f.calls.all(); len(got) != 0 {
		t.Errorf("a refused write ran a tool: %v", got)
	}
	stored, err := f.mem.GetSession(context.Background(), old.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != agent.StateWaitingApproval {
		t.Errorf("old session state = %s, want waiting_approval", stored.State)
	}

	for _, claims := range []*auth.Claims{f.auditor, f.admin} {
		if rec := f.do(t, claims, http.MethodGet, "/assistant/sessions/"+oldID, nil); rec.Code != http.StatusOK {
			t.Errorf("%s get of the old session = %d, want 200", claims.Subject, rec.Code)
		}
	}

	if rec := f.do(t, f.reader, http.MethodGet, "/assistant/sessions/"+fresh.ID.String(), nil); rec.Code != http.StatusOK {
		t.Errorf("reader get of the fresh session = %d, want 200", rec.Code)
	}
	if rec := f.do(t, f.writer, http.MethodPost, "/assistant/approvals/"+freshApproval+"/approve", nil); rec.Code != http.StatusOK {
		t.Errorf("writer approve of the fresh session = %d, want 200", rec.Code)
	}
	f.rt.Wait()
}

// TestTenantAgentRoutes_GetAgentPendingCountFencesAnEarlierTenantObject proves
// that the pending count of the Tenant card leaves out the approvals of an
// earlier Tenant object of the same name.
func TestTenantAgentRoutes_GetAgentPendingCountFencesAnEarlierTenantObject(t *testing.T) {
	f := newTenantAgentFixtureWith(t, fencePresentTenant())
	f.sessionWithApprovalAt(t, fenceCreated.Add(-time.Hour))
	f.sessionWithApprovalAt(t, fenceCreated.Add(2*time.Second))

	if got := decodeMap(t, f.do(t, f.reader, http.MethodGet, "/pipelines/team-a/agent", nil))["pendingApprovals"]; got != float64(1) {
		t.Errorf("reader pendingApprovals = %v, want 1", got)
	}
	if got := decodeMap(t, f.do(t, f.auditor, http.MethodGet, "/pipelines/team-a/agent", nil))["pendingApprovals"]; got != float64(2) {
		t.Errorf("auditor pendingApprovals = %v, want 2", got)
	}
}

// TestTenantAgentSessions_MemberPlacedTenantTakesTheFenceFromItsPlacement proves
// that a Tenant placed by a member cluster takes its fence from the member
// clock, because no local Tenant object exists.
func TestTenantAgentSessions_MemberPlacedTenantTakesTheFenceFromItsPlacement(t *testing.T) {
	f := newTenantAgentFixture(t)
	f.deps.Authorizer.SetMemberTenantClock(fakeMemberClock{"team-m": fenceCreated})
	const principal = "agent:test-ns/team-m/ta-member"
	old := f.newTenantSessionAt(t, "team-m", principal, agent.StateCompleted, fenceCreated.Add(-time.Hour))
	fresh := f.newTenantSessionAt(t, "team-m", principal, agent.StateCompleted, fenceCreated.Add(2*time.Second))

	rec := f.do(t, f.reader, http.MethodGet, "/pipelines/team-m/agent/sessions", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("reader list status = %d body = %s", rec.Code, rec.Body)
	}
	got := sessionIDs(t, rec)
	if len(got) != 1 || got[0] != fresh.ID.String() {
		t.Errorf("member list = %v, want only the fresh session %s", got, fresh.ID)
	}
	if rec := f.do(t, f.reader, http.MethodGet, "/assistant/sessions/"+old.ID.String(), nil); rec.Code != http.StatusNotFound {
		t.Errorf("reader get of the old member session = %d, want 404", rec.Code)
	}
}
