package status

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/grant"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

var testNow = time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

// fakeCache holds the objects. WriteStatus stores a status on them as the API
// server does: through the registry patch rules and in JSON precision.
type fakeCache struct {
	fake     *crdstore.Fake
	tenants  []v1alpha1.Tenant
	unsynced bool
	changed  chan struct{}
	writes   int
	reads    atomic.Int32
	fail     string
}

func newFakeCache(t *testing.T, tasks ...*v1alpha1.AgentTask) *fakeCache {
	t.Helper()
	f := &fakeCache{fake: crdstore.NewFake(), changed: make(chan struct{}, 1), tenants: []v1alpha1.Tenant{{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-a", UID: "tenant-uid"},
		Spec:       v1alpha1.TenantSpec{Namespaces: []string{"ns-a"}, Pipelines: &v1alpha1.TenantPipelinesSpec{}},
	}}}
	for _, task := range tasks {
		crdstore.MustSeed(f.fake, task)
	}
	return f
}

func (f *fakeCache) Snapshot() accept.Input {
	f.reads.Add(1)
	list, err := crdstore.List[v1alpha1.AgentTask](context.Background(), f.fake, "", "")
	if err != nil {
		panic(err)
	}
	in := accept.Input{Tenants: f.tenants, MaxPerTenant: 20}
	for _, t := range list {
		in.Tasks = append(in.Tasks, *t)
	}
	return in
}

func (f *fakeCache) Synced() bool             { return !f.unsynced }
func (f *fakeCache) Changed() <-chan struct{} { return f.changed }

func (f *fakeCache) WriteStatus(ctx context.Context, t *v1alpha1.AgentTask, st v1alpha1.AgentTaskStatus) error {
	if t.Name == f.fail {
		return errors.New("refused")
	}
	f.writes++
	return crdstore.PatchStatus[v1alpha1.AgentTask](ctx, f.fake, t.Name, t.Namespace, st)
}

func (f *fakeCache) get(t *testing.T, name string) *v1alpha1.AgentTask {
	t.Helper()
	task, err := crdstore.Get[v1alpha1.AgentTask](context.Background(), f.fake, name, "ns-a")
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func baseTask(name string) *v1alpha1.AgentTask {
	return &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: name, UID: "uid-1", Generation: 3},
		Spec: v1alpha1.AgentTaskSpec{
			TenantRef: v1alpha1.AgentTaskTenantRef{Name: "tenant-a"},
			Image:     "registry.example.com/agent@sha256:" + strings.Repeat("a", 64),
			Command:   []string{"run"},
		},
	}
}

func baseTicker(f *fakeCache, st store.Store) *Ticker {
	return &Ticker{
		Cache: f, Writer: f, Store: st,
		SandboxStatus: func(context.Context, string) (bool, string, string) {
			return false, "SubstrateUnreachable", "no answer"
		},
		Validate: validate.Options{MaxTimeout: time.Hour, MaxCPU: resource.MustParse("2"), MaxMemory: resource.MustParse("4Gi")},
		Fence:    activity.TenantFence,
		Now:      func() time.Time { return testNow },
	}
}

func memory() *store.Memory {
	return store.NewMemory(store.Options{Now: func() time.Time { return testNow }})
}

// wantCond checks the status and the reason of one condition and returns its
// message.
func wantCond(t *testing.T, task *v1alpha1.AgentTask, typ string, status metav1.ConditionStatus, reason string) string {
	t.Helper()
	for _, c := range task.Status.Conditions {
		if c.Type == typ {
			if c.Status != status || c.Reason != reason {
				t.Errorf("%s = %s %s, want %s %s", typ, c.Status, c.Reason, status, reason)
			}
			return c.Message
		}
	}
	t.Errorf("no condition %s", typ)
	return ""
}

func tick(t *testing.T, tk *Ticker) {
	t.Helper()
	if err := tk.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}
}

