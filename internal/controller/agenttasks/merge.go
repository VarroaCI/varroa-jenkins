package agenttasks

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
)

const (
	repoDir    = "repo"
	historyDir = "history"
)

// merged is the merge of the target head into the start head. tree is empty when
// there is not exactly one merge base. After a conflict, tree holds what git could
// merge, and conflicts names each file in conflict.
type merged struct {
	result    string // forgeapi.MergeClean, MergeUpToDate, or MergeConflict
	tree      string
	conflicts []string
}

// merge merges two commits of the forge with no checkout. The repository repo must
// hold both commits. It needs no other object of the bundle, so an error of a
// local command is never the fault of the bundle.
func (r *checkout) merge(ctx context.Context, start, target string) (merged, error) {
	base, err := r.mergeBase(ctx, start, target)
	switch {
	case err != nil:
		return merged{}, err
	case base == target:
		return merged{result: forgeapi.MergeUpToDate}, nil
	case base == "":
		return merged{result: forgeapi.MergeConflict}, nil
	}
	if _, err := r.small().remote(ctx, "fetch", "--quiet", "--depth=1", "--no-tags", "--no-recurse-submodules", r.url, base); err != nil {
		return merged{}, fmt.Errorf("fetch the merge base: %w", err)
	}
	// A bare repository reads no attributes of its own, so the option names the
	// commit that holds them.
	out, err := r.localIn(ctx, repoDir, "--attr-source="+start, "merge-tree", "--write-tree", "--name-only", "-z", "--no-messages",
		"--merge-base="+base, start, target)
	result := forgeapi.MergeClean
	if exitCode(err) == 1 {
		result, err = forgeapi.MergeConflict, nil
	}
	if err != nil {
		return merged{}, fmt.Errorf("merge the target: %w", tooLarge(err))
	}
	tree, names, _ := strings.Cut(string(out), "\x00")
	m := merged{result: result, tree: tree}
	for name := range strings.SplitSeq(strings.TrimSuffix(names, "\x00"), "\x00") {
		if name != "" {
			m.conflicts = append(m.conflicts, name)
		}
	}
	return m, nil
}

// mergeBase returns the one merge base, or an empty string for each other number.
func (r *checkout) mergeBase(ctx context.Context, start, target string) (string, error) {
	defer os.RemoveAll(filepath.Join(r.dir, historyDir)) //nolint:errcheck // The work directory goes away with the check.
	if err := r.history(ctx, start, target); err != nil {
		return "", err
	}
	out, err := r.localIn(ctx, historyDir, "merge-base", "--all", start, target)
	if exitCode(err) == 1 {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("find the merge base: %w", tooLarge(err))
	}
	bases := strings.Fields(string(out))
	if len(bases) != 1 {
		return "", nil
	}
	return bases[0], nil
}

