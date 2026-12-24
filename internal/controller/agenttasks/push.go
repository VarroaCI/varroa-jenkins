package agenttasks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

// PushTarget is the branch that a push creates or moves.
type PushTarget struct {
	Branch string
	// Confirm runs directly before the push, and its error stops the push.
	Confirm func(context.Context) error
	// From is the commit that the branch must have. Empty creates a new branch, and
	// Base and Pull are then not used.
	From string
	// Base is the branch into which the pull request must go.
	Base string
	// Pull reads the pull request of the branch.
	Pull func(context.Context) (forge.PullInfo, error)
}

// push creates or moves the branch of a run. A branch that already holds the head is
// the result of an earlier push.
func (r *checkout) push(ctx context.Context, head string, to PushTarget) error {
	if to.From == "" {
		return r.create(ctx, head, to)
	}
	return r.move(ctx, head, to)
}

// create makes the branch at the checked head. A branch at another head is refused.
//
// The empty lease lets the forge accept the push only when the branch does not
// exist. A push with no lease moves a branch whose head is an ancestor.
func (r *checkout) create(ctx context.Context, head string, to PushTarget) error {
	at, err := r.branchHead(ctx, to.Branch)
	switch {
	case err != nil:
		return err
	case at == head:
		return nil
	case at != "":
		return refuse(forgeapi.CodeBranchExists, "the branch %q exists with another head", to.Branch)
	}
	if err := to.Confirm(ctx); err != nil {
		return err
	}
	return r.pushWithLease(ctx, head, to)
}

// move moves the branch of an open pull request from to.From to head.
func (r *checkout) move(ctx context.Context, head string, to PushTarget) error {
	if landed, err := r.landed(ctx, head, to); landed || err != nil {
		return err
	}
	pull, err := to.Pull(ctx)
	switch {
	case err != nil:
		return err
	case pull.State != forge.PullOpen:
		return refuse(forgeapi.CodePullRequestClosed, "the pull request is %s", pull.State)
	case pull.BaseRef != to.Base:
		return refuse(forgeapi.CodeBaseChanged, "the pull request goes into another branch than at the start of the run")
	case pull.Fork || pull.HeadRef != to.Branch:
		return refuse(forgeapi.CodeBranchGone, "the pull request comes from another branch")
	}
	if err := to.Confirm(ctx); err != nil {
		return err
	}
	follows, err := r.isAncestor(ctx, repoDir, to.From, head)
	if err != nil {
		return unreadable(err)
	}
	if !follows {
		return refuse(forgeapi.CodeBundleHistory, "the commits do not start at the head of the pull request")
	}
	pushed := r.pushWithLease(ctx, head, to)
	if pushed == nil {
		return nil
	}
	// A person can push between the first read and this push. The second read names it.
	landed, err := r.landed(ctx, head, to)
	var refusal *Refusal
	if landed || errors.As(err, &refusal) {
		return err
	}
	return pushed
}

// landed reports whether the branch already holds head. It is false when the branch
// is still at to.From, and a refusal for each other state of the branch.
func (r *checkout) landed(ctx context.Context, head string, to PushTarget) (bool, error) {
	at, err := r.branchHead(ctx, to.Branch)
	switch {
	case err != nil:
		return false, err
	case at == head:
		return true, nil
	case at == to.From:
		return false, nil
	case at == "":
		pull, err := to.Pull(ctx)
		if err != nil {
			return false, err
		}
		if pull.HeadSHA == head {
			return true, nil
		}
		return false, refuse(forgeapi.CodeBranchGone, "the branch %q does not exist any more", to.Branch)
	}
	// No push follows, and the work volume must hold the history.
	if err := os.RemoveAll(filepath.Join(r.dir, repoDir)); err != nil {
		return false, fmt.Errorf("remove the repository: %w", err)
	}
	if err := r.history(ctx, at); err != nil {
		return false, err
	}
	moved := refuse(forgeapi.CodeBranchMoved, "another person or tool changed the branch %q during the run", to.Branch)
	if _, err := r.localIn(ctx, historyDir, "cat-file", "-e", head+"^{commit}"); err != nil {
		if exitCode(err) == 0 || errors.Is(err, errGitHost) || errors.Is(err, errGitBound) {
			return false, err
		}
		return false, moved
	}
	holds, err := r.isAncestor(ctx, historyDir, head, at)
	if err != nil {
		return false, err
	}
	if !holds {
		return false, moved
	}
	return true, nil
}

// branchHead returns the commit of a branch on the forge, or an empty string.
func (r *checkout) branchHead(ctx context.Context, branch string) (string, error) {
	ref := "refs/heads/" + branch
	out, err := r.remote(ctx, "ls-remote", "--refs", r.url, ref)
	if err != nil {
		return "", fmt.Errorf("read the branch: %w", err)
	}
	for line := range strings.Lines(string(out)) {
		// The pattern also matches a longer name that ends with ref.
		if sha, name, _ := strings.Cut(strings.TrimSpace(line), "\t"); name == ref {
			return sha, nil
		}
	}
	return "", nil
}

func (r *checkout) pushWithLease(ctx context.Context, head string, to PushTarget) error {
	ref := "refs/heads/" + to.Branch
	if _, err := r.remote(ctx, "push", "--quiet", "--no-verify", "--no-follow-tags", "--no-signed", "--recurse-submodules=no",
		"--force-with-lease="+ref+":"+to.From, r.url, head+":"+ref); err != nil {
		return fmt.Errorf("push the branch: %w", err)
	}
	return nil
}
