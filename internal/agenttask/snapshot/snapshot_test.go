package snapshot

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/grant"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
)

var (
	now     = time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	options = validate.Options{MaxTimeout: time.Hour, MaxCPU: resource.MustParse("2"), MaxMemory: resource.MustParse("4Gi")}
)

func fixture() (*v1alpha1.AgentTask, *v1alpha1.Tenant, startreq.StartRequest) {
	task := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "review", UID: "uid-1", Generation: 3},
		Spec: v1alpha1.AgentTaskSpec{
			TenantRef: v1alpha1.AgentTaskTenantRef{Name: "tenant-a"},
			Image:     "registry.example.com/agent@sha256:" + strings.Repeat("a", 64),
			Command:   []string{"run"}, Goal: "old goal", Model: "m", Unattended: []string{"run_pipeline"},
			Reach: []v1alpha1.AgentTaskReach{{Host: "api.example.com"}},
		},
	}
	tenant := &v1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "tenant-a", UID: "tenant-uid"}}
	return task, tenant, startreq.StartRequest{
		Namespace: "ns-a", Name: "review", Tenant: "tenant-a", TenantUID: "tenant-uid",
		TriggerType: "manual", TriggerKey: "manual:1", Inputs: map[string]any{"ticket": "A-1"}, Probe: true, RequestedBy: "ada",
	}
}

func TestFromAndRead(t *testing.T) {
	task, tenant, r := fixture()
	settings := agent.Settings{
		TenantDataSharing:   map[string]agent.DataSharing{"tenant-a": agent.DataNone},
		AgentTaskUnattended: map[string]agent.TaskGrant{"ns-a/review": {Tools: []string{"run_pipeline"}, UID: "uid-1", Hash: grant.Hash(&task.Spec, "tenant-uid")}},
	}
	s := From(task, tenant, r, settings, options, "core", now)
	if s.DataSharing != "none" || !reflect.DeepEqual(s.Grants, []string{"run_pipeline"}) {
		t.Errorf("dataSharing = %q, grants = %q", s.DataSharing, s.Grants)
	}
	if s.Limits.Concurrency != 1 || s.Limits.RunsPerDay != 50 || s.Limits.ConcurrencyPolicy != "Skip" || s.Limits.CPU.IsZero() || s.Limits.Memory.IsZero() {
		t.Errorf("limits = %+v", s.Limits)
	}
	if !s.Deadline.Equal(now.Add(30 * time.Minute)) {
		t.Errorf("deadline = %v", s.Deadline)
	}

	// An edit after the start does not change the snapshot.
	task.Spec.Goal, task.Spec.Command[0], task.Spec.Reach[0].Host = "new goal", "other", "other.example.com"
	values, err := s.Context()
	if err != nil {
		t.Fatal(err)
	}
	got, err := Read(agent.Session{Context: values})
	if err != nil {
		t.Fatal(err)
	}
	if got.Goal != "old goal" || got.Command[0] != "run" || got.Reach[0].Host != "api.example.com" {
		t.Errorf("snapshot = %+v", got)
	}
	want := Task{Namespace: "ns-a", Name: "review", UID: "uid-1", Generation: 3}
	if got.Task != want || got.Trigger != (Trigger{Type: "manual", Key: "manual:1"}) || got.Inputs["ticket"] != "A-1" ||
		!got.Probe || got.RequestedBy != "ada" || got.Cluster != "core" || got.TenantUID != "tenant-uid" {
		t.Errorf("snapshot = %+v", got)
	}
	if !got.Deadline.Equal(s.Deadline) || got.Limits.Timeout.Duration != 30*time.Minute || got.Limits.CPU.Cmp(s.Limits.CPU) != 0 {
		t.Errorf("limits = %+v, deadline = %v", got.Limits, got.Deadline)
	}
}

