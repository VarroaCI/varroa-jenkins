package triggers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/followup"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/starts"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	tenantstore "github.com/varroaci/varroa-jenkins/internal/tenantagent/store"
)

// TaskCache is the view of the AgentTask and Tenant objects.
type TaskCache interface {
	Snapshot() taskaccept.Input
	Synced() bool
}

// TaskStarter starts the agent tasks that an activity row matches.
type TaskStarter struct {
	Cache   TaskCache
	Creator starts.RowCreator
	Runs    TaskRuns
	// FollowUps reads the pull request of a failed build.
	FollowUps starts.FollowUps
}

// TaskRuns reads the runs of a job in the record store.
type TaskRuns interface {
	RunOfBuild(ctx context.Context, cluster, tenant, jobPath string, build int64) (tenantstore.Run, error)
	JobBranch(ctx context.Context, cluster, tenant, jobPath string) (string, error)
}

// startTasks starts each agent task that e matches. An error means that the row
// must come again.
func (h *Handoff) startTasks(ctx context.Context, e activity.Event) error {
	if _, known := typeToTrigger[e.Type]; !known || h.Now().Sub(e.Timestamp) > maxEventAge {
		return nil
	}
	if !h.Tasks.Cache.Synced() {
		return starts.ErrNotSynced
	}
	in := h.Tasks.Cache.Snapshot()
	matches := MatchTasks(in, e)
	tenant, _, _ := strings.Cut(e.ItemPath, "/")
	follows := failedBuild(e) && wantsBuildFailed(in, tenant)
	if len(matches) == 0 && !follows {
		return nil
	}
	// Another cluster can hold a tenant of the same name.
	if cluster, ok := h.Matcher.Placement(tenant); !ok || cluster != e.Cluster {
		return nil
	}
	var run tenantstore.Run
	if e.BuildNumber != 0 {
		var err error
		if run, err = h.Tasks.Runs.RunOfBuild(ctx, e.Cluster, tenant, e.ItemPath, e.BuildNumber); err != nil {
			return err
		}
	}
	var failed error
	if follows {
		// A fault here must not hold back the platform triggers of the same event. The
		// trigger keys make the repeat of the whole event safe.
		failed = h.startBuildFailed(ctx, in, tenant, e, run)
	}
	matches, err := h.dropOwnBranches(ctx, matches, tenant, e, run)
	if err != nil || len(matches) == 0 {
		return errors.Join(failed, err)
	}
	inputs := map[string]any{
		"event": matches[0].Event, "message": e.Message, "cell": e.Controller, starts.InputItemKey: e.ItemPath,
	}
	if e.ItemPath != tenant {
		inputs["job"] = e.ItemPath
	}
	if e.BuildNumber != 0 {
		inputs["build"], inputs["run"] = e.BuildNumber, run.ID
	}
	for _, m := range matches {
		_, outcome, err := h.Tasks.Creator.Create(ctx, startreq.StartRequest{
			Namespace: m.Task.Namespace, Name: m.Task.Name, Tenant: tenant, TenantUID: m.TenantUID,
			TriggerType: v1alpha1.AgentTaskTriggerPlatform, TriggerIndex: m.TriggerIndex,
			// The key starts one run in 24 hours. The event key lets a later event
			// of the item start a run after the debounce.
			TriggerKey: startreq.PlatformKey(m.Task.UID, m.Event, m.ItemKey+":"+activity.EventKey(e)),
			Inputs:     inputs,
		}, starts.Facts{Debounce: taskDebounce(m), EventTime: e.Timestamp})
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s/%s: %w", m.Task.Namespace, m.Task.Name, err))
			continue
		}
		h.count(m.Event, "task_"+string(outcome))
	}
	return failed
}

// failedBuild reports whether e is a build that can start a follow-up.
func failedBuild(e activity.Event) bool {
	return e.Type == "build.failed" && e.BuildNumber != 0 && (e.Result == "FAILURE" || e.Result == "UNSTABLE")
}

