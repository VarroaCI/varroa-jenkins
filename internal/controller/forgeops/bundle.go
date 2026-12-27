package forgeops

import (
	"cmp"
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskbundle"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller/agenttasks"
	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
)

// BundleChecker checks the bundle of a run and can push its head. It also merges the
// target branch into the branch of a pull request.
type BundleChecker interface {
	Check(ctx context.Context, src agenttasks.BundleSource, then func(push agenttasks.PushBundle) error) (forgeapi.BundleCheckReply, error)
	Update(ctx context.Context, src agenttasks.UpdateSource) (result, head string, err error)
	MergeCheck(ctx context.Context, src agenttasks.MergeSource) (string, error)
	HoldsCommit(ctx context.Context, src agenttasks.CommitSource) (bool, error)
}

// BundleCheck checks the bundle of a run with a credential that can read the
// repository. It changes nothing on the forge.
func (o *Ops) BundleCheck(ctx context.Context, req forgeapi.BundleCheckRequest) forgeapi.BundleCheckReply {
	fail := func(err error) forgeapi.BundleCheckReply {
		return forgeapi.BundleCheckReply{Status: o.bundleStatus(err, req.Tenant, req.RunID)}
	}
	repo, err := o.bundleTenant(ctx, req.Tenant, req.TenantUID, req.Repo, req.RunID, req.Fork)
	if err != nil {
		return fail(err)
	}
	creds, err := o.chooseCredential(ctx, req.Tenant, repo.Host)
	if err != nil {
		return fail(err)
	}
	w, err := o.pickReader(ctx, repo.Host, forge.Repo{Owner: repo.Owner, Name: repo.Name}, creds)
	if err != nil {
		return fail(err)
	}
	reply, err := o.Bundles.Check(ctx, agenttasks.BundleSource{
		RunID: req.RunID, SHA256: req.SHA256, BaseCommit: req.BaseCommit, Target: req.Target, Repo: repo, Auth: gitAuth(w.credential),
	}, nil)
	if err != nil {
		return fail(err)
	}
	return reply
}

// bundlePullRequest checks the bundle again, pushes its head to the branch of the
// run, and opens a draft pull request. Each step finds the result of an earlier
// call, so a repeat after a lost answer makes no second branch and no second pull
// request.
func (o *Ops) bundlePullRequest(ctx context.Context, req forgeapi.PullRequestRequest) forgeapi.PullRequestReply {
	if req.Number != 0 {
		return o.followUpPush(ctx, req)
	}
	b := req.Bundle
	fail := func(err error) forgeapi.PullRequestReply {
		return forgeapi.PullRequestReply{Status: o.bundleStatus(err, req.Tenant, b.RunID)}
	}
	repo, err := o.bundleTenant(ctx, req.Tenant, b.TenantUID, req.Repo, b.RunID, b.Fork)
	if err != nil {
		return fail(err)
	}
	branch := taskbundle.Branch(req.Task, b.RunID)
	rules := []error{forgeurl.ValidateBranch(branch), forgeurl.ValidateTitle(req.Title), forgeurl.ValidateBody(req.Body)}
	if req.Base != "" {
		rules = append(rules, forgeurl.ValidateBranch(req.Base))
	}
	if req.Task == "" || strings.Contains(req.Task, "/") || !forgeurl.IsCommitSHA(b.Head) {
		rules = append(rules, errors.New("the task and the head commit are required"))
	}
	if err := firstRuleError(rules...); err != nil {
		return fail(replyErr(forgeapi.CodeInvalidRequest, "%v", err))
	}
	creds, err := o.chooseCredential(ctx, req.Tenant, repo.Host)
	if err != nil {
		return fail(err)
	}
	fr := forge.Repo{Owner: repo.Owner, Name: repo.Name}
	w, err := o.pickWriter(ctx, repo.Host, fr, creds)
	if err != nil {
		return fail(err)
	}
	finder, finds := w.Client.(forge.PullFinder)
	opener, opens := w.Client.(forge.DraftOpener)
	if !finds || !opens {
		return fail(replyErr(forgeapi.CodeForgeUnsupported, "forge %q cannot open a draft pull request", w.Kind))
	}
	_, err = o.Bundles.Check(ctx, agenttasks.BundleSource{
		RunID: b.RunID, SHA256: b.SHA256, BaseCommit: b.BaseCommit, Head: b.Head, Repo: repo, Auth: gitAuth(w.credential),
	}, func(push agenttasks.PushBundle) error {
		return push(ctx, agenttasks.PushTarget{
			Branch:  branch,
			Confirm: func(ctx context.Context) error { return o.sameTenant(ctx, req.Tenant, b.TenantUID) },
		})
	})
	if err != nil {
		return fail(err)
	}
	number, url, found, err := finder.OpenPullByHead(ctx, fr, branch)
	if err != nil {
		return fail(forgeFailure(err, w.CredentialID))
	}
	base := cmp.Or(req.Base, w.Info.DefaultBranch)
	if !found {
		body := strings.TrimSpace(req.Body + "\n\nOpened by the Varroa task " + req.Task + ", run " + b.RunID + ".")
		number, url, err = opener.OpenDraftPullRequest(ctx, fr, base, branch, req.Title, body)
		if errors.Is(err, forge.ErrConflict) {
			return fail(replyErr(forgeapi.CodeInvalidRequest,
				"the forge refused the draft pull request into %q; check the branch, and check that the repository supports draft pull requests", base))
		}
		if err != nil {
			return fail(forgeFailure(err, w.CredentialID))
		}
	}
	reply := forgeapi.PullRequestReply{Status: forgeapi.Status{OK: true}, URL: url, Number: number, Base: base, Head: b.Head}
	if o.PullRequestOpened != nil {
		o.PullRequestOpened(req, reply)
	}
	return reply
}