func TestTickConditions(t *testing.T) {
	off := false
	pause := func(t *testing.T, st *store.Memory, _ *v1alpha1.AgentTask) {
		on := true
		if _, err := st.PutSettings(context.Background(), agent.ScopeGlobal, store.SettingsPatch{Paused: &on}, "ops"); err != nil {
			t.Fatal(err)
		}
	}
	put := func(edit func(g *agent.TaskGrant)) func(*testing.T, *store.Memory, *v1alpha1.AgentTask) {
		return func(t *testing.T, st *store.Memory, task *v1alpha1.AgentTask) {
			g := agent.TaskGrant{Tools: []string{"pull_request", "run_pipeline"}, UID: string(task.UID), Hash: grant.Hash(&task.Spec, "tenant-uid")}
			edit(&g)
			if err := st.PutAgentTaskUnattended(context.Background(), grant.Key(task), &g, "ops"); err != nil {
				t.Fatal(err)
			}
		}
	}
	request := func(task *v1alpha1.AgentTask) { task.Spec.Unattended = []string{"pull_request", "run_pipeline"} }
	const yes, no = metav1.ConditionTrue, metav1.ConditionFalse
	cases := []struct {
		name    string
		edit    func(task *v1alpha1.AgentTask)
		prepare func(t *testing.T, st *store.Memory, task *v1alpha1.AgentTask)
		typ     string
		status  metav1.ConditionStatus
		reason  string
		// text is a part of the message.
		text string
	}{
		{"accepted", nil, nil, "Accepted", yes, "Accepted", ""},
		{"other tenant", func(x *v1alpha1.AgentTask) { x.Spec.TenantRef.Name = "gone" }, nil, "Accepted", no, "TenantDeleted", "gone"},
		{"sandbox", nil, nil, "SandboxReady", no, "SubstrateUnreachable", "no answer"},
		{"reach", nil, nil, "ReachResolved", yes, "Resolved", ""},
		{"reach address", func(x *v1alpha1.AgentTask) { x.Spec.Reach = []v1alpha1.AgentTaskReach{{Host: "10.0.0.5"}} }, nil,
			"ReachResolved", no, "InvalidEntry", "10.0.0.5"},
		{"cluster service", func(x *v1alpha1.AgentTask) {
			x.Spec.Reach = []v1alpha1.AgentTaskReach{{Host: "vault.vault.svc.cluster.local"}}
		}, nil, "ReachResolved", no, "InvalidEntry", "vault.vault.svc.cluster.local"},
		{"credential in env", func(x *v1alpha1.AgentTask) {
			x.Spec.Env = []v1alpha1.AgentTaskEnv{{Name: "MODEL_KEY", Value: "s" + "k-" + "abc"}}
		}, nil, "ReachResolved", no, "InvalidEntry", "MODEL_KEY"},
		{"a refused entry keeps the task accepted", func(x *v1alpha1.AgentTask) { x.Spec.Reach = []v1alpha1.AgentTaskReach{{Host: "10.0.0.5"}} }, nil,
			"Accepted", yes, "Accepted", ""},
		{"a problem of another field", func(x *v1alpha1.AgentTask) {
			x.Spec.Limits = &v1alpha1.AgentTaskLimits{Timeout: &metav1.Duration{Duration: 9 * time.Hour}}
			x.Spec.Triggers = []v1alpha1.AgentTaskTrigger{{Type: "cron", Schedule: "bad"}}
		}, nil, "ReachResolved", yes, "Resolved", ""},
		{"valid spec", nil, nil, "SpecValid", yes, "Valid", ""},
		{"bad schedule", func(x *v1alpha1.AgentTask) {
			x.Spec.Triggers = []v1alpha1.AgentTaskTrigger{{Type: "cron", Schedule: "tomorrow"}}
			x.Spec.Reach = []v1alpha1.AgentTaskReach{{Host: "10.0.0.5"}}
		}, nil, "SpecValid", no, "Invalid", "triggers[0].schedule: "},
		{"repository with no host", func(x *v1alpha1.AgentTask) {
			x.Spec.Triggers = []v1alpha1.AgentTaskTrigger{{Type: "forge", Events: []string{"push"}, Repository: "https:///acme/app"}}
		}, nil, "SpecValid", no, "Invalid", "triggers[0].repository: "},
		{"a bad schedule keeps the task accepted", func(x *v1alpha1.AgentTask) {
			x.Spec.Triggers = []v1alpha1.AgentTaskTrigger{{Type: "cron", Schedule: "tomorrow"}}
		}, nil, "Accepted", yes, "Accepted", ""},
		{"not requested", nil, nil, "UnattendedAllowed", yes, "NotRequested", ""},
		{"not granted", request, nil, "UnattendedAllowed", no, "NotGranted", "0 of 2"},
		{"granted", request, put(func(*agent.TaskGrant) {}), "UnattendedAllowed", yes, "Granted", "2 of 2"},
		{"partially granted", request, put(func(g *agent.TaskGrant) { g.Tools = g.Tools[:1] }), "UnattendedAllowed", no, "PartiallyGranted", "1 of 2"},
		{"changed task", request, put(func(g *agent.TaskGrant) { g.Hash = "old" }), "UnattendedAllowed", no, "SpecChanged", "NotGranted"},
		{"new object with the same name", request, put(func(g *agent.TaskGrant) { g.UID = "old" }), "UnattendedAllowed", no, "SpecChanged", "NotGranted"},
		{"active", nil, nil, "Paused", no, "Active", ""},
		{"disabled", func(x *v1alpha1.AgentTask) { x.Spec.Enabled = &off }, nil, "Paused", yes, "Disabled", ""},
		{"kill switch", nil, pause, "Paused", yes, "KillSwitch", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task := baseTask("review")
			if tc.edit != nil {
				tc.edit(task)
			}
			st := memory()
			if tc.prepare != nil {
				tc.prepare(t, st, task)
			}
			f := newFakeCache(t, task)
			tick(t, baseTicker(f, st))
			got := f.get(t, "review")
			if msg := wantCond(t, got, tc.typ, tc.status, tc.reason); !strings.Contains(msg, tc.text) {
				t.Errorf("message = %q, want %q in it", msg, tc.text)
			}
			if len(got.Status.Conditions) != 6 {
				t.Errorf("conditions = %d, want 6", len(got.Status.Conditions))
			}
		})
	}
}