func TestFromDefaultsAndClamp(t *testing.T) {
	task, tenant, r := fixture()
	if got := From(task, tenant, r, agent.Settings{}, options, "core", now); got.DataSharing != "metadata" || len(got.Grants) != 0 {
		t.Errorf("dataSharing = %q, grants = %q", got.DataSharing, got.Grants)
	}
	task.Spec.DataSharing = "logs"
	task.Spec.Limits = &v1alpha1.AgentTaskLimits{Timeout: &metav1.Duration{Duration: 9 * time.Hour}, Concurrency: 3, RunsPerDay: 7, ConcurrencyPolicy: "Replace"}
	got := From(task, tenant, r, agent.Settings{}, options, "core", now)
	if got.DataSharing != "logs" || !got.Deadline.Equal(now.Add(time.Hour)) || got.Limits.Concurrency != 3 || got.Limits.RunsPerDay != 7 || got.Limits.ConcurrencyPolicy != "Replace" {
		t.Errorf("snapshot = %+v", got)
	}
	if task.Spec.Limits.CPU.Sign() != 0 {
		t.Error("From changed the task")
	}
}

func TestSameTenant(t *testing.T) {
	tenant := func(uid types.UID) *v1alpha1.Tenant {
		return &v1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "tenant-a", UID: uid}}
	}
	for _, tc := range []struct {
		name   string
		s      Snapshot
		tenant *v1alpha1.Tenant
		want   bool
	}{
		{"same", Snapshot{TenantUID: "tenant-uid"}, tenant("tenant-uid"), true},
		{"another object", Snapshot{TenantUID: "tenant-uid"}, tenant("tenant-new"), false},
		{"no object", Snapshot{TenantUID: "tenant-uid"}, nil, false},
		{"no UID in the row", Snapshot{}, tenant(""), false},
	} {
		if got := SameTenant(tc.s, tc.tenant); got != tc.want {
			t.Errorf("%s = %v, want %v", tc.name, got, tc.want)
		}
	}
	if RunOf(agent.Session{Context: map[string]any{"task": "text"}}, tenant("tenant-uid")) {
		t.Error("a row that does not decode belongs to the Tenant")
	}
}

func TestPullRequestHead(t *testing.T) {
	work := &v1alpha1.AgentTaskWorkspace{Repository: "https://git.example.com/a/b"}
	pull := func(repo string, number int, sha string) *ForgeContext {
		return &ForgeContext{Repository: repo, Number: number, HeadSHA: sha}
	}
	for name, tc := range map[string]struct {
		snap Snapshot
		want bool
	}{
		"a pull request":     {Snapshot{Workspace: work, Forge: pull("https://GIT.example.com/A/b.git", 7, "abc")}, true},
		"no forge":           {Snapshot{Workspace: work}, false},
		"a push":             {Snapshot{Workspace: work, Forge: pull(work.Repository, 0, "abc")}, false},
		"no head":            {Snapshot{Workspace: work, Forge: pull(work.Repository, 7, "")}, false},
		"no workspace":       {Snapshot{Forge: pull(work.Repository, 7, "abc")}, false},
		"another repository": {Snapshot{Workspace: work, Forge: pull("https://git.example.com/a/c", 7, "abc")}, false},
	} {
		commit, ref, ok := tc.snap.PullRequestHead()
		if ok != tc.want || ok && (commit != "abc" || ref != "refs/pull/7/head") {
			t.Errorf("%s = %q %q %v", name, commit, ref, ok)
		}
	}
}

// TestKnown checks the parts of a run that this version knows. An unknown top-level
// key, an unknown key of the pull request, and an unknown trigger type each answer
// an error. An unknown key below the report passes, because the platform writes
// the report during a run.
func TestKnown(t *testing.T) {
	task, tenant, r := fixture()
	settings := agent.Settings{TenantDataSharing: map[string]agent.DataSharing{"tenant-a": agent.DataNone}}
	base, err := From(task, tenant, r, settings, options, "core", now).Context()
	if err != nil {
		t.Fatal(err)
	}
	edit := func(f func(m map[string]any)) agent.Session {
		t.Helper()
		raw, err := json.Marshal(base)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		f(m)
		return agent.Session{Context: m}
	}
	if err := Known(agent.Session{Context: base}); err != nil {
		t.Fatalf("a snapshot of this version: %v", err)
	}
	cases := []struct {
		name string
		s    agent.Session
		ok   bool
	}{
		{"unknown top-level key", edit(func(m map[string]any) { m["future"] = "value" }), false},
		{"unknown key of the pull request", edit(func(m map[string]any) {
			m["pull_request"] = map[string]any{"number": 1, "future": "value"}
		}), false},
		{"unknown trigger type", edit(func(m map[string]any) {
			m["trigger"].(map[string]any)["type"] = "weekly"
		}), false},
		{"unknown cause", edit(func(m map[string]any) { m["cause"] = "future-cause" }), false},
		{"unknown key below the report", edit(func(m map[string]any) {
			m[agent.CtxReport] = map[string]any{"stopped": true, "future": "value"}
		}), true},
	}
	for _, c := range cases {
		err := Known(c.s)
		if c.ok != (err == nil) {
			t.Errorf("%s: Known = %v, want ok %t", c.name, err, c.ok)
		}
	}
}

