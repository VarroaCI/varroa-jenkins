package starts

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/followup"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

// forgeFactsTimeout bounds all forge reads of one request. It stays below
// AckWait, so the redelivery of the message does not overlap the reads.
const forgeFactsTimeout = 20 * time.Second

// ForgeRelay asks the operator of a cluster about a repository.
type ForgeRelay interface {
	Permission(ctx context.Context, cluster string, req forgeapi.PermissionRequest) (forgeapi.PermissionReply, error)
	PullInfo(ctx context.Context, cluster string, req forgeapi.PullInfoRequest) (forgeapi.PullInfoReply, error)
	ReviewInfo(ctx context.Context, cluster string, req forgeapi.ReviewInfoRequest) (forgeapi.ReviewInfoReply, error)
}

// facts reads what the start check needs before its lock. An error is a retry and never
// a start. The returned request holds the commits that the forge reported for a comment.
func (h Handler) facts(ctx context.Context, r startreq.StartRequest) (startreq.StartRequest, Facts, error) {
	switch {
	case r.Cause == agent.CauseChangesRequested:
		facts, err := h.review(ctx, r)
		return r, facts, err
	case r.TriggerType == v1alpha1.AgentTaskTriggerForge:
		return h.forgeFacts(ctx, r)
	case r.PullRequest > 0:
		facts, err := h.FollowUps.byHand(ctx, r)
		return r, facts, err
	}
	return r, Facts{}, nil
}

// forgeFacts applies the fork rule and the permission rule to a forge request.
func (h Handler) forgeFacts(ctx context.Context, r startreq.StartRequest) (startreq.StartRequest, Facts, error) {
	in, err := startreq.ReadForgeInputs(r.Inputs)
	if err != nil {
		return r, Facts{}, err
	}
	t, tenantUID, err := h.FollowUps.task(r)
	if err != nil {
		return r, Facts{}, err
	}
	facts := Facts{Cause: r.Cause}
	if t != nil && in.Number > 0 && followup.SameRepository(t, in.Repository) {
		facts.PullRequest = in.Number
	}
	switch {
	case in.Event == startreq.EventIssueCommentCreated:
		ctx, cancel := context.WithTimeout(ctx, forgeFactsTimeout)
		defer cancel()
		if in, err = h.comment(ctx, r.Tenant, t, tenantUID, in, &facts); err != nil {
			return r, Facts{}, err
		}
		if r.Inputs, err = in.Map(); err != nil {
			return r, Facts{}, err
		}
	case strings.HasPrefix(in.Event, "pull_request."):
		if in.Fork {
			facts.Skip = agent.SkipFork
		}
	case in.Event != startreq.EventPush:
		return r, Facts{}, errors.New("the forge event is not known")
	}
	facts.Fork = in.Fork
	facts.Forge = &snapshot.ForgeContext{
		Forge: in.Forge, Repository: in.Repository, Event: in.Event, Number: in.Number,
		HeadSHA: in.HeadSHA, HeadRef: in.HeadRef, BaseSHA: in.BaseSHA, BaseRef: in.BaseRef, Sender: in.Sender,
	}
	return r, facts, nil
}

// review reads the record, the permission of the reviewer, the pull request, and the text
// of a review. A review of a pull request that is not of the task is dropped.
func (h Handler) review(ctx context.Context, r startreq.StartRequest) (Facts, error) {
	t, tenantUID, err := h.FollowUps.task(r)
	if err != nil {
		return Facts{}, err
	}
	if t == nil || t.Spec.Workspace == nil || r.Review == nil {
		return Facts{}, errDrop
	}
	row, found, err := h.FollowUps.record(ctx, t, tenantUID, t.Spec.Workspace.Repository, r.PullRequest)
	if err != nil {
		return Facts{}, err
	}
	if !found || !followup.HasCause(t, r.Cause) {
		return Facts{}, errDrop
	}
	ctx, cancel := context.WithTimeout(ctx, forgeFactsTimeout)
	defer cancel()
	repo := row.Record.Repository
	allowed, detail, err := h.mayStart(ctx, r.Tenant, startreq.ForgeInputs{Repository: repo, Sender: r.Review.Reviewer})
	if err != nil {
		return Facts{}, err
	}
	if !allowed {
		return Facts{Cause: r.Cause, PullRequest: r.PullRequest, Skip: agent.SkipNotPermitted, Detail: detail}, nil
	}
	facts, ok, err := h.FollowUps.AutomaticFacts(ctx, t, tenantUID, row, r.Cause)
	if err != nil {
		return Facts{}, err
	}
	if !ok {
		return Facts{}, errDrop
	}
	review := &snapshot.Review{Author: r.Review.Reviewer, Body: r.Review.Body}
	reply, err := h.FollowUps.Forge.ReviewInfo(ctx, h.FollowUps.Cluster, forgeapi.ReviewInfoRequest{
		Tenant: r.Tenant, Repo: repo, Number: r.PullRequest, ID: r.Review.ID, Reviewer: r.Review.Reviewer,
	})
	switch {
	case err != nil:
		return Facts{}, fmt.Errorf("read the review: %w", err)
	case reply.OK:
		review.Body, review.URL, review.Comments, review.Truncated = reply.Body, reply.URL, reply.Comments, reply.Truncated
	case reply.Code != forgeapi.CodeNotFound:
		return Facts{}, fmt.Errorf("read the review: %s: %s", reply.Code, reply.Error)
	}
	facts.Event = &snapshot.FollowUpEvent{Review: review}
	return facts, nil
}

