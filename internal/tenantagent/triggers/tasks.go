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
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/followup"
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
	matches := MatchTasks(h.Tasks.Cache.Snapshot(), e)
	if len(matches) == 0 {
		return nil
	}
	// Another cluster can hold a tenant of the same name.
	tenant, _, _ := strings.Cut(e.ItemPath, "/")
	if cluster, ok := h.Matcher.Placement(tenant); !ok || cluster != e.Cluster {
		return nil
	}
	inputs := map[string]any{
		"event": matches[0].Event, "message": e.Message, "cell": e.Controller, starts.InputItemKey: e.ItemPath,
	}
	if e.ItemPath != tenant {
		inputs["job"] = e.ItemPath
	}
	var run tenantstore.Run
	if e.BuildNumber != 0 {
		var err error
		if run, err = h.Tasks.Runs.RunOfBuild(ctx, e.Cluster, tenant, e.ItemPath, e.BuildNumber); err != nil {
			return err
		}
		inputs["build"], inputs["run"] = e.BuildNumber, run.ID
	}
	matches, err := h.dropOwnBranches(ctx, matches, tenant, e, run)
	if err != nil {
		return err
	}
	var failed error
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

// dropOwnBranches removes each task with the pull request output when a run of a
// task made the source branch of the job. A failed build of such a branch must not
// start the task that made the branch.
func (h *Handoff) dropOwnBranches(ctx context.Context, matches []TaskMatch, tenant string, e activity.Event, run tenantstore.Run) ([]TaskMatch, error) {
	pushes := func(m TaskMatch) bool { return m.Task.Spec.Outputs.PullRequest != nil }
	if e.ItemPath == tenant || !slices.ContainsFunc(matches, pushes) {
		return matches, nil
	}
	branch := cmp.Or(run.SourceBranch, run.Branch)
	if branch == "" {
		var err error
		if branch, err = h.Tasks.Runs.JobBranch(ctx, e.Cluster, tenant, e.ItemPath); err != nil {
			return nil, err
		}
	}
	if !followup.IsTaskBranch(branch) {
		return matches, nil
	}
	return slices.DeleteFunc(matches, pushes), nil
}

func taskDebounce(m TaskMatch) time.Duration {
	if d := m.Task.Spec.Triggers[m.TriggerIndex].Debounce; d != nil && d.Duration > 0 {
		return d.Duration
	}
	return defaultDebounce
}
