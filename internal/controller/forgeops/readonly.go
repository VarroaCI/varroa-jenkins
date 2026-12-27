package forgeops

import (
	"context"
	"errors"
	"fmt"

	"github.com/varroaci/varroa-jenkins/internal/controller/agenttasks"
	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
)

// ErrNoReadOnlyCredential means that no credential of the Tenant reads the files of the
// repository now and is proven to write none. The forge can refuse a read-only
// credential that exists, for example an expired one.
var ErrNoReadOnlyCredential = errors.New("the tenant has no working read-only credential for the repository")

// ErrInvalidBase means that the repository URL or the ref names no commit. A
// retry of the same request gives the same answer.
var ErrInvalidBase = errors.New("the workspace names no commit")

// ResolveBase returns the commit that a ref of the repository names now. An
// empty ref means the default branch. It reads with a read-only credential of
// the Tenant. An error that is not ErrNoReadOnlyCredential or ErrInvalidBase
// can be absent in a later call.
func (o *Ops) ResolveBase(ctx context.Context, tenant, repoURL, ref string) (commit string, err error) {
	if ref != "" {
		if err := forgeurl.ValidateRevision(ref); err != nil {
			return "", fmt.Errorf("%w: %w", ErrInvalidBase, err)
		}
	}
	w, repo, err := o.readOnly(ctx, tenant, repoURL)
	if err != nil {
		return "", err
	}
	if ref == "" {
		ref = w.Info.DefaultBranch
	}
	commit, err = w.Client.Resolve(ctx, repo, ref)
	switch {
	case errors.Is(err, forge.ErrNotFound), errors.Is(err, forge.ErrConflict):
		// GitHub answers 422 for a revision that it does not know.
		return "", fmt.Errorf("%w: the repository has no revision %q", ErrInvalidBase, ref)
	case err != nil:
		return "", forgeFailure(err, w.CredentialID)
	}
	return commit, nil
}

// ResolveTrusted answers commit when the full ref of the repository holds it now, as its
// head or as an ancestor. It never answers another commit. ErrInvalidBase means that the
// ref does not hold the commit, or that git cannot read the repository inside its limits.
// The other errors have the meaning of ResolveBase.
func (o *Ops) ResolveTrusted(ctx context.Context, tenant, repoURL, ref, commit string) (string, error) {
	if o.Bundles == nil {
		return "", errors.New("the operator has no git runner")
	}
	// The error text reaches the run, so it repeats no value of the request.
	if !forgeurl.IsFullRef(ref) || !forgeurl.IsCommitSHA(commit) {
		return "", fmt.Errorf("%w: the revision of the build is not valid", ErrInvalidBase)
	}
	w, _, err := o.readOnly(ctx, tenant, repoURL)
	if err != nil {
		return "", err
	}
	u, err := forgeurl.NormalizeRepoURL(repoURL)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidBase, err)
	}
	held, err := o.Bundles.HoldsCommit(ctx, agenttasks.CommitSource{
		Repo: u, Auth: gitAuth(w.credential), Ref: ref, Commit: commit,
	})
	var refusal *agenttasks.Refusal
	switch {
	case errors.As(err, &refusal):
		return "", fmt.Errorf("%w: %s", ErrInvalidBase, refusal.Message)
	// The output of git can name the ref of the request, so no text of it leaves here.
	case errors.Is(err, agenttasks.ErrForge):
		return "", fmt.Errorf("read the ref of the build: %w", agenttasks.ErrForge)
	case err != nil:
		return "", errors.New("read the ref of the build: git did not complete")
	case !held:
		return "", fmt.Errorf("%w: the ref of the build does not hold its commit", ErrInvalidBase)
	}
	return commit, nil
}

// ReadOnlyToken returns the user name and the token of the read-only credential
// for the repository. The user name is empty for a secretText credential. This
// function is the only path of a token value out of this package. The caller
// must not log or store the token.
func (o *Ops) ReadOnlyToken(ctx context.Context, tenant, repoURL string) (user, token string, err error) {
	w, _, err := o.readOnly(ctx, tenant, repoURL)
	if err != nil {
		return "", "", err
	}
	return w.credential.User, w.credential.Token.Reveal(), nil
}

// readOnly picks the read-only credential of the Tenant for a repository.
func (o *Ops) readOnly(ctx context.Context, tenant, repoURL string) (writer, forge.Repo, error) {
	u, err := forgeurl.NormalizeRepoURL(repoURL)
	if err != nil {
		return writer{}, forge.Repo{}, fmt.Errorf("%w: %w", ErrInvalidBase, err)
	}
	creds, err := o.chooseCredential(ctx, tenant, u.Host)
	if asStatus(err).Code == forgeapi.CodeNoMatchingCredential {
		return writer{}, forge.Repo{}, ErrNoReadOnlyCredential
	}
	if err != nil {
		return writer{}, forge.Repo{}, err
	}
	repo := forge.Repo{Owner: u.Owner, Name: u.Name}
	w, err := o.pickCredential(ctx, u.Host, repo, creds, modeReadOnly)
	if asStatus(err).Code == forgeapi.CodeForgeUnsupported {
		return writer{}, forge.Repo{}, fmt.Errorf("%w: the host %q is not a supported forge", ErrInvalidBase, u.Host)
	}
	return w, repo, err
}
