package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// taskMarkTimeout bounds the store call that clears the review mark. The call
// runs also after the caller went away.
const taskMarkTimeout = 5 * time.Second

// The limits of one run for each output that has no other bound. The recorder
// keeps one note for each session, and the mark ReportReviewed admits one review.
const (
	taskMaxIssues   = 10
	taskMaxWebhooks = 50
)

// codeOutputLimit is the stable code of a call above the limit of its output.
const codeOutputLimit = "output_limit"

// errTaskTenant answers an output call of a task that names another Tenant.
var errTaskTenant = &ServiceError{Status: http.StatusForbidden, Message: "an agent task writes for its own tenant only"}

// taskCall is the run behind an output call of a task: its row, its snapshot,
// and the Tenant object that both belong to.
type taskCall struct {
	sess   agent.Session
	snap   snapshot.Snapshot
	tenant *v1alpha1.Tenant
}

// agentTaskCaller reports whether the call holds the session token of an agent
// task run. The services of the output tools must read no TenantAgent for it: the
// task has a role on its Tenant, so the TenantAgent path would admit it with the
// output settings of the Tenant agent.
func agentTaskCaller(ctx context.Context) bool {
	c, ok := auth.CredentialFrom(ctx)
	return ok && c.Kind == auth.CredentialAgentTask
}

// callerTask returns the run of a task caller. The row must be running, and the
// accepted task and the Tenant must be the objects of the snapshot. A read that
// fails answers 503, so the caller can try again.
func (s *Server) callerTask(ctx context.Context) (taskCall, *ServiceError) {
	refuse := func(text string) (taskCall, *ServiceError) {
		return taskCall{}, &ServiceError{Status: http.StatusForbidden, Message: text}
	}
	sid, ok := auth.AgentSessionFrom(ctx)
	if !agentTaskCaller(ctx) || !ok || s.deps.TaskRun == nil {
		return refuse("only a run of an agent task can call this tool")
	}
	sess, snap, err := s.deps.TaskRun(ctx, sid)
	if err != nil {
		return taskCall{}, errSessionUnavailable
	}
	if sess.State != agent.StateRunning {
		return refuse("the run is not running")
	}
	in, serr := s.agentTaskInput()
	if serr != nil {
		return taskCall{}, serr
	}
	t, ok := taskaccept.Resolve(in, snap.Tenant, snap.Task.Name)
	if !ok || t.UID != snap.Task.UID {
		return refuse("the agent task of this run is deleted or not accepted")
	}
	tenant := taskaccept.TenantOf(in, t)
	if !snapshot.SameTenant(snap, tenant) {
		return refuse("the tenant of this run is deleted")
	}
	return taskCall{sess: sess, snap: snap, tenant: tenant}, nil
}

// taskOutput returns the run of a task caller that declares an output. tenant is
// the tenant argument of the call, and it may be empty. The snapshot of the start
// decides, so a later edit of the task changes no running session.
func (s *Server) taskOutput(ctx context.Context, tenant string, declared func(v1alpha1.AgentTaskOutputs) bool) (taskCall, *ServiceError) {
	call, serr := s.callerTask(ctx)
	if serr != nil {
		return taskCall{}, serr
	}
	if call.snap.Probe || !declared(call.snap.Outputs) {
		return taskCall{}, &ServiceError{Status: http.StatusForbidden, Message: "the agent task of this run does not declare this output"}
	}
	if tenant != "" && tenant != call.snap.Tenant {
		return taskCall{}, errTaskTenant
	}
	return call, nil
}

// openTaskIssue opens an issue with the repository, the forge, and the labels of
// the snapshot. The caller checks the limits of a.
func (s *Server) openTaskIssue(ctx context.Context, claims *auth.Claims, a OpenIssueArgs) (forgeapi.IssueReply, TenantTag, *ServiceError) {
	call, serr := s.taskOutput(ctx, a.Tenant, func(o v1alpha1.AgentTaskOutputs) bool { return o.Issues != nil })
	if serr != nil {
		return forgeapi.IssueReply{}, TenantTag{}, serr
	}
	out := call.snap.Outputs.Issues
	for _, l := range a.Labels {
		if !slices.Contains(out.Labels, l) {
			return forgeapi.IssueReply{}, TenantTag{}, &ServiceError{Status: http.StatusBadRequest, Message: fmt.Sprintf("label %q is not a label of this agent task", l)}
		}
	}
	if serr := s.takeOutputSlot(ctx, call.sess, agent.OutputIssues, taskMaxIssues); serr != nil {
		return forgeapi.IssueReply{}, TenantTag{}, serr
	}
	reply, tag, unknown, serr := s.relayIssue(ctx, forgeapi.IssueRequest{
		Tenant: call.snap.Tenant, Source: forgeapi.SourceAgentTask,
		Repo: out.Repo, Forge: out.Forge, Labels: out.Labels,
		Title: a.Title, Body: a.Body, Actor: ActorFrom(claims), SessionID: call.sess.ID.String(),
	})
	if serr != nil && !unknown {
		s.returnOutputSlot(ctx, call.sess, agent.OutputIssues)
	}
	return reply, tag, serr
}

