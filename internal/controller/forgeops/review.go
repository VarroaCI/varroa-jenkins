package forgeops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
)

// maxReviewText bounds the body of a review with its line comments as text.
// GitHub refuses a body of more than 65536 characters.
const maxReviewText = 60000

// reviewCutNote replaces the end of a review text that is too long.
const reviewCutNote = "\n\n(The rest of the comments is cut.)"

// Review posts one comment review on a pull request. It tries each credential
// that reads the repository, with the pushing credentials first. A forge 403
// moves to the next credential. A forge that refuses a line comment gets one
// review with each comment as text. Each other error stops the attempt. When the
// forge can have stored the review, the answer is outcome_unknown.
func (o *Ops) Review(ctx context.Context, req forgeapi.ReviewRequest) forgeapi.ReviewReply {
	fail := func(err error) forgeapi.ReviewReply { return forgeapi.ReviewReply{Status: asStatus(err)} }
	if err := validReview(req); err != nil {
		return fail(err)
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
	cands, err := o.candidates(ctx, repo.Host, fr, creds, false)
	if err != nil {
		return fail(err)
	}
	comments := make([]forge.ReviewComment, 0, len(req.Comments))
	for _, c := range req.Comments {
		comments = append(comments, forge.ReviewComment{Path: c.Path, Line: c.Line, Body: c.Body})
	}
	var forbidden []string
	for _, w := range cands {
		rw, ok := w.Client.(forge.ReviewWriter)
		if !ok {
			return fail(replyErr(forgeapi.CodeForgeUnsupported, "forge %q cannot post a review", w.Kind))
		}
		link, err := rw.CreateReview(ctx, fr, req.Number, req.Commit, reviewText(req.Body, nil, req.Footer), comments)
		inline := len(comments) > 0
		if errors.Is(err, forge.ErrConflict) && inline {
			inline = false
			link, err = rw.CreateReview(ctx, fr, req.Number, req.Commit, reviewText(req.Body, req.Comments, req.Footer), nil)
		}
		if errors.Is(err, forge.ErrForbidden) {
			o.logger.Info("forge review write forbidden; trying the next credential", "credential", w.CredentialID, "host", repo.Host)
			forbidden = append(forbidden, w.CredentialID)
			continue
		}
		if errors.Is(err, forge.ErrConflict) {
			return fail(replyErr(forgeapi.CodeInvalidRequest, "the forge refused the review"))
		}
		if forge.OutcomeUnknown(err) {
			return fail(outcomeUnknown(w.CredentialID, "review"))
		}
		if err != nil {
			return fail(forgeFailure(err, w.CredentialID))
		}
		o.logger.Info("forge review posted", "credential", w.CredentialID, "host", repo.Host, "number", req.Number,
			"actor", req.Actor, "session", req.SessionID, "lineComments", inline)
		return forgeapi.ReviewReply{Status: forgeapi.Status{OK: true}, URL: link}
	}
	return fail(forbiddenRefusal(forbidden))
}

// validReview refuses a request that no forge call can serve. No message holds
// the text of the review.
func validReview(req forgeapi.ReviewRequest) error {
	switch {
	case req.Tenant == "":
		return replyErr(forgeapi.CodeInvalidRequest, "tenant is required")
	case req.Number < 1:
		return replyErr(forgeapi.CodeInvalidRequest, "number must be 1 or more")
	case req.Footer == "":
		return replyErr(forgeapi.CodeInvalidRequest, "footer is required")
	case len(req.Body) > forgeapi.MaxReviewBody:
		return replyErr(forgeapi.CodeInvalidRequest, "body is larger than %d bytes", forgeapi.MaxReviewBody)
	case len(req.Comments) > forgeapi.MaxReviewComments:
		return replyErr(forgeapi.CodeInvalidRequest, "a review holds at most %d comments", forgeapi.MaxReviewComments)
	}
	if !forgeurl.IsCommitSHA(req.Commit) {
		return replyErr(forgeapi.CodeInvalidRequest, "commit is not a commit SHA")
	}
	for i, c := range req.Comments {
		if c.Path == "" || c.Line < 1 || len(c.Body) > forgeapi.MaxReviewCommentBody {
			return replyErr(forgeapi.CodeInvalidRequest, "comment %d is not valid", i+1)
		}
	}
	return nil
}

// reviewText joins the body, each comment as text, and the footer. The footer
// always ends the text, so a cut removes text before it.
func reviewText(body string, comments []forgeapi.ReviewComment, footer string) string {
	var b strings.Builder
	b.WriteString(body)
	for _, c := range comments {
		fmt.Fprintf(&b, "\n\n`%s:%d`\n\n%s", c.Path, c.Line, c.Body)
	}
	text := b.String()
	end := "\n\n---\n" + footer
	if limit := maxReviewText - len(end); len(text) > limit {
		n := limit - len(reviewCutNote)
		for n > 0 && !utf8.RuneStart(text[n]) {
			n--
		}
		text = text[:n] + reviewCutNote
	}
	return text + end
}