// history makes a second bare repository with each commit that the heads reach, and
// with no file. It is not the repository repo, because a promisor remote there lets
// a later command ask the forge for each absent object.
func (r *checkout) history(ctx context.Context, heads ...string) error {
	if err := r.makeRepo(ctx, historyDir); err != nil {
		return err
	}
	if _, err := r.localIn(ctx, historyDir, "remote", "add", "forge", r.url); err != nil {
		return err
	}
	args := append([]string{"fetch", "--quiet", "--filter=tree:0", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", "forge"}, heads...)
	if _, err := r.small().remoteIn(ctx, historyDir, args...); err != nil {
		return fmt.Errorf("fetch the history: %w", err)
	}
	return nil
}

// small returns the checkout with the file bound of a merge.
func (r *checkout) small() *checkout {
	c := *r
	c.git.maxRepoFile = cmp.Or(r.git.maxMergeFile, gitMaxMergeFile)
	return &c
}

// isAncestor reports whether the commit a is an ancestor of the commit b.
func (r *checkout) isAncestor(ctx context.Context, dir, a, b string) (bool, error) {
	_, err := r.localIn(ctx, dir, "merge-base", "--is-ancestor", a, b)
	if exitCode(err) == 1 {
		return false, nil
	}
	return err == nil, err
}

func exitCode(err error) int {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	return 0
}

// tooLarge names the bound that a command over commits of the forge reached.
func tooLarge(err error) error {
	if errors.Is(err, errGitBound) || errors.Is(err, errGitOutput) {
		return refuse(forgeapi.CodeRepositoryTooLarge, "the repository is too large: git cannot merge two commits of it inside its limits of memory, disk, and time")
	}
	return err
}

// UpdateSource names one merge of the target branch into the branch of a pull
// request. Start and Target are the heads that the run recorded at its start.
type UpdateSource struct {
	Repo          forgeurl.RepoURL
	Auth          Auth
	Start, Target string
	Task, RunID   string
	// StartedAt is the time of the merge commit, so each repeat makes the same commit.
	StartedAt time.Time
	To        PushTarget
}

// MergeSource names the two heads of a merge check.
type MergeSource struct {
	Repo          forgeurl.RepoURL
	Auth          Auth
	Start, Target string
}

// MergeCheck answers the result of the merge of the two heads and pushes nothing. The
// checks of one replica use at most one bundle slot, so a push does not wait for them.
func (b *Bundles) MergeCheck(ctx context.Context, src MergeSource) (string, error) {
	select {
	case b.mergeSlot <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-b.mergeSlot }()
	r, release, err := b.open(ctx, src.Repo, src.Auth)
	if err != nil {
		return "", err
	}
	defer release()
	m, err := b.mergeHeads(ctx, r, src.Start, src.Target)
	return m.result, err
}

// CommitSource names a commit that a full ref of the repository must hold.
type CommitSource struct {
	Repo        forgeurl.RepoURL
	Auth        Auth
	Ref, Commit string
}

// heldRef is the name of the fetched ref in the repository historyDir.
const heldRef = "refs/varroa/held"

// HoldsCommit reports whether the commit is the head of the ref or an ancestor of it. An
// unknown ref holds no commit. It uses the slot of the merge checks, and it pushes nothing.
func (b *Bundles) HoldsCommit(ctx context.Context, src CommitSource) (bool, error) {
	if !forgeurl.IsFullRef(src.Ref) || !forgeurl.IsCommitSHA(src.Commit) {
		return false, nil
	}
	select {
	case b.mergeSlot <- struct{}{}:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	defer func() { <-b.mergeSlot }()
	r, release, err := b.open(ctx, src.Repo, src.Auth)
	if err != nil {
		return false, err
	}
	defer release()
	if err := b.reach(ctx, r); err != nil {
		return false, err
	}
	if err := r.makeRepo(ctx, historyDir); err != nil {
		return false, err
	}
	return r.holds(ctx, src.Ref, src.Commit)
}

func (r *checkout) holds(ctx context.Context, ref, commit string) (bool, error) {
	small := r.small()
	// ls-remote answers 2 for a ref that the forge does not have. A fetch gives one exit
	// code for that and for a forge that does not answer.
	if _, err := small.remoteIn(ctx, historyDir, "ls-remote", "--quiet", "--exit-code", r.url, ref); err != nil {
		if exitCode(err) == 2 {
			return false, nil
		}
		return false, fmt.Errorf("find the ref: %w", err)
	}
	if _, err := r.localIn(ctx, historyDir, "remote", "add", "forge", r.url); err != nil {
		return false, err
	}
	if _, err := small.remoteIn(ctx, historyDir, "fetch", "--quiet", "--filter=tree:0", "--no-tags", "--no-write-fetch-head",
		"--no-recurse-submodules", "forge", "+"+ref+":"+heldRef); err != nil {
		return false, fmt.Errorf("fetch the ref: %w", err)
	}
	// merge-base fails for a commit that is absent, so this command finds an absent one first.
	if _, err := r.localIn(ctx, historyDir, "cat-file", "-e", commit); err != nil {
		if exitCode(err) == 0 || errors.Is(err, errGitBound) {
			return false, fmt.Errorf("find the commit: %w", tooLarge(err))
		}
		return false, nil
	}
	held, err := r.isAncestor(ctx, historyDir, commit, heldRef)
	return held, tooLarge(err)
}

func (b *Bundles) mergeHeads(ctx context.Context, r *checkout, start, target string) (merged, error) {
	if err := b.reach(ctx, r); err != nil {
		return merged{}, err
	}
	if err := r.makeRepo(ctx, repoDir); err != nil {
		return merged{}, err
	}
	if err := r.fetchCommits(ctx, start, target); err != nil {
		return merged{}, err
	}
	return r.merge(ctx, start, target)
}

// Update merges the target head into the start head and pushes the merge commit. The
// result is forgeapi.MergePushed with the pushed head, or another result and no push.
func (b *Bundles) Update(ctx context.Context, src UpdateSource) (result, head string, err error) {
	r, release, err := b.open(ctx, src.Repo, src.Auth)
	if err != nil {
		return "", "", err
	}
	defer release()
	m, err := b.mergeHeads(ctx, r, src.Start, src.Target)
	if err != nil || m.result != forgeapi.MergeClean {
		return m.result, "", err
	}
	at := "@" + strconv.FormatInt(src.StartedAt.Unix(), 10) + " +0000"
	author := *r
	author.git.env = []string{
		"GIT_AUTHOR_NAME=Varroa", "GIT_AUTHOR_EMAIL=noreply@varroa.dev", "GIT_AUTHOR_DATE=" + at,
		"GIT_COMMITTER_NAME=Varroa", "GIT_COMMITTER_EMAIL=noreply@varroa.dev", "GIT_COMMITTER_DATE=" + at,
	}
	out, err := author.localIn(ctx, repoDir, "commit-tree", m.tree, "-p", src.Start, "-p", src.Target,
		"-m", fmt.Sprintf("Merge branch '%s' into %s", src.To.Base, src.To.Branch),
		"-m", fmt.Sprintf("Made by the Varroa task %s, run %s.", src.Task, src.RunID))
	if err != nil {
		return "", "", fmt.Errorf("make the merge commit: %w", tooLarge(err))
	}
	head = strings.TrimSpace(string(out))
	if err := r.push(ctx, head, src.To); err != nil {
		return "", "", err
	}
	return forgeapi.MergePushed, head, nil
}