// TestTickNextFire checks the earliest fire time, and that a task that is off
// or not accepted clears a stored one.
func TestTickNextFire(t *testing.T) {
	task := baseTask("review")
	task.Spec.Triggers = []v1alpha1.AgentTaskTrigger{
		{Type: "cron", Schedule: "0 20 * * *"},
		{Type: "cron", Schedule: "0 9 * * *", TimeZone: "America/New_York"},
		{Type: "cron", Schedule: "bad"},
		{Type: "webhook"},
	}
	f := newFakeCache(t, task)
	tk := baseTicker(f, memory())
	tick(t, tk)
	want := time.Date(2026, 10, 18, 13, 0, 0, 0, time.UTC)
	if got := f.get(t, "review").Status.NextFire; got == nil || !got.Time.Equal(want) {
		t.Fatalf("nextFire = %v, want %s", got, want)
	}

	off := false
	live := f.get(t, "review")
	live.Spec.Enabled = &off
	if err := crdstore.Update(context.Background(), f.fake, live); err != nil {
		t.Fatal(err)
	}
	tick(t, tk)
	if got := f.get(t, "review").Status.NextFire; got != nil {
		t.Errorf("nextFire of a disabled task = %v, want none", got)
	}

	live = f.get(t, "review")
	live.Spec.Enabled = nil
	if err := crdstore.Update(context.Background(), f.fake, live); err != nil {
		t.Fatal(err)
	}
	f.tenants = nil
	tick(t, tk)
	if got := f.get(t, "review").Status.NextFire; got != nil {
		t.Errorf("nextFire of a task that is not accepted = %v, want none", got)
	}
}

