package forgeops

import (
	"context"
	"strings"

	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
)

// ReviewInfo reads one review that requests changes, with the first tenant credential
// that can read the repository.
func (o *Ops) ReviewInfo(ctx context.Context, req forgeapi.ReviewInfoRequest) forgeapi.ReviewInfoReply {
	fail := func(err error) forgeapi.ReviewInfoReply { return forgeapi.ReviewInfoReply{Status: asStatus(err)} }
	if req.Tenant == "" || req.Number < 1 || req.ID < 0 || req.Reviewer == "" {
		return fail(replyErr(forgeapi.CodeInvalidRequest, "the tenant, the number, and the reviewer are required"))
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
	reader, ok := w.Client.(forge.ReviewReader)
	if !ok {
		return fail(replyErr(forgeapi.CodeForgeUnsupported, "forge %q cannot report a review", w.Kind))
	}
	// One comment more than the bound shows that the review has more.
	review, err := reader.Review(ctx, fr, req.Number, req.ID, req.Reviewer, forgeapi.MaxReviewInfoComments+1)
	if err != nil {
		return fail(forgeFailure(err, w.CredentialID))
	}
	return boundReview(review)
}

// boundReview cuts the text of a review. The body comes first.
func boundReview(review forge.Review) forgeapi.ReviewInfoReply {
	out := forgeapi.ReviewInfoReply{Status: forgeapi.Status{OK: true}, Author: review.Reviewer, URL: review.URL}
	left := forgeapi.MaxReviewInfoBytes
	cut := func(text string) string {
		if len(text) > left {
			text, out.Truncated = strings.ToValidUTF8(text[:left], ""), true
		}
		left -= len(text)
		return text
	}
	out.Body = cut(review.Body)
	for i, c := range review.Comments {
		if i == forgeapi.MaxReviewInfoComments || left == 0 {
			out.Truncated = true
			break
		}
		out.Comments = append(out.Comments, forgeapi.ReviewComment{Path: cut(c.Path), Line: c.Line, Body: cut(c.Body)})
	}
	return out
}
