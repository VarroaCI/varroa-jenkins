package api

import (
	"context"
	"net/http"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/loop"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/accept"
)

// sessionVerb names what a route does with one session. The access table of
// design section 12.2 keys its rules on it.
type sessionVerb int

const (
	// sessionView reads a session, its events, or its approvals.
	sessionView sessionVerb = iota
	// sessionDecide approves or denies an approval.
	sessionDecide
	// sessionCancel ends a session.
	sessionCancel
)

// assistantGate refuses an assistant session to a caller without
// assistant:use. A Tenant agent session and a task run need no assistant grant,
// because the tenant grants decide. It writes the refusal and returns false.
func (s *Server) assistantGate(w http.ResponseWriter, claims *auth.Claims, sess agent.Session) bool {
	if s.assistantGateAllows(claims, sess) {
		return true
	}
	s.writeJSONError(w, http.StatusForbidden, "forbidden")
	return false
}

// assistantGateAllows is the decision of assistantGate. It writes nothing.
func (s *Server) assistantGateAllows(claims *auth.Claims, sess agent.Session) bool {
	return sess.Kind == agent.KindTenantAgent || s.isTaskRun(sess) || s.assistantCanUse(claims)
}

// sessionAllowed applies the rule of verb to sess. An assistant session keeps
// the A1 owner rules. A Tenant agent session follows the tenant table: a
// reader views it, a writer decides or cancels it, and an admin views and
// cancels every session. A decision that cannot be read refuses.
func (s *Server) sessionAllowed(ctx context.Context, claims *auth.Claims, sess agent.Session, verb sessionVerb) bool {
	return s.sessionDecision(ctx, claims, sess, verb) == grantAllowed
}

// sessionDecision is the decision of sessionAllowed. It answers grantUnknown
// only for a Tenant agent session or a task run whose tenant cannot be resolved
// now.
func (s *Server) sessionDecision(ctx context.Context, claims *auth.Claims, sess agent.Session, verb sessionVerb) grantDecision {
	if sess.Kind == agent.KindTenantAgent {
		return s.tenantAgentSessionDecision(ctx, claims, sess, verb)
	}
	if s.isTaskRun(sess) {
		return s.agentTaskSessionDecision(ctx, claims, sess, verb)
	}
	if verb == sessionDecide {
		return grantOf(sess.Principal == claims.Subject)
	}
	return grantOf(sess.Principal == claims.Subject || s.assistantIsAdmin(claims))
}

// tenantAgentSessionDecision applies the Tenant agent rows of the access
// table. A Tenant agent subject never decides an approval, so an agent cannot
// approve its own write.
func (s *Server) tenantAgentSessionDecision(ctx context.Context, claims *auth.Claims, sess agent.Session, verb sessionVerb) grantDecision {
	if verb == sessionDecide && accept.IsPrincipal(claims.Subject) {
		return grantRefused
	}
	if verb != sessionDecide && s.assistantIsAdmin(claims) {
		return grantAllowed
	}
	return s.tenantAgentTenantDecision(ctx, claims, sess, verb)
}

// tenantAgentTenantDecision applies the tenant rows of the access table to a
// Tenant agent session. A view needs a tenant read grant, and any other verb
// needs a tenant write grant on one of the Tenant's tenants. After the grant,
// the run fence refuses a session of an earlier Tenant object of the name.
//
// A resolve error with a 5xx status is grantUnknown: the store or a member
// operator did not answer. A Tenant object that the BFF cannot read answers a
// 5xx, so that case is cannot decide. Any other resolve error is a refusal.
func (s *Server) tenantAgentTenantDecision(ctx context.Context, claims *auth.Claims, sess agent.Session, verb sessionVerb) grantDecision {
	refs, serr := s.resolveTenantTenants(ctx, claims, sess.Tenant)
	if serr != nil {
		if serr.Status >= http.StatusInternalServerError {
			return grantUnknown
		}
		return grantRefused
	}
	for _, ref := range refs {
		if verb == sessionView && s.canReadPipeline(claims, ref, "") {
			return grantOf(!s.tenantAgentSessionFenced(claims, sess, verb))
		}
		if verb != sessionView && s.canWritePipeline(claims, ref, "") {
			return grantOf(!s.tenantAgentSessionFenced(claims, sess, verb))
		}
	}
	return grantRefused
}