// comment reads the record, the permission of the author, and the pull request of a
// comment. t is nil when the start check drops the request.
func (h Handler) comment(ctx context.Context, tenant string, t *v1alpha1.AgentTask, tenantUID types.UID, in startreq.ForgeInputs, facts *Facts) (startreq.ForgeInputs, error) {
	if t == nil {
		return in, nil
	}
	row, found, err := h.FollowUps.record(ctx, t, tenantUID, in.Repository, in.Number)
	if err != nil {
		return in, err
	}
	allowed, detail, err := h.mayStart(ctx, tenant, in)
	if err != nil {
		return in, err
	}
	if !allowed {
		facts.Skip, facts.Detail = agent.SkipNotPermitted, detail
		if found {
			facts.Cause = cmp.Or(facts.Cause, agent.CauseRequest)
		}
		return in, nil
	}
	pull, err := h.FollowUps.pull(ctx, tenant, in.Repository, in.Number)
	if err != nil {
		return in, err
	}
	in.HeadSHA, in.HeadRef, in.BaseSHA, in.BaseRef, in.Fork = pull.HeadSHA, pull.HeadRef, pull.BaseSHA, pull.BaseRef, pull.Fork
	if found {
		if facts.FollowUp, found = followUpOf(row, pull); found {
			facts.Cause = cmp.Or(facts.Cause, agent.CauseRequest)
			return in, nil
		}
	}
	// A run of another task made the branch, or this task has no record of it. A second
	// pull request into the branch of a pull request helps no person.
	taskBranch := facts.PullRequest > 0 && !pull.Fork && t.Spec.Outputs.PullRequest != nil && followup.IsTaskBranch(pull.HeadRef)
	if facts.Cause != "" || taskBranch {
		facts.Skip = agent.SkipNotOwnPullRequest
		return in, nil
	}
	if pull.HeadSHA == "" {
		return in, errors.New("read the pull request: the forge has no such pull request")
	}
	return in, nil
}

// refusedCodes lists the answers to a permission read that no retry changes. The
// operator refuses a login that is no user name, such as the login of a bot. The
// forge can deny the read to each credential, or the Tenant has no credential.
var refusedCodes = []string{forgeapi.CodeInvalidRequest, forgeapi.CodePermissionUnreadable, forgeapi.CodeNoMatchingCredential}

// mayStart reports whether the author of the comment can write to the repository.
// A permission that no credential can read refuses the start. The detail is then
// the code of the refusal.
func (h Handler) mayStart(ctx context.Context, tenant string, in startreq.ForgeInputs) (allowed bool, detail string, err error) {
	if h.FollowUps.Forge == nil {
		return false, "", errors.New("the forge relay is not configured")
	}
	reply, err := h.FollowUps.Forge.Permission(ctx, h.FollowUps.Cluster, forgeapi.PermissionRequest{Tenant: tenant, Repo: in.Repository, Login: in.Sender})
	if err != nil {
		return false, "", fmt.Errorf("read the permission: %w", err)
	}
	if !reply.OK {
		if slices.Contains(refusedCodes, reply.Code) {
			return false, reply.Code, nil
		}
		return false, "", fmt.Errorf("read the permission: %s: %s", reply.Code, reply.Error)
	}
	return reply.CanWrite(), "", nil
}