// takeOutputSlot counts one call of a limited output on the row of the run. A
// call above the limit is refused before anything is sent.
func (s *Server) takeOutputSlot(ctx context.Context, sess agent.Session, output string, limit int64) *ServiceError {
	taken, err := s.deps.Assistant.Store.TakeOutputSlot(ctx, sess.ID, output, limit)
	switch {
	case errors.Is(err, store.ErrConflict):
		return &ServiceError{Status: http.StatusConflict, Message: "the run is not running"}
	case err != nil:
		return s.assistantStoreFault(err)
	case !taken:
		return &ServiceError{Status: http.StatusTooManyRequests, Message: fmt.Sprintf("%s: a run can create at most %d %s. Nothing was sent. Do not call again.", codeOutputLimit, limit, output)}
	}
	return nil
}

// returnOutputSlot gives back the slot of a call that created nothing for sure.
// The slot of a call with an unknown result stays used.
func (s *Server) returnOutputSlot(ctx context.Context, sess agent.Session, output string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), taskMarkTimeout)
	defer cancel()
	if err := s.deps.Assistant.Store.ReturnOutputSlot(ctx, sess.ID, output); err != nil {
		s.deps.Logger.Warn("agent task output: the slot stays used", "run", sess.ID, "output", output, "error", err)
	}
}

// sendTaskWebhook queues one message of a run to the webhook of its Tenant. The
// caller checks the limits of a.
func (s *Server) sendTaskWebhook(ctx context.Context, claims *auth.Claims, a SendWebhookArgs) (string, TenantTag, *ServiceError) {
	call, serr := s.taskOutput(ctx, a.Tenant, func(o v1alpha1.AgentTaskOutputs) bool { return o.Webhook })
	if serr != nil {
		return "", TenantTag{}, serr
	}
	if !declaresWebhook(call.tenant) {
		return "", TenantTag{}, errNoTenantWebhook
	}
	refs, serr := s.resolveTenantTenants(ctx, claims, call.snap.Tenant)
	if fault := resolveFault(serr); fault != nil {
		return "", TenantTag{}, fault
	}
	if serr != nil || len(refs) == 0 {
		return "", TenantTag{}, &ServiceError{Status: http.StatusNotFound, Message: "tenant not found"}
	}
	if serr := s.takeOutputSlot(ctx, call.sess, agent.OutputWebhooks, taskMaxWebhooks); serr != nil {
		return "", TenantTag{}, serr
	}
	id, tag, unknown, serr := s.enqueueWebhook(ctx, recordstore.TenantAgentWebhookRequest{
		Event: recordstore.WebhookEventAgentTask, Cluster: refs[0].Cluster, Tenant: call.snap.Tenant,
		SessionID: call.sess.ID.String(), Principal: claims.Subject, Body: a.Body,
	}, true)
	if serr != nil && !unknown {
		s.returnOutputSlot(ctx, call.sess, agent.OutputWebhooks)
	}
	return id, tag, serr
}

// PostReviewArgs holds the text of one review.
type PostReviewArgs struct {
	Body     string
	Comments []forgeapi.ReviewComment
}

func (a PostReviewArgs) refusal() string {
	switch {
	case a.Body == "" && len(a.Comments) == 0:
		return "a review needs a body or a comment"
	case len(a.Body) > forgeapi.MaxReviewBody:
		return fmt.Sprintf("body can hold at most %d bytes", forgeapi.MaxReviewBody)
	case len(a.Comments) > forgeapi.MaxReviewComments:
		return fmt.Sprintf("a review can hold at most %d comments", forgeapi.MaxReviewComments)
	}
	for i, c := range a.Comments {
		if err := forgeurl.ValidateFilePath(c.Path); err != nil {
			return fmt.Sprintf("comment %d: %v", i+1, err)
		}
		if c.Line < 1 || c.Body == "" || len(c.Body) > forgeapi.MaxReviewCommentBody {
			return fmt.Sprintf("comment %d needs a line of 1 or more and a body of 1 to %d bytes", i+1, forgeapi.MaxReviewCommentBody)
		}
	}
	return ""
}

