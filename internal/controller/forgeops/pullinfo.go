package forgeops

import (
	"context"

	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
)

// PullInfo reports the commits and the branches of one pull request. It uses the
// first tenant credential that can read the repository.
func (o *Ops) PullInfo(ctx context.Context, req forgeapi.PullInfoRequest) forgeapi.PullInfoReply {
	fail := func(err error) forgeapi.PullInfoReply { return forgeapi.PullInfoReply{Status: asStatus(err)} }
	if req.Tenant == "" {
		return fail(replyErr(forgeapi.CodeInvalidRequest, "tenant is required"))
	}
	if req.Number < 1 {
		return fail(replyErr(forgeapi.CodeInvalidRequest, "number must be 1 or more"))
	}
	repo, err := forgeurl.NormalizeRepoURL(req.Repo)
	if err != nil {
		return fail(replyErr(forgeapi.CodeRepoURLInvalid, "%v", err))
	}
	creds, err := o.chooseCredential(ctx, req.Tenant, repo.Host)
	if err != nil {
		return fail(err)
	}
	fr := forge.Repo{Owner: repo.Owner, Name: repo.Name}
	w, err := o.pickReader(ctx, repo.Host, fr, creds)
	if err != nil {
		return fail(err)
	}
	reader, ok := w.Client.(forge.PullReader)
	if !ok {
		return fail(replyErr(forgeapi.CodeForgeUnsupported, "forge %q cannot report a pull request", w.Kind))
	}
	info, err := reader.PullRequest(ctx, fr, req.Number)
	if err != nil {
		return fail(forgeFailure(err, w.CredentialID))
	}
	target, ok, err := w.Client.BranchHead(ctx, fr, info.BaseRef)
	if err != nil {
		return fail(forgeFailure(err, w.CredentialID))
	}
	if !ok {
		return fail(replyErr(forgeapi.CodeNotFound, "the base branch %q does not exist", info.BaseRef))
	}
	return forgeapi.PullInfoReply{
		Status: forgeapi.Status{OK: true},
		State:  info.State, URL: info.URL, TargetSHA: target,
		HeadSHA: info.HeadSHA, HeadRef: info.HeadRef,
		BaseSHA: info.BaseSHA, BaseRef: info.BaseRef,
		Fork: info.Fork,
	}
}