// TestTickLastRunAndIdle checks the newest run of the principal, the bound
// Tenant, and that a second pass writes nothing.
func TestTickLastRunAndIdle(t *testing.T) {
	f := newFakeCache(t, baseTask("review"))
	st := memory()
	run := func(principal, trigger string, at time.Time) agent.Session {
		t.Helper()
		s, _, err := st.CreateSession(context.Background(), agent.Session{
			Kind: agent.KindAgentTask, Principal: principal, Cluster: "core", Tenant: "tenant-a", Trigger: trigger,
			KeySource: agent.KeySourceTenant, DataSharing: agent.DataMetadata, State: agent.StateRunning, LeaseOwner: "a", StartedAt: at,
			Context: map[string]any{"tenantUID": "tenant-uid"},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	const principal = "agent:ns-a/tenant-a/tasks/review"
	run(principal, "manual", testNow.Add(-2*time.Hour))
	newest := run(principal, "cron", testNow.Add(-time.Hour+123*time.Microsecond))
	run("agent:ns-a/tenant-a/tasks/other", "webhook", testNow)

	tk := baseTicker(f, st)
	tick(t, tk)
	got := f.get(t, "review").Status
	if got.LastRun == nil || got.LastRun.ID != newest.ID.String() || got.LastRun.Trigger != "cron" || got.LastRun.State != "running" {
		t.Errorf("lastRun = %+v, want %s", got.LastRun, newest.ID)
	}
	if got.BoundTenant == nil || *got.BoundTenant != (v1alpha1.AgentTaskBoundTenant{Name: "tenant-a", UID: "tenant-uid"}) {
		t.Errorf("boundTenant = %+v", got.BoundTenant)
	}
	if got.ObservedGeneration != f.get(t, "review").Generation {
		t.Errorf("observedGeneration = %d", got.ObservedGeneration)
	}

	tk.Now = func() time.Time { return testNow.Add(time.Minute) }
	tick(t, tk)
	if f.writes != 1 {
		t.Errorf("writes = %d after an unchanged pass, want 1", f.writes)
	}
	// Without the Tenant, the stored value stays and the next pass is idle.
	f.tenants = nil
	tick(t, tk)
	tick(t, tk)
	if f.writes != 2 {
		t.Errorf("writes = %d after the tenant is gone, want 2", f.writes)
	}
}

// TestTickFollowsANewTenant covers a Tenant that is deleted and created again
// under the same name. The task stays accepted, and the status names no run of
// the old Tenant.
func TestTickFollowsANewTenant(t *testing.T) {
	f := newFakeCache(t, baseTask("review"))
	st := memory()
	run := func(uid string, at time.Time) string {
		t.Helper()
		s, _, err := st.CreateSession(context.Background(), agent.Session{
			Kind: agent.KindAgentTask, Principal: "agent:ns-a/tenant-a/tasks/review", Cluster: "core", Tenant: "tenant-a", Trigger: "cron",
			KeySource: agent.KeySourceTenant, DataSharing: agent.DataMetadata, State: agent.StateRunning, LeaseOwner: "a", StartedAt: at,
			Context: map[string]any{"tenantUID": uid},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return s.ID.String()
	}
	tk := baseTicker(f, st)
	check := func(uid, lastRun string) {
		t.Helper()
		tick(t, tk)
		got := f.get(t, "review")
		wantCond(t, got, "Accepted", metav1.ConditionTrue, "Accepted")
		if b := got.Status.BoundTenant; b == nil || string(b.UID) != uid {
			t.Errorf("boundTenant = %+v, want %s", b, uid)
		}
		id := ""
		if got.Status.LastRun != nil {
			id = got.Status.LastRun.ID
		}
		if id != lastRun {
			t.Errorf("lastRun = %q, want %q", id, lastRun)
		}
	}
	check("tenant-uid", run("tenant-uid", testNow.Add(-time.Hour)))
	f.tenants[0].UID = "tenant-new"
	f.tenants[0].CreationTimestamp = metav1.NewTime(testNow.Add(-time.Minute))
	check("tenant-new", "")
	newest := run("tenant-new", testNow)
	check("tenant-new", newest)
	// A run of the old Tenant can start in the second of the new object, or later
	// from a late cache.
	run("tenant-uid", testNow.Add(time.Second))
	check("tenant-new", newest)
}

// TestTickKeepsTheTransitionTime proves that a new message keeps the time of a
// condition whose status holds.
func TestTickKeepsTheTransitionTime(t *testing.T) {
	f := newFakeCache(t, baseTask("review"))
	tk := baseTicker(f, memory())
	tick(t, tk)
	tk.Now = func() time.Time { return testNow.Add(time.Hour) }
	tk.SandboxStatus = func(context.Context, string) (bool, string, string) { return false, "NoWorkerPool", "none" }
	tick(t, tk)
	got := f.get(t, "review")
	if c := got.Status.Conditions[2]; c.Reason != "NoWorkerPool" || !c.LastTransitionTime.Time.Equal(testNow) {
		t.Errorf("SandboxReady = %+v, want the first transition time", c)
	}
	if c := got.Status.Conditions[1]; c.Type != "SpecValid" || !c.LastTransitionTime.Time.Equal(testNow) {
		t.Errorf("SpecValid = %+v, want the first transition time", c)
	}
	tk.SandboxStatus = func(context.Context, string) (bool, string, string) { return true, "", "" }
	tick(t, tk)
	got = f.get(t, "review")
	wantCond(t, got, "SandboxReady", metav1.ConditionTrue, "Ready")
	if c := got.Status.Conditions[2]; !c.LastTransitionTime.Time.Equal(testNow.Add(time.Hour)) {
		t.Errorf("SandboxReady = %+v, want the new transition time", c)
	}
}

// TestTickPartialFailures proves that a cache that has not synced causes no
// write, and that a failed write of one task does not stop the next task.
func TestTickPartialFailures(t *testing.T) {
	f := newFakeCache(t, baseTask("a-fails"), baseTask("b-works"))
	tk := baseTicker(f, memory())
	f.unsynced = true
	tick(t, tk)
	if f.writes != 0 {
		t.Fatalf("writes = %d before the sync, want 0", f.writes)
	}
	f.unsynced = false
	f.fail = "a-fails"
	if err := tk.Tick(context.Background()); err == nil || !strings.Contains(err.Error(), "ns-a/a-fails") {
		t.Errorf("error = %v, want one that names the task", err)
	}
	if f.writes != 1 || len(f.get(t, "b-works").Status.Conditions) == 0 {
		t.Errorf("writes = %d, want the status of the other task", f.writes)
	}
}

// TestRun proves the first pass, the pass after a change, the gap between two
// passes, the periodic pass, and the end with the context.
func TestRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeCache(t)
		tk := baseTicker(f, memory())
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); tk.Run(ctx) }()
		at := func(d time.Duration, want int) {
			t.Helper()
			time.Sleep(d)
			synctest.Wait()
			if got := int(f.reads.Load()); got != want {
				t.Errorf("passes = %d, want %d", got, want)
			}
		}
		at(0, 1)
		f.changed <- struct{}{}
		at(changeGap-time.Second, 1)
		at(2*time.Second, 2)
		at(tickEvery, 3)
		cancel()
		<-done
	})
}

