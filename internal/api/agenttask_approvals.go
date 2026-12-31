package api

import (
	"context"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/approval"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/followup"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

const (
	// taskPushTimeout bounds the push. It must stay below store.ClaimFor, so no
	// second push starts during the first one.
	taskPushTimeout = forgeapi.PullRequestTimeout
	// taskResolveTimeout bounds the store writes after the push.
	taskResolveTimeout = 20 * time.Second

	taskClaimed = "another decision on this approval is in progress, or it is resolved"
)

// approveTaskPullRequest serves the approve route for the pull request of a run.
// The caller passed the tenant write check and the kill switch. The route claims
// the approval, pushes, and then resolves it. It calls no tool host and resumes
// nothing. After a failure the approval is pending again. A repeat is safe also
// when the outcome is not known: the operator finds the branch and the pull request.
func (s *Server) approveTaskPullRequest(w http.ResponseWriter, r *http.Request, claims *auth.Claims, sess agent.Session, ap agent.Approval) {
	rt := s.deps.Assistant
	snap, err := snapshot.Read(sess)
	var args approval.Arguments
	if err == nil {
		args, err = approval.Read(ap, snap)
	}
	if err != nil {
		s.deps.Logger.Error("agent task approval", "error", err)
		s.writeJSONError(w, http.StatusInternalServerError, "read the approval failed")
		return
	}
	if s.deps.ForgeRelay == nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "the forge relay is not configured")
		return
	}
	now := rt.now()
	claimed, err := rt.Store.ClaimApproval(r.Context(), ap.ID, now)
	if err != nil {
		s.assistantStoreError(w, err)
		return
	}
	if !claimed {
		if ap.State == agent.ApprovalPending && !ap.ExpiresAt.After(now) {
			writeAssistantError(s, w, http.StatusConflict, assistantErrApprovalExpired, "the approval expired")
			return
		}
		writeAssistantError(s, w, http.StatusConflict, assistantErrBusy, taskClaimed)
		return
	}

	// The push and the resolve run to their end when the client goes away.
	base := context.WithoutCancel(r.Context())
	pushCtx, cancelPush := context.WithTimeout(base, taskPushTimeout)
	reply, err := s.deps.ForgeRelay.PullRequest(pushCtx, s.deps.CoreCluster, approval.PushRequest(sess.ID, snap, args))
	cancelPush()
	ctx, cancel := context.WithTimeout(base, taskResolveTimeout)
	defer cancel()
	if end, text, final := followup.PushEnd(reply.Code); err == nil && final {
		if _, err := s.refuseTaskPullRequest(ctx, claims, sess, ap, end, text); err != nil {
			s.clearTaskClaim(ctx, ap.ID, now)
			s.assistantStoreError(w, err)
			return
		}
		s.deleteBundle(sess.ID)
		writeAssistantError(s, w, http.StatusConflict, reply.Code, text)
		return
	}
	if err != nil || !reply.OK {
		s.clearTaskClaim(ctx, ap.ID, now)
		status, code, text := http.StatusBadGateway, reply.Code, reply.Error
		switch {
		case err != nil:
			s.deps.Logger.Error("agent task pull request", "run", sess.ID, "error", err)
			code, text = forgeapi.CodeForgeUnreachable, "the operator did not answer"
		case code == forgeapi.CodeTenantChanged:
			status = http.StatusConflict
		}
		writeAssistantError(s, w, status, code, "the pull request is not open: "+text)
		return
	}
	res, err := s.resolveTaskPullRequest(ctx, claims, sess, ap, approval.Pushed(sess.ID, snap, args, reply))
	if err != nil {
		s.clearTaskClaim(ctx, ap.ID, now)
		s.assistantStoreError(w, err)
		return
	}
	s.deleteBundle(sess.ID)
	s.writeJSON(w, http.StatusOK, map[string]any{
		"approval": s.newTaskProjection(claims).approvalJSON(ctx, res.Approval, nil),
		"result":   map[string]any{"content": reply.URL, "isError": false},
	})
}

// resolveTaskPullRequest writes the record of the pull request, resolves the approval, and ends the
// run as completed.
func (s *Server) resolveTaskPullRequest(ctx context.Context, claims *auth.Claims, sess agent.Session, ap agent.Approval, rec agent.PullRequest) (store.ResolveResult, error) {
	var none store.ResolveResult
	result, err := agent.NewEvent(agent.EventToolResult, agent.ToolResultPayload{
		CallID: ap.CallID, Name: ap.Tool, Content: rec.URL, DataLevel: sess.DataSharing,
	})
	if err != nil {
		return none, err
	}
	actor := ActorFrom(claims)
	events, err := approval.EndEvents(ap.ID, agent.ApprovalApproved, agent.StateCompleted, actor, result)
	if err != nil {
		return none, err
	}
	st := s.deps.Assistant.Store
	if err := st.SetPullRequest(ctx, sess.ID, rec); err != nil {
		return none, err
	}
	return st.ResolveApproval(ctx, ap.ID, store.Resolution{
		State: agent.ApprovalApproved, By: actor, Owner: sess.Principal, Claimed: true, End: agent.StateCompleted, Events: events,
	})
}

// refuseTaskPullRequest ends a run whose push can never succeed. The approval ends as
// approved, because a person approved it, and the run says why the commits are not on
// the branch.
func (s *Server) refuseTaskPullRequest(ctx context.Context, claims *auth.Claims, sess agent.Session, ap agent.Approval, code agent.ErrorCode, text string) (store.ResolveResult, error) {
	failure, err := agent.NewEvent(agent.EventError, agent.ErrorPayload{Code: code, Message: text})
	if err != nil {
		return store.ResolveResult{}, err
	}
	actor := ActorFrom(claims)
	events, err := approval.EndEvents(ap.ID, agent.ApprovalApproved, agent.StateFailed, actor, failure)
	if err != nil {
		return store.ResolveResult{}, err
	}
	return s.deps.Assistant.Store.ResolveApproval(ctx, ap.ID, store.Resolution{
		State: agent.ApprovalApproved, By: actor, Owner: sess.Principal, Claimed: true, End: agent.StateFailed, Events: events,
	})
}

func (s *Server) clearTaskClaim(ctx context.Context, id uuid.UUID, at time.Time) {
	if err := s.deps.Assistant.Store.ClearClaim(ctx, id, at); err != nil {
		s.deps.Logger.Warn("agent task approval: the claim stays until its lifetime ends", "approval", id, "error", err)
	}
}

// denyTaskPullRequest denies the pull request of a run, ends the run as
// cancelled, and removes the bundle.
func (s *Server) denyTaskPullRequest(ctx context.Context, claims *auth.Claims, sess agent.Session, id uuid.UUID, reason string) (agent.Approval, *ServiceError) {
	res, conflict, err := approval.Deny(ctx, s.deps.Assistant.Store, sess, id, ActorFrom(claims), reason)
	if err != nil {
		return agent.Approval{}, s.assistantStoreFault(err)
	}
	if conflict {
		return agent.Approval{}, &ServiceError{Status: http.StatusConflict, Code: assistantErrBusy, Message: taskClaimed}
	}
	s.deleteBundle(sess.ID)
	return res.Approval, nil
}