// bundleTenant tests the fork flag and the Tenant object of the run before any
// credential is read. The operator holds no record of a run, so the flag comes from
// the caller, which reads it from the snapshot of the run.
func (o *Ops) bundleTenant(ctx context.Context, tenant, uid, repoURL, runID string, fork bool) (forgeurl.RepoURL, error) {
	if o.Bundles == nil {
		return forgeurl.RepoURL{}, replyErr(forgeapi.CodeInvalidRequest, "agent tasks are off")
	}
	if fork {
		return forgeurl.RepoURL{}, replyErr(forgeapi.CodeForkRun, "a run for a fork opens no pull request")
	}
	if id, err := uuid.Parse(runID); err != nil || id.String() != runID {
		return forgeurl.RepoURL{}, replyErr(forgeapi.CodeInvalidRequest, "the run id is not valid")
	}
	repo, err := forgeurl.NormalizeRepoURL(repoURL)
	if err != nil {
		return repo, replyErr(forgeapi.CodeRepoURLInvalid, "%v", err)
	}
	return repo, o.sameTenant(ctx, tenant, uid)
}

func (o *Ops) sameTenant(ctx context.Context, tenant, uid string) error {
	same, err := agenttasks.SameTenant(ctx, o.store, tenant, types.UID(uid))
	if err != nil {
		return err
	}
	if !same {
		return replyErr(forgeapi.CodeTenantChanged, "the tenant of the run does not exist any more")
	}
	return nil
}

// gitAuth is the credential for a git command. The result must not go into a log
// line or a reply.
func gitAuth(c Credential) agenttasks.Auth {
	return agenttasks.Auth{User: c.User, Token: c.Token.Reveal()}
}

// bundleStatus maps an error of a bundle step. The text of a git command goes to
// the log only.
func (o *Ops) bundleStatus(err error, tenant, run string) forgeapi.Status {
	var refusal *agenttasks.Refusal
	var reply *replyError
	switch {
	case errors.As(err, &reply):
	case errors.As(err, &refusal):
		return forgeapi.Status{Code: refusal.Code, Error: refusal.Message}
	case errors.Is(err, bus.ErrObjectNotFound):
		return forgeapi.Status{Code: forgeapi.CodeBundleGone, Error: "the bundle of the run is gone"}
	default:
		o.logger.Warn("agent task bundle failed", "tenant", tenant, "run", run, "error", err)
		if errors.Is(err, agenttasks.ErrForge) {
			return forgeapi.Status{Code: forgeapi.CodeForgeUnreachable, Error: "git did not reach the forge, or the forge refused the request"}
		}
		return forgeapi.Status{Code: forgeapi.CodeInternal, Error: "the operator could not check the bundle; its log holds the cause"}
	}
	return asStatus(err)
}
