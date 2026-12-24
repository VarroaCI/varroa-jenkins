package forgeops

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskbundle"
	"github.com/varroaci/varroa-jenkins/internal/controller/agenttasks"
	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
)

// followUpPush checks the bundle again and pushes its head to the branch of the open
// pull request. It opens no pull request, and it never makes a branch.
func (o *Ops) followUpPush(ctx context.Context, req forgeapi.PullRequestRequest) forgeapi.PullRequestReply {
	b := req.Bundle
	fail := func(err error) forgeapi.PullRequestReply {
		return forgeapi.PullRequestReply{Status: o.bundleStatus(err, req.Tenant, b.RunID)}
	}
	repo, err := o.bundleTenant(ctx, req.Tenant, b.TenantUID, req.Repo, b.RunID, b.Fork)
	if err != nil {
		return fail(err)
	}
	if !forgeurl.IsCommitSHA(b.Head) || !forgeurl.IsCommitSHA(b.BaseCommit) || !forgeurl.IsCommitSHA(req.Target) {
		return fail(replyErr(forgeapi.CodeInvalidRequest, "the head, the start head, and the target head are required"))
	}
	w, to, err := o.followUpTarget(ctx, repo, followUpRef{
		tenant: req.Tenant, tenantUID: b.TenantUID, task: req.Task, openedBy: req.OpenedBy, number: req.Number,
		base: req.Base, start: b.BaseCommit,
	})
	if err != nil {
		return fail(err)
	}
	checked, err := o.Bundles.Check(ctx, agenttasks.BundleSource{
		RunID: b.RunID, SHA256: b.SHA256, BaseCommit: b.BaseCommit, Target: req.Target, Head: b.Head, Repo: repo, Auth: gitAuth(w.credential),
	}, func(push agenttasks.PushBundle) error { return push(ctx, to) })
	if err != nil {
		return fail(err)
	}
	o.updated(PullRequestUpdate{
		Tenant: req.Tenant, Task: req.Task, RunID: b.RunID, Number: req.Number, URL: req.URL, Commits: len(checked.Commits),
	})
	return forgeapi.PullRequestReply{Status: forgeapi.Status{OK: true}, URL: req.URL, Number: req.Number, Base: req.Base, Head: b.Head}
}

// PullUpdate merges the target branch into the branch of a pull request and pushes the
// merge commit. A merge with a conflict pushes nothing.
func (o *Ops) PullUpdate(ctx context.Context, req forgeapi.PullUpdateRequest) forgeapi.PullUpdateReply {
	fail := func(err error) forgeapi.PullUpdateReply {
		return forgeapi.PullUpdateReply{Status: o.bundleStatus(err, req.Tenant, req.RunID)}
	}
	repo, err := o.bundleTenant(ctx, req.Tenant, req.TenantUID, req.Repo, req.RunID, false)
	if err != nil {
		return fail(err)
	}
	if !forgeurl.IsCommitSHA(req.Start) || !forgeurl.IsCommitSHA(req.Target) || req.StartedAt.IsZero() {
		return fail(replyErr(forgeapi.CodeInvalidRequest, "the start head, the target head, and the start time are required"))
	}
	w, to, err := o.followUpTarget(ctx, repo, followUpRef{
		tenant: req.Tenant, tenantUID: req.TenantUID, task: req.Task, openedBy: req.OpenedBy, number: req.Number,
		base: req.Base, start: req.Start,
	})
	if err != nil {
		return fail(err)
	}
	result, head, err := o.Bundles.Update(ctx, agenttasks.UpdateSource{
		Repo: repo, Auth: gitAuth(w.credential), Start: req.Start, Target: req.Target,
		Task: req.Task, RunID: req.RunID, StartedAt: req.StartedAt, To: to,
	})
	if err != nil {
		return fail(err)
	}
	if result == forgeapi.MergePushed {
		o.updated(PullRequestUpdate{
			Tenant: req.Tenant, Task: req.Task, RunID: req.RunID, Number: req.Number, URL: req.URL, MergedBase: req.Base,
		})
	}
	return forgeapi.PullUpdateReply{Status: forgeapi.Status{OK: true}, Result: result, Head: head}
}

// PullRequestUpdate is one push to the branch of an open pull request. MergedBase is
// the target branch of an update, and it is empty for a push of the commits of a run.
type PullRequestUpdate struct {
	Tenant, Task, RunID, URL, MergedBase string
	Number, Commits                      int
}

func (o *Ops) updated(u PullRequestUpdate) {
	if o.PullRequestUpdated != nil {
		o.PullRequestUpdated(u)
	}
}

type followUpRef struct {
	tenant, tenantUID, task, openedBy, base, start string
	number                                         int
}

// followUpTarget tests the names of a follow-up, picks the credential, and returns the
// push target.
func (o *Ops) followUpTarget(ctx context.Context, repo forgeurl.RepoURL, f followUpRef) (writer, agenttasks.PushTarget, error) {
	var none agenttasks.PushTarget
	branch := taskbundle.Branch(f.task, f.openedBy)
	rules := []error{forgeurl.ValidateBranch(branch), forgeurl.ValidateBranch(f.base)}
	if id, err := uuid.Parse(f.openedBy); err != nil || id.String() != f.openedBy {
		rules = append(rules, errors.New("the id of the first run is not valid"))
	}
	if f.task == "" || strings.Contains(f.task, "/") || f.number < 1 {
		rules = append(rules, errors.New("the task and the number are required"))
	}
	if err := firstRuleError(rules...); err != nil {
		return writer{}, none, replyErr(forgeapi.CodeInvalidRequest, "%v", err)
	}
	creds, err := o.chooseCredential(ctx, f.tenant, repo.Host)
	if err != nil {
		return writer{}, none, err
	}
	fr := forge.Repo{Owner: repo.Owner, Name: repo.Name}
	w, err := o.pickWriter(ctx, repo.Host, fr, creds)
	if err != nil {
		return writer{}, none, err
	}
	reader, ok := w.Client.(forge.PullReader)
	if !ok {
		return writer{}, none, replyErr(forgeapi.CodeForgeUnsupported, "forge %q cannot report a pull request", w.Kind)
	}
	return w, agenttasks.PushTarget{
		Branch: branch, From: f.start, Base: f.base,
		Confirm: func(ctx context.Context) error { return o.sameTenant(ctx, f.tenant, f.tenantUID) },
		Pull: func(ctx context.Context) (forge.PullInfo, error) {
			info, err := reader.PullRequest(ctx, fr, f.number)
			if err != nil {
				return info, forgeFailure(err, w.CredentialID)
			}
			return info, nil
		},
	}, nil
}
