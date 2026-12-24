package triggers

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/starts"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	tenantstore "github.com/varroaci/varroa-jenkins/internal/tenantagent/store"
)

const (
	fixBranch = "varroa/fix/4d2a6c8e0f17"
	fixRepo   = "https://git.example.com/acme/app"
)

// fixForge holds the one record and the one pull request of the test.
type fixForge struct {
	pull  forgeapi.PullInfoReply
	err   error
	reads int
}

func fixRow() store.PullRequestRow {
	return store.PullRequestRow{
		State: agent.StateCompleted, TaskUID: "uid-fix", TenantUID: "tenant-uid",
		Record: agent.PullRequest{
			Number: 58, Repository: fixRepo, Branch: fixBranch, Base: "main", Head: "head-1",
			OpenedBy: uuid.MustParse("01980000-0000-7000-8000-4d2a6c8e0f17").String(),
		},
	}
}

func (f *fixForge) PullRequestRow(context.Context, string, int) (store.PullRequestRow, error) {
	return fixRow(), nil
}

func (f *fixForge) PullRequestRowOfBranch(_ context.Context, principal, branch string) (store.PullRequestRow, error) {
	if principal != "agent:ns-a/obj/tasks/fix" || branch != fixBranch {
		return store.PullRequestRow{}, store.ErrNotFound
	}
	return fixRow(), nil
}

func (f *fixForge) PullInfo(context.Context, string, forgeapi.PullInfoRequest) (forgeapi.PullInfoReply, error) {
	f.reads++
	return f.pull, f.err
}

func (f *fixForge) Permission(context.Context, string, forgeapi.PermissionRequest) (forgeapi.PermissionReply, error) {
	return forgeapi.PermissionReply{}, errors.New("unexpected permission read")
}

// ReviewInfo answers an error: a build failure starts no review read.
func (f *fixForge) ReviewInfo(context.Context, string, forgeapi.ReviewInfoRequest) (forgeapi.ReviewInfoReply, error) {
	return forgeapi.ReviewInfoReply{}, errors.New("unexpected review read")
}

// fixRuns answers one run for each build and one branch for each job.
type fixRuns struct {
	run tenantstore.Run
	job string
}

func (f fixRuns) RunOfBuild(context.Context, string, string, string, int64) (tenantstore.Run, error) {
	return f.run, nil
}

func (f fixRuns) JobBranch(context.Context, string, string, string) (string, error) {
	return f.job, nil
}

