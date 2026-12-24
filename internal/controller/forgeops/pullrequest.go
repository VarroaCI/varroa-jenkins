package forgeops

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
)

// CleanupTimeout bounds the branch delete after a failed write. It runs on
// a fresh context, so a spent request deadline does not skip the delete.
const CleanupTimeout = 15 * time.Second

// PullRequest opens one pull request: a new branch from the base head, one
// commit per file, and the pull request. A failure after the branch exists
// deletes the branch once. It tries each pushing credential in id order. A
// forge 403 on a write deletes the branch, then moves to the next credential.
// A forge rate limit is not a 403. It deletes the branch and stops the attempt.
// A failed delete stops the attempt. A request with a bundle takes
// bundlePullRequest, which never deletes a branch.
func (o *Ops) PullRequest(ctx context.Context, req forgeapi.PullRequestRequest) forgeapi.PullRequestReply {
	fail := func(err error) forgeapi.PullRequestReply { return forgeapi.PullRequestReply{Status: asStatus(err)} }
	if req.Tenant == "" {
		return fail(replyErr(forgeapi.CodeInvalidRequest, "tenant is required"))
	}
	if req.Bundle != nil {
		return o.bundlePullRequest(ctx, req)
	}
	repo, err := forgeurl.NormalizeRepoURL(req.Repo)
	if err != nil {
		return fail(replyErr(forgeapi.CodeRepoURLInvalid, "%v", err))
	}
	if err := firstRuleError(
		forgeurl.ValidateBranch(req.Branch),
		forgeurl.ValidateTitle(req.Title),
		forgeurl.ValidateRelayBody(req.Body),
		forgeurl.ValidateCommitMessage(req.CommitMessage),
		forgeurl.ValidateFiles(toRuleFiles(req.Files)),
	); err != nil {
		return fail(replyErr(forgeapi.CodeInvalidRequest, "%v", err))
	}
	creds, err := o.chooseCredential(ctx, req.Tenant, repo.Host)
	if err != nil {
		return fail(err)
	}
	fr := forge.Repo{Owner: repo.Owner, Name: repo.Name}
	cands, err := o.candidates(ctx, repo.Host, fr, creds, true)
	if err != nil {
		return fail(err)
	}
	var forbidden []string
	for _, w := range cands {
		rep, next := o.pullRequestWith(ctx, w, fr, req)
		if !next {
			return rep
		}
		o.logger.Info("forge pull request forbidden; trying the next credential", "credential", w.CredentialID, "host", repo.Host)
		forbidden = append(forbidden, w.CredentialID)
	}
	return fail(forbiddenRefusal(forbidden))
}

// pullRequestWith opens the pull request with credential w. The bool is true
// only when the forge refused a call with 403 and the branch does not exist, so
// the next credential may try. Every other outcome returns the reply and false.
func (o *Ops) pullRequestWith(ctx context.Context, w writer, fr forge.Repo, req forgeapi.PullRequestRequest) (forgeapi.PullRequestReply, bool) {
	fail := func(err error) (forgeapi.PullRequestReply, bool) {
		return forgeapi.PullRequestReply{Status: asStatus(err)}, false
	}
	base := w.Info.DefaultBranch
	baseSHA, ok, err := w.Client.BranchHead(ctx, fr, base)
	if errors.Is(err, forge.ErrForbidden) {
		// A token with no right to the files can come first. No branch exists yet.
		return forgeapi.PullRequestReply{}, true
	}
	if err != nil {
		return fail(forgeFailure(err, w.CredentialID))
	}
	if !ok {
		return fail(replyErr(forgeapi.CodeNotFound, "base branch %q has no commit", base))
	}
	if req.BaseRevision != "" && baseSHA != req.BaseRevision {
		return fail(replyErr(forgeapi.CodeProposalBaseMoved, "base branch %q moved after the check", base))
	}
	if req.Branch == base {
		return fail(replyErr(forgeapi.CodeProposalBranchExists, "the branch %q is the base branch", req.Branch))
	}
	_, exists, err := w.Client.BranchHead(ctx, fr, req.Branch)
	if err != nil {
		return fail(forgeFailure(err, w.CredentialID))
	}
	if exists {
		return fail(replyErr(forgeapi.CodeProposalBranchExists, "branch %q already exists. Delete the branch or merge its pull request.", req.Branch))
	}
	// No branch exists yet, so a failure here needs no cleanup.
	if err := w.Client.CreateBranch(ctx, fr, req.Branch, baseSHA); err != nil {
		if errors.Is(err, forge.ErrConflict) {
			return fail(replyErr(forgeapi.CodeProposalBranchExists, "branch %q already exists", req.Branch))
		}
		if errors.Is(err, forge.ErrForbidden) {
			return forgeapi.PullRequestReply{}, true
		}
		return fail(forgeFailure(err, w.CredentialID))
	}
	for _, f := range req.Files {
		if err := w.Client.PutFile(ctx, fr, req.Branch, f.Path, []byte(f.Content), req.CommitMessage); err != nil {
			if errors.Is(err, forge.ErrConflict) {
				rep, _ := o.cleanup(ctx, w, fr, req.Branch, replyErr(forgeapi.CodeInvalidRequest, "path %q conflicts with a directory", f.Path))
				return rep, false
			}
			return o.cleanupForbidden(ctx, w, fr, req.Branch, err)
		}
	}
	pr, err := w.Client.OpenPullRequest(ctx, fr, base, req.Branch, req.Title, req.Body)
	if err != nil {
		if errors.Is(err, forge.ErrConflict) {
			// A pull request may already use this head. Deleting the branch would
			// close it, so the branch stays.
			return fail(replyErr(forgeapi.CodeProposalBranchExists, "a pull request for branch %q already exists", req.Branch))
		}
		return o.cleanupForbidden(ctx, w, fr, req.Branch, err)
	}
	return forgeapi.PullRequestReply{Status: forgeapi.Status{OK: true}, URL: pr.URL, Number: pr.Number}, false
}

// cleanupForbidden deletes the branch after a failed write. The bool is true
// when the write was a forge 403 and the delete succeeded.
func (o *Ops) cleanupForbidden(ctx context.Context, w writer, fr forge.Repo, branch string, err error) (forgeapi.PullRequestReply, bool) {
	rep, deleted := o.cleanup(ctx, w, fr, branch, forgeFailure(err, w.CredentialID))
	return rep, deleted && errors.Is(err, forge.ErrForbidden)
}

// cleanup deletes the branch once and returns the reply for the first error.
// The bool is true when the delete succeeded.
func (o *Ops) cleanup(ctx context.Context, w writer, fr forge.Repo, branch string, first error) (forgeapi.PullRequestReply, bool) {
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), CleanupTimeout)
	defer cancel()
	st := asStatus(first)
	if err := w.Client.DeleteBranch(dctx, fr, branch); err != nil {
		o.logger.Warn("forge branch cleanup failed", "branch", branch, "credential", w.CredentialID, "error", err)
		st.Error += fmt.Sprintf("; the branch %q was not deleted, delete it by hand", branch)
		return forgeapi.PullRequestReply{Status: st}, false
	}
	return forgeapi.PullRequestReply{Status: st}, true
}

// toRuleFiles converts the wire files to the rule type.
func toRuleFiles(files []forgeapi.File) []forgeurl.File {
	out := make([]forgeurl.File, 0, len(files))
	for _, f := range files {
		out = append(out, forgeurl.File{Path: f.Path, Content: f.Content})
	}
	return out
}

// firstRuleError returns the first non-nil error of errs.
func firstRuleError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
