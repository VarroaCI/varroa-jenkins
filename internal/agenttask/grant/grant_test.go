package grant

import (
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
)

const tenantUID = types.UID("tenant-uid")

func baseTask() *v1alpha1.AgentTask {
	return &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "fix", UID: "uid-1"},
		Spec: v1alpha1.AgentTaskSpec{
			Image: "registry.example.com/agent@sha256:1", Command: []string{"run"}, Goal: "fix the build",
			Unattended: []string{"pull_request", "run_pipeline"},
		},
	}
}

func TestHash(t *testing.T) {
	base := Hash(&baseTask().Spec, tenantUID)
	if len(base) != 64 {
		t.Fatalf("hash = %q", base)
	}
	off := false
	cases := []struct {
		name    string
		edit    func(s *v1alpha1.AgentTaskSpec)
		changes bool
	}{
		{"image", func(s *v1alpha1.AgentTaskSpec) { s.Image += "2" }, true},
		{"command", func(s *v1alpha1.AgentTaskSpec) { s.Command = []string{"run", "-v"} }, true},
		{"env", func(s *v1alpha1.AgentTaskSpec) { s.Env = []v1alpha1.AgentTaskEnv{{Name: "A", Value: "b"}} }, true},
		{"goal", func(s *v1alpha1.AgentTaskSpec) { s.Goal = "delete the tests" }, true},
		{"model", func(s *v1alpha1.AgentTaskSpec) { s.Model = "m" }, true},
		{"workspace", func(s *v1alpha1.AgentTaskSpec) {
			s.Workspace = &v1alpha1.AgentTaskWorkspace{Repository: "https://git.example.com/a/b"}
		}, true},
		{"triggers", func(s *v1alpha1.AgentTaskSpec) { s.Triggers = []v1alpha1.AgentTaskTrigger{{Type: "webhook"}} }, true},
		{"reach", func(s *v1alpha1.AgentTaskSpec) { s.Reach = []v1alpha1.AgentTaskReach{{Host: "example.com"}} }, true},
		{"outputs", func(s *v1alpha1.AgentTaskSpec) { s.Outputs.Notes = true }, true},
		{"dataSharing", func(s *v1alpha1.AgentTaskSpec) { s.DataSharing = "logs" }, true},
		{"unattended", func(s *v1alpha1.AgentTaskSpec) { s.Unattended = []string{"pull_request"} }, true},
		{"followUps", func(s *v1alpha1.AgentTaskSpec) {
			s.Outputs.PullRequest = &v1alpha1.AgentTaskPullRequest{FollowUps: &v1alpha1.AgentTaskFollowUps{Causes: []string{"build_failed"}}}
		}, true},
		{"limits", func(s *v1alpha1.AgentTaskSpec) {
			s.Limits = &v1alpha1.AgentTaskLimits{RunsPerDay: 3, CPU: resource.MustParse("2")}
		}, false},
		{"enabled", func(s *v1alpha1.AgentTaskSpec) { s.Enabled = &off }, false},
		{"empty lists", func(s *v1alpha1.AgentTaskSpec) {
			s.Env, s.Reach, s.Triggers = []v1alpha1.AgentTaskEnv{}, []v1alpha1.AgentTaskReach{}, []v1alpha1.AgentTaskTrigger{}
		}, false},
	}
	for _, tc := range cases {
		task := baseTask()
		tc.edit(&task.Spec)
		if got := Hash(&task.Spec, tenantUID) != base; got != tc.changes {
			t.Errorf("%s: hash changed = %v, want %v", tc.name, got, tc.changes)
		}
	}
}

// TestHashWithoutFollowUps holds the hash of a task with no block followUps. A stored
// grant names this value, so a new optional field must not change it.
func TestHashWithoutFollowUps(t *testing.T) {
	const stored = "08e1321b5b1c55cf0f31eb8816d951ea0b6204536d266cac0982b9fbe8704b6d"
	task := baseTask()
	task.Spec.Workspace = &v1alpha1.AgentTaskWorkspace{Repository: "https://git.example.com/a/b"}
	task.Spec.Outputs.PullRequest = &v1alpha1.AgentTaskPullRequest{Base: "main"}
	if got := Hash(&task.Spec, tenantUID); got != stored {
		t.Errorf("hash = %s, want %s", got, stored)
	}
	task.Spec.Outputs.PullRequest.FollowUps = &v1alpha1.AgentTaskFollowUps{Causes: []string{agent.CauseBuildFailed}}
	if Hash(&task.Spec, tenantUID) == stored {
		t.Error("the block does not change the hash")
	}
}

// triggerTask returns a task with one trigger of each type that needs no build.
func triggerTask() *v1alpha1.AgentTask {
	task := baseTask()
	task.Spec.Triggers = []v1alpha1.AgentTaskTrigger{
		{Type: "manual"},
		{Type: "cron", Schedule: "0 6 * * 1", TimeZone: "UTC"},
		{Type: "webhook"},
		{Type: "forge", Events: []string{"push"}, Repository: "https://git.example.com/a/b"},
		{Type: "platform", Events: []string{"run.failed"}, Debounce: &metav1.Duration{Duration: 10 * time.Minute}},
	}
	return task
}

// TestHashWithoutPipelineTrigger holds the hash of a task with each other trigger type.
// A stored grant names this value, so the field jobs must not change it.
func TestHashWithoutPipelineTrigger(t *testing.T) {
	const stored = "79cf405419211cfc470a00f6ef375db504f9dd339da8126c59a1e124bf77aac0"
	if got := Hash(&triggerTask().Spec, tenantUID); got != stored {
		t.Errorf("hash = %s, want %s", got, stored)
	}
}

