package followup

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskbundle"
)

const (
	testRepo     = "https://git.example.com/a/b"
	testOpenedBy = "01980000-0000-7000-8000-0123456789ab"
)

// ownedTask is a task with a pull request output and the workspace of testRepo.
func ownedTask() *v1alpha1.AgentTask {
	return &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{Name: "review", UID: types.UID("task-uid")},
		Spec: v1alpha1.AgentTaskSpec{
			Workspace: &v1alpha1.AgentTaskWorkspace{Repository: testRepo},
			Outputs:   v1alpha1.AgentTaskOutputs{PullRequest: &v1alpha1.AgentTaskPullRequest{}},
		},
	}
}

// ownedRow is the record row that the task of ownedTask wrote.
func ownedRow() store.PullRequestRow {
	return store.PullRequestRow{
		TaskUID: "task-uid", TenantUID: "tenant-uid",
		Record: agent.PullRequest{
			Repository: testRepo, Number: 58, Branch: taskbundle.Branch("review", testOpenedBy), OpenedBy: testOpenedBy,
		},
	}
}

func TestOwns(t *testing.T) {
	cases := []struct {
		name   string
		task   func() *v1alpha1.AgentTask
		row    func() store.PullRequestRow
		tenant types.UID
		want   bool
	}{
		{name: "the record of the task", task: ownedTask, row: ownedRow, tenant: "tenant-uid", want: true},
		{name: "the repository with a .git suffix", task: ownedTask, want: true, tenant: "tenant-uid",
			row: func() store.PullRequestRow {
				r := ownedRow()
				r.Record.Repository = testRepo + ".git"
				return r
			}},
		{name: "the repository with a trailing slash", task: ownedTask, want: true, tenant: "tenant-uid",
			row: func() store.PullRequestRow {
				r := ownedRow()
				r.Record.Repository = testRepo + "/"
				return r
			}},
		{name: "another task UID", task: ownedTask, row: func() store.PullRequestRow {
			r := ownedRow()
			r.TaskUID = "other-task"
			return r
		}, tenant: "tenant-uid"},
		{name: "another Tenant UID", task: ownedTask, row: ownedRow, tenant: "other-tenant"},
		{name: "an empty Tenant UID", task: ownedTask, row: func() store.PullRequestRow {
			r := ownedRow()
			r.TenantUID = ""
			return r
		}, tenant: ""},
		{name: "another repository", task: ownedTask, tenant: "tenant-uid", row: func() store.PullRequestRow {
			r := ownedRow()
			r.Record.Repository = "https://git.example.com/a/other"
			return r
		}},
		{name: "no pull request output", tenant: "tenant-uid", row: ownedRow, task: func() *v1alpha1.AgentTask {
			tk := ownedTask()
			tk.Spec.Outputs.PullRequest = nil
			return tk
		}},
		{name: "a branch that is not the branch of the run", task: ownedTask, tenant: "tenant-uid", row: func() store.PullRequestRow {
			r := ownedRow()
			r.Record.Branch = "varroa/review/ffffffffffff"
			return r
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Owns(c.row(), c.task(), c.tenant); got != c.want {
				t.Errorf("Owns = %v, want %v", got, c.want)
			}
		})
	}
}

func TestPushEnd(t *testing.T) {
	ends := map[string]agent.ErrorCode{
		"branch_moved":        agent.CodeBranchMoved,
		"base_changed":        agent.CodeBaseChanged,
		"branch_gone":         agent.CodeBranchGone,
		"pull_request_closed": agent.CodePullRequestClosed,
	}
	for code, want := range ends {
		end, text, ok := PushEnd(code)
		if !ok || end != want || text == "" {
			t.Errorf("PushEnd(%s) = %s, %q, %v; want %s with a text", code, end, text, ok, want)
		}
	}
	for _, code := range []string{"pull_request_busy", "tenant_changed", "no_matching_credential"} {
		if _, _, ok := PushEnd(code); ok {
			t.Errorf("PushEnd(%s) is final; want a code that a repeat can change", code)
		}
	}
}

// TestKnown accepts the causes build_failed and changes_requested, and it refuses an
// unknown cause.
func TestKnown(t *testing.T) {
	for _, c := range []struct {
		cause string
		want  bool
	}{
		{"", true},
		{"request", true},
		{"update", true},
		{"conflict", true},
		{agent.CauseBuildFailed, true},
		{agent.CauseChangesRequested, true},
		{"future-cause", false},
	} {
		if got := KnownCause(c.cause); got != c.want {
			t.Errorf("KnownCause(%q) = %t, want %t", c.cause, got, c.want)
		}
	}
}

// TestCausePipelineIsKnown accepts the cause of a build, and a task gives its consent
// with the same value in the block followUps.
func TestCausePipelineIsKnown(t *testing.T) {
	if CausePipeline != "pipeline" || !KnownCause(CausePipeline) {
		t.Errorf("KnownCause(%q) = false, want the cause pipeline to be known", CausePipeline)
	}
	task := &v1alpha1.AgentTask{}
	task.Spec.Outputs.PullRequest = &v1alpha1.AgentTaskPullRequest{FollowUps: &v1alpha1.AgentTaskFollowUps{Causes: []string{agent.CauseBuildFailed}}}
	if HasCause(task, CausePipeline) {
		t.Error("a task with only build_failed gives consent to a build")
	}
	task.Spec.Outputs.PullRequest.FollowUps.Causes = []string{agent.CauseBuildFailed, CausePipeline}
	if !HasCause(task, CausePipeline) {
		t.Error("a task with the cause pipeline gives no consent to a build")
	}
}