// PostReview serves the post_review tool. It posts one comment review to the pull
// request that started the run. The repository, the number, and the commit come
// from the snapshot. The mark in the report of the run admits one review.
func (s *Server) PostReview(ctx context.Context, claims *auth.Claims, a PostReviewArgs) (forgeapi.ReviewReply, TenantTag, *ServiceError) {
	fail := func(status int, text string) (forgeapi.ReviewReply, TenantTag, *ServiceError) {
		return forgeapi.ReviewReply{}, TenantTag{}, &ServiceError{Status: status, Message: text}
	}
	if s.deps.ForgeRelay == nil || s.deps.Assistant == nil || s.deps.Assistant.Store == nil {
		return fail(http.StatusServiceUnavailable, "the review relay is not configured")
	}
	call, serr := s.taskOutput(ctx, "", func(o v1alpha1.AgentTaskOutputs) bool { return o.Review })
	if serr != nil {
		return forgeapi.ReviewReply{}, TenantTag{}, serr
	}
	f := call.snap.Forge
	if f == nil || f.Number < 1 || f.HeadSHA == "" {
		return fail(http.StatusConflict, "no pull request started this run, so it cannot post a review")
	}
	if text := a.refusal(); text != "" {
		return fail(http.StatusBadRequest, text)
	}
	st, id := s.deps.Assistant.Store, call.sess.ID
	first, err := st.MarkOnce(ctx, id, agent.ReportReviewed)
	switch {
	case errors.Is(err, store.ErrConflict):
		return fail(http.StatusConflict, "the run is not running")
	case err != nil:
		return forgeapi.ReviewReply{}, TenantTag{}, s.assistantStoreFault(err)
	case !first:
		return fail(http.StatusConflict, "this run already posted its review")
	}
	reply, err := s.deps.ForgeRelay.Review(ctx, s.tenantAgentCluster(), forgeapi.ReviewRequest{
		Tenant: call.snap.Tenant, Repo: f.Repository, Number: f.Number, Commit: f.HeadSHA,
		Body: a.Body, Comments: a.Comments, Actor: ActorFrom(claims), SessionID: id.String(),
		Footer: fmt.Sprintf("Posted by the Varroa task %s, run %s.", call.snap.Task.Name, id),
	})
	switch {
	case err == nil && reply.OK:
		return reply, storedTenantTag(call.snap.Tenant, call.snap.Tenant), nil
	case err == nil && reply.Code == forgeapi.CodeOutcomeUnknown:
		// The mark stays, for the same reason as after a timeout.
		return fail(forgeCodeStatus(reply.Code), reply.Code+": "+reply.Error)
	case err == nil:
		s.clearReviewMark(ctx, call.sess)
		return fail(forgeCodeStatus(reply.Code), reply.Code+": "+reply.Error)
	case isOperatorUnavailable(err):
		s.clearReviewMark(ctx, call.sess)
		return fail(http.StatusServiceUnavailable, codeOperatorUnavailable+": no operator received the review. No review was posted. Call again.")
	}
	// The operator can have the request, so the review can exist. The mark stays,
	// because a second call could post a second review.
	s.deps.Logger.Warn("agent task review: no answer of the operator", "run", id, "error", err)
	return fail(http.StatusGatewayTimeout, codeOperatorTimeout+": the operator did not answer in time. The review can exist, so this run cannot post another one.")
}

// clearReviewMark lets the run post its review again. It runs after a sure refusal
// and after a request that no operator received, never after an unknown result.
func (s *Server) clearReviewMark(ctx context.Context, sess agent.Session) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), taskMarkTimeout)
	defer cancel()
	if err := s.deps.Assistant.Store.SetTaskContext(ctx, sess.ID, []string{agent.CtxReport, agent.ReportReviewed}, nil); err != nil {
		s.deps.Logger.Warn("agent task review: the mark stays set", "run", sess.ID, "error", err)
	}
}