// TestPipelineTriggerChangesHash proves that a new pipeline trigger, and a change of its
// jobs, stop a grant until an administrator grants it again.
func TestPipelineTriggerChangesHash(t *testing.T) {
	task := triggerTask()
	grantNow := func() agent.Settings {
		return agent.Settings{AgentTaskUnattended: map[string]agent.TaskGrant{
			Key(task): {Tools: []string{"pull_request", "run_pipeline"}, UID: "uid-1", Hash: Hash(&task.Spec, tenantUID)},
		}}
	}
	expect := func(step string, s agent.Settings, want string) {
		t.Helper()
		granted, reason := Effective(task, tenantUID, s)
		if reason != want || (want == v1alpha1.AgentTaskReasonGranted) != slices.Contains(granted, "pull_request") {
			t.Errorf("%s: Effective = %v, %s; want %s", step, granted, reason, want)
		}
	}

	settings := grantNow()
	expect("before the trigger", settings, v1alpha1.AgentTaskReasonGranted)
	task.Spec.Triggers = append(task.Spec.Triggers, v1alpha1.AgentTaskTrigger{Type: v1alpha1.AgentTaskTriggerPipeline})
	expect("a new trigger", settings, v1alpha1.AgentTaskReasonSpecChanged)
	settings = grantNow()
	expect("a new grant", settings, v1alpha1.AgentTaskReasonGranted)
	task.Spec.Triggers[len(task.Spec.Triggers)-1].Jobs = []string{"app/main"}
	expect("other jobs", settings, v1alpha1.AgentTaskReasonSpecChanged)
}

// TestGrantStaysWithTheTenantObject proves that a grant has no effect under a
// new Tenant of the same name, and none without a Tenant.
func TestGrantStaysWithTheTenantObject(t *testing.T) {
	task := baseTask()
	old := Hash(&task.Spec, tenantUID)
	if Hash(&task.Spec, "tenant-new") == old {
		t.Error("two Tenant objects give one hash")
	}
	s := func(hash string) agent.Settings {
		return agent.Settings{AgentTaskUnattended: map[string]agent.TaskGrant{
			"ns-a/fix": {Tools: []string{"pull_request", "run_pipeline"}, UID: "uid-1", Hash: hash},
		}}
	}
	for _, tc := range []struct {
		name   string
		tenant types.UID
		hash   string
		want   int
		reason string
	}{
		{"the same tenant", tenantUID, old, 2, "Granted"},
		{"a new tenant", "tenant-new", old, 0, "SpecChanged"},
		{"no tenant", "", old, 0, "NotGranted"},
		{"no tenant and the hash of no tenant", "", Hash(&task.Spec, ""), 0, "NotGranted"},
	} {
		if got, reason := Effective(task, tc.tenant, s(tc.hash)); len(got) != tc.want || reason != tc.reason {
			t.Errorf("%s: Effective = %v, %s; want %d values, %s", tc.name, got, reason, tc.want, tc.reason)
		}
	}
}

func TestEffective(t *testing.T) {
	stored := func(edit func(g *agent.TaskGrant)) agent.Settings {
		g := agent.TaskGrant{Tools: []string{"run_pipeline", "pull_request"}, UID: "uid-1", Hash: Hash(&baseTask().Spec, tenantUID), By: "ops", At: time.Unix(0, 0)}
		edit(&g)
		return agent.Settings{AgentTaskUnattended: map[string]agent.TaskGrant{"ns-a/fix": g}}
	}
	cases := []struct {
		name     string
		task     func(t *v1alpha1.AgentTask)
		settings agent.Settings
		want     []string
		reason   string
	}{
		{"no request", func(t *v1alpha1.AgentTask) { t.Spec.Unattended = nil }, stored(func(*agent.TaskGrant) {}), nil, "NotRequested"},
		{"no grant", nil, agent.Settings{}, nil, "NotGranted"},
		{"grant of another task", nil, agent.Settings{AgentTaskUnattended: map[string]agent.TaskGrant{"ns-b/fix": {UID: "uid-1"}}}, nil, "NotGranted"},
		{"full grant", nil, stored(func(*agent.TaskGrant) {}), []string{"pull_request", "run_pipeline"}, "Granted"},
		{"part of the request", nil, stored(func(g *agent.TaskGrant) { g.Tools = []string{"run_pipeline", "restart_run"} }), []string{"run_pipeline"}, "PartiallyGranted"},
		{"only a value that the task does not request", nil, stored(func(g *agent.TaskGrant) { g.Tools = []string{"restart_run"} }), nil, "NotGranted"},
		{"changed goal", func(t *v1alpha1.AgentTask) { t.Spec.Goal = "other" }, stored(func(*agent.TaskGrant) {}), nil, "SpecChanged"},
		{"new object with the same name", func(t *v1alpha1.AgentTask) { t.UID = types.UID("uid-2") }, stored(func(*agent.TaskGrant) {}), nil, "SpecChanged"},
	}
	for _, tc := range cases {
		task := baseTask()
		if tc.task != nil {
			tc.task(task)
		}
		got, reason := Effective(task, tenantUID, tc.settings)
		if !slices.Equal(got, tc.want) || reason != tc.reason {
			t.Errorf("%s: Effective = %v, %s; want %v, %s", tc.name, got, reason, tc.want, tc.reason)
		}
	}
}
