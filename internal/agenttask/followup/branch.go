// Package followup holds the rules of a run that changes a pull request of its task.
package followup

import (
	"net/url"
	"strings"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskbundle"
)

// IsTaskBranch reports whether a run of an agent task made the branch. name is a
// branch name, a ref, or the last part of the path of a branch job.
func IsTaskBranch(name string) bool {
	return strings.HasPrefix(strings.ToLower(plainBranch(name)), "varroa/")
}

// TaskOfBranch returns the name of the task in the name of a branch that a run made, and
// the plain name of the branch. The name selects a task and proves nothing.
func TaskOfBranch(name string) (task, branch string, ok bool) {
	branch = plainBranch(name)
	parts := strings.Split(branch, "/")
	if len(parts) != 3 || branch != taskbundle.Branch(parts[1], parts[2]) {
		return "", "", false
	}
	return parts[1], branch, true
}

// plainBranch removes the prefix of a ref and the escapes of a job name.
func plainBranch(name string) string {
	if after, ok := strings.CutPrefix(name, "refs/remotes/"); ok {
		_, name, _ = strings.Cut(after, "/")
	} else if after, ok := strings.CutPrefix(name, "refs/heads/"); ok {
		name = after
	} else {
		name = strings.TrimPrefix(name, "origin/")
	}
	if plain, err := url.PathUnescape(name); err == nil {
		return plain
	}
	return name
}
