// Package approval holds the one approval of an agent task run: the draft pull
// request of its commits. The supervisor creates it, and the BFF resolves it.
package approval

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

// Tool is the tool name of the approval. No tool host serves it for a run.
const Tool = "open_pull_request"

// ToolUpdate is the tool name of the approval of a follow-up. A list of approvals thus
// tells a new pull request from new commits.
const ToolUpdate = "update_pull_request"

// ToolOf returns the tool name of the approval of a run.
func ToolOf(snap snapshot.Snapshot) string {
	if snap.IsFollowUp() {
		return ToolUpdate
	}
	return Tool
}

// Arguments is what a person sees before the decision. The push uses only the
// title, the body, the hash, and the head. Each other value comes from the
// snapshot of the run.
type Arguments struct {
	Repo string `json:"repo"`
	// Base is the target branch. Empty means the default branch.
	Base       string                  `json:"base"`
	Branch     string                  `json:"branch"`
	Title      string                  `json:"title,omitempty"`
	Body       string                  `json:"body,omitempty"`
	SHA256     string                  `json:"sha256"`
	Head       string                  `json:"head"`
	Commits    []forgeapi.BundleCommit `json:"commits"`
	Files      []string                `json:"files"`
	Insertions int                     `json:"insertions"`
	Deletions  int                     `json:"deletions"`
	// PullRequestNumber and PullRequestURL name the pull request of a follow-up.
	PullRequestNumber int    `json:"pullRequestNumber,omitempty"`
	PullRequestURL    string `json:"pullRequestUrl,omitempty"`
	// Conflicts names the files that git could not merge. Files holds them too.
	Conflicts []string `json:"conflicts,omitempty"`
}

// Read decodes the arguments of the approval of a run. A first run accepts only Tool,
// and a follow-up accepts only ToolUpdate.
func Read(a agent.Approval, snap snapshot.Snapshot) (Arguments, error) {
	var out Arguments
	if a.Tool != ToolOf(snap) {
		return out, fmt.Errorf("the approval %s is not for a pull request", a.ID)
	}
	if err := json.Unmarshal(a.Arguments, &out); err != nil {
		return out, fmt.Errorf("decode the approval %s: %w", a.ID, err)
	}
	return out, nil
}

// Base returns the target branch that the task sets.
func Base(snap snapshot.Snapshot) string {
	if snap.Outputs.PullRequest == nil {
		return ""
	}
	return snap.Outputs.PullRequest.Base
}

// PushRequest builds the request that pushes the bundle of a run.
func PushRequest(run uuid.UUID, snap snapshot.Snapshot, a Arguments) forgeapi.PullRequestRequest {
	req := forgeapi.PullRequestRequest{
		Tenant: snap.Tenant, Base: Base(snap), Task: snap.Task.Name, Title: a.Title, Body: a.Body,
		Bundle: &forgeapi.BundleRef{
			RunID: run.String(), SHA256: a.SHA256, Head: a.Head, BaseCommit: snap.BaseCommit, TenantUID: string(snap.TenantUID), Fork: snap.Fork,
		},
	}
	if snap.Workspace != nil {
		req.Repo = snap.Workspace.Repository
	}
	if snap.IsFollowUp() {
		p := snap.PullRequest
		req.Title, req.Body = "", ""
		req.Number, req.URL, req.OpenedBy, req.Base, req.Target = p.Number, p.URL, p.OpenedBy, p.Base, p.TargetHead
	}
	return req
}

// Pushed returns the record of a run after its push. An operator of an earlier version
// answers no base branch, and the base of the task then counts.
func Pushed(run uuid.UUID, snap snapshot.Snapshot, a Arguments, reply forgeapi.PullRequestReply) agent.PullRequest {
	if snap.IsFollowUp() {
		rec := *snap.PullRequest
		rec.Head = a.Head
		return rec
	}
	return agent.PullRequest{
		Repository: a.Repo, Number: reply.Number, URL: reply.URL, Branch: a.Branch, Base: cmp.Or(reply.Base, a.Base),
		OpenedBy: run.String(), Head: a.Head,
	}
}

// Resolver is the part of the session store that Deny uses.
type Resolver interface {
	ResolveApproval(ctx context.Context, id uuid.UUID, r store.Resolution) (store.ResolveResult, error)
}

// Deny denies the approval of a run and ends the run as cancelled in one write.
// It answers conflict when another caller holds the claim or resolved it.
func Deny(ctx context.Context, st Resolver, sess agent.Session, id uuid.UUID, by, reason string) (res store.ResolveResult, conflict bool, err error) {
	events, err := EndEvents(id, agent.ApprovalDenied, agent.StateCancelled, by)
	if err != nil {
		return res, false, err
	}
	res, err = st.ResolveApproval(ctx, id, store.Resolution{
		State: agent.ApprovalDenied, By: by, Reason: reason, Owner: sess.Principal, End: agent.StateCancelled, Events: events,
	})
	if errors.Is(err, store.ErrConflict) {
		return res, true, nil
	}
	return res, false, err
}

// EndEvents returns the events of a decision that ends the run. The events of
// extra go between the decision and the done event.
func EndEvents(id uuid.UUID, state agent.ApprovalState, end agent.SessionState, by string, extra ...agent.EventInput) ([]agent.EventInput, error) {
	resolved, err := agent.NewEvent(agent.EventApprovalResolved, agent.ApprovalResolvedPayload{ApprovalID: id.String(), State: state, ResolvedBy: by})
	if err != nil {
		return nil, err
	}
	done, err := agent.NewEvent(agent.EventDone, agent.DonePayload{State: end})
	if err != nil {
		return nil, err
	}
	return append(append([]agent.EventInput{resolved}, extra...), done), nil
}