// tenantAgentSessionFenced reports whether the run fence refuses sess to claims.
// A grant names a Tenant by its name only. A session that started before the
// fence instant of the present Tenant object can belong to an earlier object
// of that name, and it holds the prompts and results of other people. A view
// meets the read fence. A decide or a cancel meets the write fence. The caller
// decides the grant first.
func (s *Server) tenantAgentSessionFenced(claims *auth.Claims, sess agent.Session, verb sessionVerb) bool {
	if verb == sessionView {
		fence := s.runReadFence(claims, sess.Tenant)
		return !fence.IsZero() && sess.StartedAt.Before(fence)
	}
	return s.deps.Authorizer.runWriteFenced(claims, RunTenantRow{Tenant: sess.Tenant, CreatedAt: sess.StartedAt})
}

// transcriptFull reports whether claims reads tool result content of sess.
// A tool result holds data that the owner's grants fetched, so only the
// principal, or a tenant reader of a Tenant agent session, reads it.
func (s *Server) transcriptFull(ctx context.Context, claims *auth.Claims, sess agent.Session) bool {
	return s.transcriptFullDecision(ctx, claims, sess) == grantAllowed
}

// transcriptFullDecision is the decision of transcriptFull. It answers
// grantUnknown when the tenant of a Tenant agent session cannot be resolved
// now.
func (s *Server) transcriptFullDecision(ctx context.Context, claims *auth.Claims, sess agent.Session) grantDecision {
	if claims == nil {
		return grantRefused
	}
	if sess.Principal == claims.Subject {
		return grantAllowed
	}
	if sess.Kind == agent.KindTenantAgent {
		return s.tenantAgentTenantDecision(ctx, claims, sess, sessionView)
	}
	if s.isTaskRun(sess) {
		return s.agentTaskSessionDecision(ctx, claims, sess, sessionView)
	}
	return grantRefused
}

// isTaskRun reports whether the tenant rules of a task run apply to sess. With
// the feature off, a leftover row keeps the rules of an assistant session.
func (s *Server) isTaskRun(sess agent.Session) bool {
	return s.deps.AgentTasks && sess.Kind == agent.KindAgentTask
}

// agentTaskSessionDecision applies the tenant read check to a view of a task run,
// and the tenant write check to each other verb. No agent decides or cancels a
// run, so a run cannot approve its own write. After the grant, the run fence and
// the UID of the Tenant object refuse a run of an earlier Tenant of the name.
func (s *Server) agentTaskSessionDecision(ctx context.Context, claims *auth.Claims, sess agent.Session, verb sessionVerb) grantDecision {
	if verb != sessionView && !directCaller(ctx, claims) {
		return grantRefused
	}
	refs, serr := s.resolveTenantTenants(ctx, claims, sess.Tenant)
	if serr != nil {
		if serr.Status >= http.StatusInternalServerError {
			return grantUnknown
		}
		return grantRefused
	}
	ref, ok := tenantPipelinesTenant(refs, sess.Tenant)
	allowed := s.canReadPipeline
	if verb != sessionView {
		allowed = s.canWritePipeline
	}
	if !ok || !allowed(claims, ref, "") || s.tenantAgentSessionFenced(claims, sess, verb) {
		return grantRefused
	}
	in, serr := s.agentTaskInput()
	if serr != nil {
		return grantUnknown
	}
	return grantOf(snapshot.RunOf(sess, pipelinesTenantObject(in, sess.Tenant)))
}

// sessionFor loads the session id and applies the rule of verb. A refusal
// answers 404, as the A1 visibility rule does. The assistant gate answers
// 403. A decision that cannot be read now answers 503. It writes the refusal
// and returns false.
func (s *Server) sessionFor(w http.ResponseWriter, r *http.Request, rt *AssistantRuntime, claims *auth.Claims, id uuid.UUID, verb sessionVerb) (agent.Session, bool) {
	sess, err := rt.Store.GetSession(r.Context(), id)
	if err != nil {
		s.assistantStoreError(w, err)
		return agent.Session{}, false
	}
	if !s.assistantGate(w, claims, sess) {
		return agent.Session{}, false
	}
	switch s.sessionDecision(r.Context(), claims, sess, verb) {
	case grantAllowed:
		return sess, true
	case grantUnknown:
		s.writeJSONError(w, http.StatusServiceUnavailable, "cannot check the session access now; try again")
	default:
		s.writeJSONError(w, http.StatusNotFound, "not found")
	}
	return agent.Session{}, false
}

// hostForSession returns the tool host that acts as claims for sess. An approval
// of a Tenant agent or of a task run has the tenant_agent origin, so its activity
// names the agent.
func (rt *AssistantRuntime) hostForSession(claims *auth.Claims, sess agent.Session) loop.ToolHost {
	if (sess.Kind == agent.KindTenantAgent || sess.Kind == agent.KindAgentTask) && rt.HostForOrigin != nil {
		return rt.HostForOrigin(claims, agent.ActivitySourceTenantAgent)
	}
	return rt.HostFor(claims)
}
