package forgeops

import (
	"context"

	"github.com/varroaci/varroa-jenkins/internal/controller/agenttasks"
	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
)

// MergeCheck reports whether git can merge the target head into the head of a pull
// request. It reads with a credential that can read the repository (pickReader), and
// pushes nothing.
func (o *Ops) MergeCheck(ctx context.Context, req forgeapi.MergeCheckRequest) forgeapi.MergeCheckReply {
	fail := func(err error) forgeapi.MergeCheckReply {
		return forgeapi.MergeCheckReply{Status: o.bundleStatus(err, req.Tenant, "")}
	}
	if o.Bundles == nil {
		return fail(replyErr(forgeapi.CodeInvalidRequest, "agent tasks are off"))
	}
	if !forgeurl.IsCommitSHA(req.Head) || !forgeurl.IsCommitSHA(req.Target) {
		return fail(replyErr(forgeapi.CodeInvalidRequest, "the head and the target head are required"))
	}
	repo, err := forgeurl.NormalizeRepoURL(req.Repo)
	if err != nil {
		return fail(replyErr(forgeapi.CodeRepoURLInvalid, "%v", err))
	}
	if err := o.sameTenant(ctx, req.Tenant, req.TenantUID); err != nil {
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
	result, err := o.Bundles.MergeCheck(ctx, agenttasks.MergeSource{Repo: repo, Auth: gitAuth(w.credential), Start: req.Head, Target: req.Target})
	if err != nil {
		return fail(err)
	}
	return forgeapi.MergeCheckReply{Status: forgeapi.Status{OK: true}, Result: result}
}