// TestStatusNamesMissingDeclaration proves that a task that names no declaration of
// its Tenant shows it, that the spec stays valid, and that a change of the Tenant
// clears the condition.
func TestStatusNamesMissingDeclaration(t *testing.T) {
	task := baseTask("review")
	task.Spec.Reach = []v1alpha1.AgentTaskReach{{Host: "api.example.com", Credential: &v1alpha1.AgentTaskReachCredential{EngineCredential: "model"}}}
	f := newFakeCache(t, task)
	tk := baseTicker(f, memory())
	tick(t, tk)
	got := f.get(t, "review")
	if msg := wantCond(t, got, "ReachResolved", metav1.ConditionFalse, "InvalidEntry"); !strings.Contains(msg, `"model"`) || !strings.Contains(msg, "no declaration") {
		t.Errorf("message = %q", msg)
	}
	wantCond(t, got, "SpecValid", metav1.ConditionTrue, "Valid")
	wantCond(t, got, "Accepted", metav1.ConditionTrue, "Accepted")

	if f.tenants[0].Spec.Pipelines == nil {
		f.tenants[0].Spec.Pipelines = &v1alpha1.TenantPipelinesSpec{}
	}
	f.tenants[0].Spec.Pipelines.Secrets = &v1alpha1.TenantSecretsSpec{Credentials: []v1alpha1.EngineCredential{
		{ID: "model", Kind: v1alpha1.EngineCredentialSecretText, Use: v1alpha1.EngineCredentialUseAgentTask},
	}}
	tick(t, tk)
	wantCond(t, f.get(t, "review"), "ReachResolved", metav1.ConditionTrue, "Resolved")

	f.tenants = nil
	tick(t, tk)
	wantCond(t, f.get(t, "review"), "Accepted", metav1.ConditionFalse, "TenantDeleted")
}
