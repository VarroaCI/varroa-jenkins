// Package followup holds the rules of a run that changes a pull request of its task.
package followup

import "strings"

// IsTaskBranch reports whether a run of an agent task made the branch. name is a
// branch name, a ref, or the last part of the path of a branch job.
func IsTaskBranch(name string) bool {
	rest := name
	if after, ok := strings.CutPrefix(rest, "refs/remotes/"); ok {
		_, rest, _ = strings.Cut(after, "/")
	} else if after, ok := strings.CutPrefix(rest, "refs/heads/"); ok {
		rest = after
	} else {
		rest = strings.TrimPrefix(rest, "origin/")
	}
	rest = strings.ToLower(rest)
	return strings.HasPrefix(rest, "varroa/") || strings.HasPrefix(rest, "varroa%2f")
}