// wantsBuildFailed reports whether a task of the tenant has the cause build_failed. It
// spares each other tenant the reads of a failed build.
func wantsBuildFailed(in taskaccept.Input, tenant string) bool {
	return slices.ContainsFunc(taskaccept.Find(in, tenant, "", ""), func(t *v1alpha1.AgentTask) bool {
		return followup.HasCause(t, agent.CauseBuildFailed)
	})
}

// startBuildFailed starts a follow-up when run failed at the recorded head of a pull
// request of a task with the cause build_failed.
func (h *Handoff) startBuildFailed(ctx context.Context, in taskaccept.Input, tenant string, e activity.Event, run tenantstore.Run) error {
	if run.Revision == "" {
		return nil
	}
	source, err := h.sourceBranch(ctx, tenant, e, run)
	if err != nil {
		return err
	}
	name, branch, ok := followup.TaskOfBranch(source)
	if !ok {
		return nil
	}
	t, ok := taskaccept.Resolve(in, tenant, name)
	if !ok || !taskaccept.Enabled(t) || !followup.HasCause(t, agent.CauseBuildFailed) {
		return nil
	}
	owner := taskaccept.TenantOf(in, t)
	if owner == nil {
		return nil
	}
	f := h.Tasks.FollowUps
	row, err := f.Records.PullRequestRowOfBranch(ctx, taskaccept.Principal(t), branch)
	if errors.Is(err, store.ErrNotFound) || err == nil && row.Record.Head != run.Revision {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the record of a failed build: %w", err)
	}
	facts, ok, err := f.AutomaticFacts(ctx, t, owner.UID, row, agent.CauseBuildFailed)
	if err != nil || !ok {
		return err
	}
	facts.Event = &snapshot.FollowUpEvent{Build: &snapshot.FailedBuild{Run: run.ID, Job: e.ItemPath, Number: e.BuildNumber}}
	number := row.Record.Number
	_, outcome, err := h.Tasks.Creator.Create(ctx, startreq.StartRequest{
		Namespace: t.Namespace, Name: t.Name, Tenant: tenant, TenantUID: owner.UID,
		TriggerType: startreq.TriggerFollowUp, PullRequest: number, Cause: agent.CauseBuildFailed,
		TriggerKey: followup.Key(t.UID, number, run.Revision, agent.CauseBuildFailed, ""),
	}, facts)
	if err != nil {
		return fmt.Errorf("start the follow-up of %s/%s: %w", t.Namespace, t.Name, err)
	}
	h.count(agent.CauseBuildFailed, "task_"+string(outcome))
	return nil
}

// dropOwnBranches removes each task with the pull request output when a run of a
// task made the source branch of the job. A failed build of such a branch must not
// start the task that made the branch.
func (h *Handoff) dropOwnBranches(ctx context.Context, matches []TaskMatch, tenant string, e activity.Event, run tenantstore.Run) ([]TaskMatch, error) {
	pushes := func(m TaskMatch) bool { return m.Task.Spec.Outputs.PullRequest != nil }
	if e.ItemPath == tenant || !slices.ContainsFunc(matches, pushes) {
		return matches, nil
	}
	branch, err := h.sourceBranch(ctx, tenant, e, run)
	if err != nil {
		return nil, err
	}
	if !followup.IsTaskBranch(branch) {
		return matches, nil
	}
	return slices.DeleteFunc(matches, pushes), nil
}

// sourceBranch returns the branch that the job of e builds. The run wins over the job. The
// result is empty when the record store holds no value.
func (h *Handoff) sourceBranch(ctx context.Context, tenant string, e activity.Event, run tenantstore.Run) (string, error) {
	if branch := cmp.Or(run.SourceBranch, run.Branch); branch != "" {
		return branch, nil
	}
	return h.Tasks.Runs.JobBranch(ctx, e.Cluster, tenant, e.ItemPath)
}

func taskDebounce(m TaskMatch) time.Duration {
	if d := m.Task.Spec.Triggers[m.TriggerIndex].Debounce; d != nil && d.Duration > 0 {
		return d.Duration
	}
	return defaultDebounce
}
