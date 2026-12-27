package followup

import (
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskbundle"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
)

// CausePipeline is the step of a build that continues the pull request of the task. The
// stream of the start requests refuses it, because a build asks for its start directly.
const CausePipeline = pipeapi.CausePipeline

// KnownCause reports whether this version can start and own a run with the cause.
// A run that is no follow-up has an empty cause.
func KnownCause(cause string) bool {
	switch cause {
	case "", agent.CauseRequest, agent.CauseUpdate, agent.CauseConflict, agent.CauseBuildFailed, agent.CauseChangesRequested, CausePipeline:
		return true
	}
	return false
}

// MaxRounds is the largest number of runs with no person since the last request of a
// person.
const MaxRounds = 3

// HasCause reports whether the task starts a follow-up by itself for the cause.
func HasCause(t *v1alpha1.AgentTask, cause string) bool {
	p := t.Spec.Outputs.PullRequest
	return p != nil && p.FollowUps != nil && slices.Contains(p.FollowUps.Causes, cause)
}

// Key returns the trigger key of an automatic follow-up. One key starts one run in 24
// hours. delivery is empty for each cause other than a review.
func Key(uid types.UID, number int, head, cause, delivery string) string {
	key := fmt.Sprintf("follow-up:%s:%d:%s:%s", uid, number, head, cause)
	if delivery != "" {
		key += ":" + delivery
	}
	return key
}

// Owns reports whether the record row gives the task the right to change the pull
// request. A row that fails is the same as no record.
func Owns(row store.PullRequestRow, t *v1alpha1.AgentTask, tenantUID types.UID) bool {
	return t.Spec.Outputs.PullRequest != nil &&
		row.TaskUID == string(t.UID) && tenantUID != "" && row.TenantUID == string(tenantUID) &&
		SameRepository(t, row.Record.Repository) &&
		row.Record.Branch == taskbundle.Branch(t.Name, row.Record.OpenedBy)
}

// SameRepository reports whether repo is the workspace repository of the task. A forge
// trigger can name another repository, and a number there is another pull request.
func SameRepository(t *v1alpha1.AgentTask, repo string) bool {
	return t.Spec.Workspace != nil && forgeurl.SameRepo(repo, t.Spec.Workspace.Repository)
}

// PushEnd maps a refusal of the operator to the end of the run. ok is false for a code
// that a repeat can change.
func PushEnd(code string) (end agent.ErrorCode, text string, ok bool) {
	switch code {
	case forgeapi.CodeBranchMoved:
		return agent.CodeBranchMoved, "Another person pushed to the branch of the pull request. The commits of this run are not on it. Ask for the changes again.", true
	case forgeapi.CodeBaseChanged:
		return agent.CodeBaseChanged, "The pull request has another target branch now. The commits of this run are not on it. Ask for the changes again.", true
	case forgeapi.CodeBranchGone:
		return agent.CodeBranchGone, "The branch of the pull request is gone. The commits of this run are not on it.", true
	case forgeapi.CodePullRequestClosed:
		return agent.CodePullRequestClosed, "The pull request is closed or merged. The commits of this run are not on it.", true
	}
	return "", "", false
}