// TestPullRequestHeadOfAFollowUp checks the head of a follow-up. The head is the start
// head of the record, whatever commit the trigger names. A record with no cause does
// not change the head of the trigger.
func TestPullRequestHeadOfAFollowUp(t *testing.T) {
	work := &v1alpha1.AgentTaskWorkspace{Repository: "https://git.example.com/a/b"}
	record := &agent.PullRequest{Repository: work.Repository, Number: 58, StartHead: "head-2", TargetHead: "target-1"}
	trigger := &ForgeContext{Repository: work.Repository, Number: 7, HeadSHA: "other"}

	commit, ref, ok := Snapshot{Cause: agent.CauseRequest, Workspace: work, PullRequest: record, Forge: trigger}.PullRequestHead()
	if !ok || commit != "head-2" || ref != "refs/pull/58/head" {
		t.Errorf("follow-up = %q %q %v; want head-2 refs/pull/58/head", commit, ref, ok)
	}
	commit, ref, ok = Snapshot{Cause: agent.CauseRequest, Workspace: work, PullRequest: record}.PullRequestHead()
	if !ok || commit != "head-2" || ref != "refs/pull/58/head" {
		t.Errorf("follow-up with no trigger = %q %q %v; want head-2 refs/pull/58/head", commit, ref, ok)
	}
	commit, ref, ok = Snapshot{Workspace: work, PullRequest: record, Forge: trigger}.PullRequestHead()
	if !ok || commit != "other" || ref != "refs/pull/7/head" {
		t.Errorf("record without cause = %q %q %v; want the head of the trigger", commit, ref, ok)
	}
}

// TestPipelineSnapshot checks the two parts of a run that a build started.
func TestPipelineSnapshot(t *testing.T) {
	task, tenant, r := fixture()
	plain, err := From(task, tenant, r, agent.Settings{}, options, "core", now).Context()
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"caller", "build"} {
		if _, ok := plain[key]; ok {
			t.Errorf("a run with no build holds the key %s", key)
		}
	}
	r.TriggerType, r.TriggerKey, r.RequestedBy = "pipeline", "pipeline:r1:s1:a1", "run:tenant-a/r1"
	s := From(task, tenant, r, agent.Settings{}, options, "core", now)
	s.Caller = &Caller{Cluster: "member-b", Tenant: "tenant-a", RunID: "r1", StepID: "s1", Attempt: 1, Wait: "started"}
	s.Build = &BuildRevision{Ref: "refs/tags/v1", Commit: "c1"}
	values, err := s.Context()
	if err != nil {
		t.Fatal(err)
	}
	if err := Known(agent.Session{Context: values}); err != nil {
		t.Errorf("Known = %v", err)
	}
	got, err := Read(agent.Session{Context: values})
	if err != nil || got.RequestedBy != "run:tenant-a/r1" || !reflect.DeepEqual(got.Caller, s.Caller) || !reflect.DeepEqual(got.Build, s.Build) {
		t.Errorf("snapshot = %+v, %v; want the build and its revision", got, err)
	}
	if got.FetchRef() != "refs/tags/v1" {
		t.Errorf("fetch ref = %q", got.FetchRef())
	}
	values["caller"].(map[string]any)["hop"] = "x"
	if Known(agent.Session{Context: values}) == nil {
		t.Error("an unknown part of the caller is accepted")
	}
}