func TestBuildFailedStartsAFollowUp(t *testing.T) {
	fix := platformTask("fix")
	fix.Spec.Workspace = &v1alpha1.AgentTaskWorkspace{Repository: fixRepo}
	fix.Spec.Outputs.PullRequest = &v1alpha1.AgentTaskPullRequest{FollowUps: &v1alpha1.AgentTaskFollowUps{Causes: []string{agent.CauseBuildFailed}}}
	plain := platformTask("plain", platformTrigger("run.failed"))
	head := tenantstore.Run{ID: "run-7", Branch: fixBranch, Revision: "head-1"}
	open := forgeapi.PullInfoReply{Status: forgeapi.Status{OK: true}, State: "open", HeadSHA: "head-1", HeadRef: fixBranch, BaseRef: "main", TargetSHA: "target-1"}
	for _, tc := range []struct {
		name string
		edit func(t *v1alpha1.AgentTask, e *activity.Event, r *fixRuns, f *fixForge)
		// want is the number of follow-ups, and reads the number of forge reads.
		want, reads int
		nak         bool
	}{
		{"the recorded head", nil, 1, 1, false},
		{"unstable", func(_ *v1alpha1.AgentTask, e *activity.Event, _ *fixRuns, _ *fixForge) { e.Result = "UNSTABLE" }, 1, 1, false},
		{"aborted", func(_ *v1alpha1.AgentTask, e *activity.Event, _ *fixRuns, _ *fixForge) { e.Result = "ABORTED" }, 0, 0, false},
		{"a change request job", func(_ *v1alpha1.AgentTask, _ *activity.Event, r *fixRuns, _ *fixForge) {
			r.run.Branch, r.run.SourceBranch = "PR-58", fixBranch
		}, 1, 1, false},
		{"the branch of the job", func(_ *v1alpha1.AgentTask, _ *activity.Event, r *fixRuns, _ *fixForge) {
			r.run.Branch, r.job = "", "origin/"+fixBranch
		}, 1, 1, false},
		{"another head", func(_ *v1alpha1.AgentTask, _ *activity.Event, r *fixRuns, _ *fixForge) { r.run.Revision = "head-0" }, 0, 0, false},
		// Another person pushed, or a push of Varroa landed with no record of it. The
		// build is at the head of the pull request, and the record holds head-1.
		{"the head of another person", func(_ *v1alpha1.AgentTask, _ *activity.Event, r *fixRuns, f *fixForge) {
			r.run.Revision, f.pull.HeadSHA = "head-2", "head-2"
		}, 0, 0, false},
		{"no revision", func(_ *v1alpha1.AgentTask, _ *activity.Event, r *fixRuns, _ *fixForge) { r.run.Revision = "" }, 0, 0, false},
		{"another branch", func(_ *v1alpha1.AgentTask, _ *activity.Event, r *fixRuns, _ *fixForge) {
			r.run.Branch = "varroa/fix/000000000000"
		}, 0, 0, false},
		{"no cause", func(t *v1alpha1.AgentTask, _ *activity.Event, _ *fixRuns, _ *fixForge) {
			t.Spec.Outputs.PullRequest.FollowUps = nil
		}, 0, 0, false},
		{"a disabled task", func(t *v1alpha1.AgentTask, _ *activity.Event, _ *fixRuns, _ *fixForge) { t.Spec.Enabled = new(bool) }, 0, 0, false},
		{"a new task of the same name", func(t *v1alpha1.AgentTask, _ *activity.Event, _ *fixRuns, _ *fixForge) { t.UID = "uid-new" }, 0, 0, false},
		{"a closed pull request", func(_ *v1alpha1.AgentTask, _ *activity.Event, _ *fixRuns, f *fixForge) { f.pull.State = "closed" }, 0, 1, false},
		{"a forge fault", func(_ *v1alpha1.AgentTask, _ *activity.Event, _ *fixRuns, f *fixForge) {
			f.err = errors.New("forge down")
		}, 0, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, runs, forge := fix.DeepCopy(), &fixRuns{run: head}, &fixForge{pull: open}
			e := rowOf("build.failed", "obj/build", "core")
			e.BuildNumber, e.Result = 7, "FAILURE"
			if tc.edit != nil {
				tc.edit(task, &e, runs, forge)
			}
			creator, tasks, msg := &fakeCreator{outcome: Created}, &fakeTaskCreator{}, &fakeMsg{}
			h, cache := taskHandoff(creator, tasks, taskInput(*task, plain))
			h.Tasks.Runs = runs
			h.Tasks.FollowUps = starts.FollowUps{Cache: cache, Records: forge, Forge: forge, Cluster: "core"}
			h.Handle(context.Background(), msg, mustJSON(t, e))

			var follow, platform int
			for i, r := range tasks.starts {
				if r.TriggerType == "platform" {
					platform++
					continue
				}
				follow++
				ev := tasks.facts[i].Event
				if r.TriggerType != "follow_up" || r.Name != "fix" || r.PullRequest != 58 || r.Cause != agent.CauseBuildFailed ||
					r.TriggerKey != "follow-up:uid-fix:58:head-1:build_failed" || r.Inputs != nil {
					t.Errorf("%s: request = %+v", tc.name, r)
				}
				if ev == nil || ev.Build == nil || ev.Build.Run != "run-7" || ev.Build.Job != "obj/build" || ev.Build.Number != 7 {
					t.Errorf("%s: event = %+v", tc.name, ev)
				}
			}
			if follow != tc.want || platform != 1 || forge.reads != tc.reads || msg.naked != tc.nak {
				t.Errorf("%s: follow-ups = %d, platform starts = %d, forge reads = %d, naked = %t", tc.name, follow, platform, forge.reads, msg.naked)
			}
		})
	}
}
