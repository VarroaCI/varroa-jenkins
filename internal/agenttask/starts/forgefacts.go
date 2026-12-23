package starts

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

// forgeFactsTimeout bounds the two forge reads of one comment. It stays below
// AckWait, so the redelivery of the message does not overlap the reads.
const forgeFactsTimeout = 20 * time.Second

// writePermissions lists the repository permissions that can start a run by a
// comment.
var writePermissions = []string{"write", "maintain", "admin"}

// ForgeRelay asks the operator of a cluster about a repository.
type ForgeRelay interface {
	Permission(ctx context.Context, cluster string, req forgeapi.PermissionRequest) (forgeapi.PermissionReply, error)
	PullInfo(ctx context.Context, cluster string, req forgeapi.PullInfoRequest) (forgeapi.PullInfoReply, error)
}

// forgeFacts applies the fork rule and the permission rule to a forge request. It
// runs before the lock of the start check. An error is a retry and never a start.
// The returned request holds the commits that the forge reported for a comment.
func (h Handler) forgeFacts(ctx context.Context, r startreq.StartRequest) (startreq.StartRequest, Facts, error) {
	if r.TriggerType != v1alpha1.AgentTaskTriggerForge {
		return r, Facts{}, nil
	}
	in, err := startreq.ReadForgeInputs(r.Inputs)
	if err != nil {
		return r, Facts{}, err
	}
	facts := Facts{}
	switch {
	case in.Event == startreq.EventIssueCommentCreated:
		ctx, cancel := context.WithTimeout(ctx, forgeFactsTimeout)
		defer cancel()
		allowed, detail, err := h.mayStart(ctx, r.Tenant, in)
		if err != nil {
			return r, Facts{}, err
		}
		if !allowed {
			facts.Skip, facts.Detail = agent.SkipNotPermitted, detail
			break
		}
		if in, err = h.readPull(ctx, r.Tenant, in); err != nil {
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

// refusedCodes lists the answers to a permission read that no retry changes. The
// operator refuses a login that is no user name, such as the login of a bot. The
// forge can deny the read to each credential, or the Tenant has no credential.
var refusedCodes = []string{forgeapi.CodeInvalidRequest, forgeapi.CodePermissionUnreadable, forgeapi.CodeNoMatchingCredential}

// mayStart reports whether the author of the comment can write to the repository.
// A permission that no credential can read refuses the start. The detail is then
// the code of the refusal.
func (h Handler) mayStart(ctx context.Context, tenant string, in startreq.ForgeInputs) (allowed bool, detail string, err error) {
	if h.Forge == nil {
		return false, "", errors.New("the forge relay is not configured")
	}
	reply, err := h.Forge.Permission(ctx, h.Cluster, forgeapi.PermissionRequest{Tenant: tenant, Repo: in.Repository, Login: in.Sender, Source: forgeapi.SourceAgentTask})
	if err != nil {
		return false, "", fmt.Errorf("read the permission: %w", err)
	}
	if !reply.OK {
		if slices.Contains(refusedCodes, reply.Code) {
			return false, reply.Code, nil
		}
		return false, "", fmt.Errorf("read the permission: %s: %s", reply.Code, reply.Error)
	}
	return slices.Contains(writePermissions, reply.Permission), "", nil
}

// readPull returns in with the head, the base, and the fork flag of the pull
// request at this time.
func (h Handler) readPull(ctx context.Context, tenant string, in startreq.ForgeInputs) (startreq.ForgeInputs, error) {
	reply, err := h.Forge.PullInfo(ctx, h.Cluster, forgeapi.PullInfoRequest{Tenant: tenant, Repo: in.Repository, Number: in.Number})
	if err != nil {
		return in, fmt.Errorf("read the pull request: %w", err)
	}
	if !reply.OK {
		return in, fmt.Errorf("read the pull request: %s: %s", reply.Code, reply.Error)
	}
	if reply.HeadSHA == "" {
		return in, errors.New("read the pull request: the forge reported no head commit")
	}
	in.HeadSHA, in.HeadRef, in.BaseSHA, in.BaseRef, in.Fork = reply.HeadSHA, reply.HeadRef, reply.BaseSHA, reply.BaseRef, reply.Fork
	return in, nil
}
