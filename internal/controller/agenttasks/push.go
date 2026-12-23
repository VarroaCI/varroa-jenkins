package agenttasks

import (
	"context"
	"fmt"
	"strings"

	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

// push makes the branch at the checked head. A branch that exists at that head is
// the result of an earlier push, and a branch at another head is refused.
//
// The empty lease lets the forge accept the push only when the branch does not
// exist. A push with no lease moves a branch whose head is an ancestor.
func (r *checkout) push(ctx context.Context, head, branch string, confirm func(context.Context) error) error {
	ref := "refs/heads/" + branch
	out, err := r.remote(ctx, "ls-remote", r.url, ref)
	if err != nil {
		return fmt.Errorf("read the branch: %w", err)
	}
	for line := range strings.Lines(string(out)) {
		// The pattern also matches a longer name that ends with ref.
		if sha, name, _ := strings.Cut(strings.TrimSpace(line), "\t"); name == ref {
			if sha != head {
				return refuse(forgeapi.CodeBranchExists, "the branch %q exists with another head", branch)
			}
			return nil
		}
	}
	if err := confirm(ctx); err != nil {
		return err
	}
	if _, err := r.remote(ctx, "push", "--quiet", "--no-verify", "--no-follow-tags", "--no-signed", "--recurse-submodules=no",
		"--force-with-lease="+branch+":", r.url, checkRef+":"+ref); err != nil {
		return fmt.Errorf("push the branch: %w", err)
	}
	return nil
}
