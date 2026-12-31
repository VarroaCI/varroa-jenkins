package starts

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
)

// lockedCache lets a test edit the objects while a start waits for the lock.
type lockedCache struct {
	mu sync.Mutex
	in accept.Input
}

func (c *lockedCache) Synced() bool { return true }

func (c *lockedCache) Snapshot() accept.Input {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.in
}

// edit replaces the objects with a changed copy.
func (c *lockedCache) edit(change func(in *accept.Input)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	in := accept.Input{MaxPerTenant: c.in.MaxPerTenant}
	for i := range c.in.Tenants {
		in.Tenants = append(in.Tenants, *c.in.Tenants[i].DeepCopy())
	}
	for i := range c.in.Tasks {
		in.Tasks = append(in.Tasks, *c.in.Tasks[i].DeepCopy())
	}
	change(&in)
	c.in = in
}

type pipeFixture struct {
	*fixture
	objects *lockedCache
	forge   *fakeForge
	// api is the read of the API server. Its default answers the Tenant of objects.
	api func(name string) (*v1alpha1.Tenant, error)
	// apiReads counts these reads.
	apiReads atomic.Int32
}

// tenant returns a copy of the first Tenant after change.
func (f *pipeFixture) tenant(change func(t *v1alpha1.Tenant)) *v1alpha1.Tenant {
	out := f.objects.Snapshot().Tenants[0].DeepCopy()
	change(out)
	return out
}

func (f *pipeFixture) readTenant(_ context.Context, name string) (*v1alpha1.Tenant, error) {
	f.apiReads.Add(1)
	if f.api != nil {
		return f.api(name)
	}
	for _, t := range f.objects.Snapshot().Tenants {
		if t.Name == name {
			return t.DeepCopy(), nil
		}
	}
	return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "tenants"}, name)
}

// pipeline gives the fixture a pipeline trigger with the jobs and a cache with a lock.
func (f *fixture) pipeline(forge *fakeForge, jobs ...string) *pipeFixture {
	in := f.cache.in
	in.Tasks[0].Spec.Triggers = []v1alpha1.AgentTaskTrigger{{Type: "manual"}, {Type: v1alpha1.AgentTaskTriggerPipeline, Jobs: jobs}}
	out := &pipeFixture{fixture: f, objects: &lockedCache{in: in}, forge: forge}
	f.Cache, f.ReadTenant = out.objects, out.readTenant
	return out
}

func newPipeFixture(t *testing.T, jobs ...string) *pipeFixture {
	t.Helper()
	t.Parallel()
	return newFixture(t).pipeline(maintainerForge(), jobs...)
}

// task edits the first task.
func (f *pipeFixture) task(change func(t *v1alpha1.AgentTask)) {
	f.objects.edit(func(in *accept.Input) { change(&in.Tasks[0]) })
}

// ask is the start of the step of the run from the job tenant-a/deploy. The deadline uses
// the clock of the host, because the clock of the database decides about it.
func pipeAsk(run string) pipeapi.StartAsk {
	return pipeapi.StartAsk{
		Trigger: pipeapi.TriggerPipeline, Cause: pipeapi.CausePipeline, Tenant: "tenant-a", TenantUID: "tenant-uid", Task: "review",
		Inputs: map[string]any{"ticket": "A-1"},
		Caller: pipeapi.Caller{Cluster: "member-b", Tenant: "tenant-a", JobPath: "tenant-a/deploy", RunID: run, StepID: "s1", Attempt: 1, Wait: pipeapi.WaitWaited},
		// The branch of the build is no task branch.
		BuildClass: pipeapi.ClassNotChangeRequest, SourceBranch: "main",
		Deadline: time.Now().Add(time.Hour),
	}
}

func (f *pipeFixture) pulls() FollowUps {
	return FollowUps{Cache: f.objects, Records: f.PG, Forge: f.forge, Cluster: "core"}
}

func (f *pipeFixture) build(t *testing.T, ask pipeapi.StartAsk) PipelineStart {
	t.Helper()
	got, err := f.StartPipeline(context.Background(), ask, f.pulls())
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// want starts the ask and checks the outcome. reason is a skip reason or a refusal reason.
func (f *pipeFixture) want(t *testing.T, ask pipeapi.StartAsk, outcome Outcome, reason string) agent.Session {
	t.Helper()
	before, eventsBefore := f.counts(t)
	got := f.build(t, ask)
	have := got.Reason
	if got.Outcome == Skipped {
		have = string(got.Session.SkipReason)
	}
	if got.Outcome != outcome || have != reason {
		t.Fatalf("start of %s = %s %q, want %s %q", ask.Caller.RunID, got.Outcome, have, outcome, reason)
	}
	rows, events := f.counts(t)
	added := 0
	if outcome == Created || outcome == Skipped {
		added = 1
	}
	if rows != before+added || added == 0 && events != eventsBefore {
		t.Fatalf("start of %s added %d rows and %d events, want %d rows", ask.Caller.RunID, rows-before, events-eventsBefore, added)
	}
	return got.Session
}

func (f *pipeFixture) counts(t *testing.T) (rows, events int) {
	t.Helper()
	if err := f.pool.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM varroa.agent_sessions), (SELECT count(*) FROM varroa.agent_session_events)`).
		Scan(&rows, &events); err != nil {
		t.Fatal(err)
	}
	return rows, events
}

// hold takes the lock of the task in the namespace and returns its release.
func (f *fixture) hold(t *testing.T, namespace string) func() {
	t.Helper()
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "agenttask:"+namespace+"/review"); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// waiters waits until n transactions wait for an advisory lock.
func (f *fixture) waiters(t *testing.T, n int) {
	t.Helper()
	for range 1000 {
		waiting := 0
		if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%d starts did not wait for the lock", n)
}

type pipeResult struct {
	got PipelineStart
	err error
}

// during starts the ask, waits until it waits for the lock, runs change, and releases.
func (f *pipeFixture) during(t *testing.T, ask pipeapi.StartAsk, change func()) PipelineStart {
	t.Helper()
	release := f.hold(t, "ns-a")
	done := make(chan pipeResult, 1)
	go func() {
		got, err := f.StartPipeline(context.Background(), ask, f.pulls())
		done <- pipeResult{got, err}
	}()
	f.waiters(t, 1)
	change()
	release()
	r := <-done
	if r.err != nil {
		t.Fatal(r.err)
	}
	return r.got
}

func wantRefused(t *testing.T, got PipelineStart, reason string) {
	t.Helper()
	if !reflect.DeepEqual(got, PipelineStart{Outcome: Refused, Reason: reason}) {
		t.Errorf("start = %+v, want refused with %s and nothing else", got, reason)
	}
}

func TestPipelineStartOrder(t *testing.T) {
	const gone = pipeapi.ReasonTaskNotAvailable
	t.Run("the row names its build", func(t *testing.T) {
		f := newPipeFixture(t)
		s := f.want(t, pipeAsk("r1"), Created, "")
		snap, err := snapshot.Read(s)
		if err != nil {
			t.Fatal(err)
		}
		caller := snapshot.Caller{Cluster: "member-b", Tenant: "tenant-a", RunID: "r1", StepID: "s1", Attempt: 1, Wait: "waited"}
		trigger := snapshot.Trigger{Type: "pipeline", Index: 1, Key: "pipeline:r1:s1:a1"}
		if s.State != agent.StateRunning || s.Trigger != "pipeline" || s.PullRequest != nil || snap.Trigger != trigger || snap.Caller == nil ||
			*snap.Caller != caller || snap.RequestedBy != "run:tenant-a/r1" || snap.Inputs["ticket"] != "A-1" || snap.Cause != "" {
			t.Errorf("row = %+v, snapshot = %+v", s, snap)
		}
		if err := snapshot.Known(s); err != nil {
			t.Errorf("the supervisor does not take the row: %v", err)
		}
	})
	t.Run("a later join does not change the session", func(t *testing.T) {
		f := newPipeFixture(t)
		first := f.want(t, pipeAsk("r1"), Created, "")
		again := pipeAsk("r1")
		again.Caller.Wait, again.Inputs = pipeapi.WaitStarted, map[string]any{"ticket": "B-2"}
		if got := f.want(t, again, Existing, ""); got.ID != first.ID {
			t.Errorf("session = %s, want %s", got.ID, first.ID)
		}
		if stored, err := f.PG.GetSession(context.Background(), first.ID); err != nil || !reflect.DeepEqual(stored.Context["caller"], jsonCaller("waited")) {
			t.Errorf("caller = %v, %v", stored.Context["caller"], err)
		}
	})
	t.Run("a disabled task still answers its first run", func(t *testing.T) {
		f := newPipeFixture(t)
		first := f.want(t, pipeAsk("r1"), Created, "")
		off := false
		f.task(func(t *v1alpha1.AgentTask) { t.Spec.Enabled = &off })
		if got := f.want(t, pipeAsk("r1"), Existing, ""); got.ID != first.ID {
			t.Errorf("session = %s, want the first one", got.ID)
		}
		f.want(t, pipeAsk("r2"), Refused, gone)
	})
	t.Run("a key of another caller", func(t *testing.T) {
		f := newPipeFixture(t)
		f.want(t, pipeAsk("r1"), Created, "")
		other := pipeAsk("r1")
		other.Caller.Cluster = "core"
		f.want(t, other, Refused, gone)
	})
	t.Run("each refusal has one message", func(t *testing.T) {
		for name, change := range map[string]func(f *pipeFixture, ask *pipeapi.StartAsk){
			"no such task":                func(_ *pipeFixture, a *pipeapi.StartAsk) { a.Task = "other" },
			"no such tenant":              func(_ *pipeFixture, a *pipeapi.StartAsk) { a.Tenant, a.Caller.Tenant = "gone", "gone" },
			"a new Tenant object":         func(_ *pipeFixture, a *pipeapi.StartAsk) { a.TenantUID = "old-uid" },
			"a job that is not listed":    func(_ *pipeFixture, a *pipeapi.StartAsk) { a.Caller.JobPath = "tenant-a/release" },
			"a job with no tenant folder": func(_ *pipeFixture, a *pipeapi.StartAsk) { a.Caller.JobPath = "deploy" },
			"a task with no trigger": func(f *pipeFixture, _ *pipeapi.StartAsk) {
				f.task(func(t *v1alpha1.AgentTask) { t.Spec.Triggers = nil })
			},
			"a disabled task": func(f *pipeFixture, _ *pipeapi.StartAsk) {
				f.task(func(t *v1alpha1.AgentTask) { t.Spec.Enabled = new(bool) })
			},
			"a task that is not accepted": func(f *pipeFixture, _ *pipeapi.StartAsk) {
				f.objects.edit(func(in *accept.Input) { in.MaxPerTenant = 0 })
			},
			"an entry with a star in the middle": func(f *pipeFixture, _ *pipeapi.StartAsk) {
				f.task(func(t *v1alpha1.AgentTask) { t.Spec.Triggers[1].Jobs = []string{"dep*oy", "*"} })
			},
		} {
			t.Run(name, func(t *testing.T) {
				f := newPipeFixture(t, "deploy")
				ask := pipeAsk("r1")
				change(f, &ask)
				wantRefused(t, f.build(t, ask), gone)
				if rows, _ := f.counts(t); rows != 0 {
					t.Errorf("%d rows after a refusal", rows)
				}
			})
		}
	})
	t.Run("a change during the wait for the lock", func(t *testing.T) {
		move := func(in *accept.Input) {
			in.Tenants[0].Spec.Namespaces = append(in.Tenants[0].Spec.Namespaces, "ns-b")
			in.Tasks[0].Namespace, in.Tasks[0].UID = "ns-b", "uid-2"
		}
		for name, change := range map[string]func(in *accept.Input){
			"an edit applies":                     func(in *accept.Input) { in.Tasks[0].Spec.Triggers[1].Jobs = []string{"release"} },
			"the task moves to another namespace": move,
			"the Tenant object changes":           func(in *accept.Input) { in.Tenants[0].UID = "new-uid" },
		} {
			t.Run(name, func(t *testing.T) {
				f := newPipeFixture(t)
				got := f.during(t, pipeAsk("r1"), func() { f.objects.edit(change) })
				wantRefused(t, got, gone)
				if rows, _ := f.counts(t); rows != 0 {
					t.Errorf("%d rows after a refusal", rows)
				}
			})
		}
		f := newPipeFixture(t)
		got := f.during(t, pipeAsk("r1"), func() { f.task(func(t *v1alpha1.AgentTask) { t.Spec.Goal = "new goal" }) })
		if snap, err := snapshot.Read(got.Session); err != nil || got.Outcome != Created || snap.Goal != "new goal" {
			t.Errorf("start = %s, goal %q, %v; want the edited task", got.Outcome, snap.Goal, err)
		}
	})
	t.Run("a limit gives a skipped row", func(t *testing.T) {
		f := newPipeFixture(t)
		f.want(t, pipeAsk("r1"), Created, "")
		s := f.want(t, pipeAsk("r2"), Skipped, string(agent.SkipConcurrency))
		f.wantDone(t, s, agent.StateSkipped)
		if snap, err := snapshot.Read(s); err != nil || snap.Caller == nil || snap.Caller.RunID != "r2" {
			t.Errorf("snapshot = %+v, %v; want the caller on a skipped row", snap, err)
		}
		if got := f.want(t, pipeAsk("r2"), Existing, ""); got.State != agent.StateSkipped {
			t.Errorf("a repeat = %s, want the skipped row", got.State)
		}
		f.ready = false
		f.task(func(t *v1alpha1.AgentTask) { t.Spec.Limits = &v1alpha1.AgentTaskLimits{Concurrency: 5} })
		f.want(t, pipeAsk("r3"), Skipped, string(agent.SkipSandboxUnavailable))
		f.task(func(t *v1alpha1.AgentTask) { t.Spec.Limits.RunsPerDay = 1 })
		f.want(t, pipeAsk("r4"), Skipped, string(agent.SkipRunsDay))
	})
	t.Run("the kill switch gives a skipped row", func(t *testing.T) {
		f := newPipeFixture(t)
		f.settings.Paused = true
		f.want(t, pipeAsk("r1"), Skipped, string(agent.SkipKillSwitch))
		// The trigger comes before the kill switch.
		f.task(func(t *v1alpha1.AgentTask) { t.Spec.Triggers = nil })
		f.want(t, pipeAsk("r2"), Refused, gone)
	})
	t.Run("a pipeline start uses its own order", func(t *testing.T) {
		// Create drops a second start of one key in 24 hours, and a disabled task.
		f := newPipeFixture(t)
		f.start(t, "cron:1", Facts{}, Created)
		f.start(t, "cron:1", Facts{}, Dropped)
		f.want(t, pipeAsk("r1"), Skipped, string(agent.SkipConcurrency))
		f.want(t, pipeAsk("r1"), Existing, "")
	})
	t.Run("the task is in the second namespace of its Tenant", func(t *testing.T) {
		f := newPipeFixture(t)
		f.objects.edit(func(in *accept.Input) {
			in.Tenants[0].Spec.Namespaces = []string{"ns-a", "ns-b"}
			in.Tasks[0].Namespace = "ns-b"
		})
		s := f.want(t, pipeAsk("r1"), Created, "")
		if snap, err := snapshot.Read(s); err != nil || snap.Task.Namespace != "ns-b" || s.Principal != "agent:ns-b/tenant-a/tasks/review" {
			t.Errorf("row of %s in %s, %v; want ns-b", s.Principal, snap.Task.Namespace, err)
		}
	})
	t.Run("a cache that has not synced gives no answer", func(t *testing.T) {
		f := newPipeFixture(t)
		f.Cache = &fakeCache{in: f.cache.in, unsynced: true}
		if _, err := f.StartPipeline(context.Background(), pipeAsk("r1"), f.pulls()); err != ErrNotSynced { //nolint:errorlint // The caller compares the same value.
			t.Errorf("err = %v, want ErrNotSynced", err)
		}
	})
}

func jsonCaller(wait string) map[string]any {
	return map[string]any{"cluster": "member-b", "tenant": "tenant-a", "runID": "r1", "stepID": "s1", "attempt": float64(1), "wait": wait}
}

// TestBuildRevision checks which rows hold the revision of the build, and which ones say
// that they use the ref of the task.
func TestBuildRevision(t *testing.T) {
	const repo = "https://git.example.com/a/b"
	commit := strings.Repeat("c", 40)
	revision := func(repository, ref, commit string) *pipeapi.Revision {
		return &pipeapi.Revision{Repository: repository, Ref: ref, Commit: commit}
	}
	same := revision(repo+".git", "refs/heads/main", commit)
	for name, tc := range map[string]struct {
		workspace bool
		trusted   *pipeapi.Revision
		build     *snapshot.BuildRevision
		event     bool
	}{
		"the workspace repository":     {true, same, &snapshot.BuildRevision{Ref: "refs/heads/main", Commit: commit}, false},
		"another repository":           {true, revision("https://git.example.com/a/tools", "refs/heads/main", commit), nil, true},
		"no repository":                {true, revision("", "refs/heads/main", commit), nil, true},
		"a ref and no commit":          {true, revision(repo, "refs/heads/main", ""), nil, true},
		"a commit and no ref":          {true, revision(repo, "", commit), nil, true},
		"a short commit":               {true, revision(repo, "refs/heads/main", "c1"), nil, true},
		"a ref that is no full ref":    {true, revision(repo, "main", commit), nil, true},
		"no trusted revision":          {true, nil, nil, true},
		"a task that has no workspace": {false, same, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPipeFixture(t)
			if tc.workspace {
				f.task(func(t *v1alpha1.AgentTask) {
					t.Spec.Workspace = &v1alpha1.AgentTaskWorkspace{Repository: repo, Ref: "main"}
				})
			}
			ask := pipeAsk("r1")
			ask.Trusted = tc.trusted
			ask.Inputs = map[string]any{"commit": "c9", "ref": "evil"}
			s := f.want(t, ask, Created, "")
			if snap, err := snapshot.Read(s); err != nil || !reflect.DeepEqual(snap.Build, tc.build) {
				t.Errorf("build = %+v, %v; want %+v", snap.Build, err, tc.build)
			}
			evs, err := f.PG.Events(context.Background(), s.ID, 0, 10)
			if err != nil {
				t.Fatal(err)
			}
			want := `{"phase":"task_ref","message":"` + taskRefMessage + `"}`
			if tc.event != (len(evs) == 1) || tc.event && !sameJSON(t, evs[0].Payload, want) {
				t.Errorf("events = %+v, want the message %t", evs, tc.event)
			}
		})
	}
}

func TestUIDMismatchTakesNoLock(t *testing.T) {
	f := newPipeFixture(t)
	release := f.hold(t, "ns-a")
	defer release()
	ask := pipeAsk("r1")
	ask.TenantUID = types.UID("other")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	got, err := f.StartPipeline(ctx, ask, f.pulls())
	if err != nil {
		t.Fatalf("the refusal waited for the lock: %v", err)
	}
	wantRefused(t, got, pipeapi.ReasonTaskNotAvailable)
}

func TestJobMatches(t *testing.T) {
	for _, tc := range []struct {
		jobs []string
		path string
		want bool
	}{
		{[]string{"deploy"}, "payments/deploy", true},
		{[]string{"deploy"}, "deploy", false},
		{[]string{"deploy"}, "search/deploy", false},
		{[]string{"deploy"}, "payments-eu/deploy", false},
		{[]string{"deploy"}, "payments/deploy/main", false},
		{nil, "payments/deploy", true},
		{nil, "deploy", false},
		{nil, "search/deploy", false},
		{nil, "payments-eu/deploy", false},
		{nil, "payments/", false},
		{[]string{"app/*"}, "payments/app/main", true},
		{[]string{"app/*"}, "payments/app/x/y", true},
		{[]string{"app/*"}, "payments/app", false},
		{[]string{"app/*"}, "payments/application/main", false},
		{[]string{"other", "deploy"}, "payments/deploy", true},
		{[]string{"a*c"}, "payments/abc", false},
		{[]string{"a/*/c"}, "payments/a/b/c", false},
		{[]string{"a*/*"}, "payments/a*/c", false},
		{[]string{"*"}, "payments/deploy", false},
		{[]string{"/*"}, "payments//x", false},
		{[]string{"payments/deploy"}, "payments/deploy", false},
	} {
		if got := jobMatches(tc.jobs, "payments", tc.path); got != tc.want {
			t.Errorf("jobMatches(%q, %q) = %t, want %t", tc.jobs, tc.path, got, tc.want)
		}
	}
}

// TestForeignCallerIsRefused sends the ask to the start check with no check of the recorder.
func TestForeignCallerIsRefused(t *testing.T) {
	f := newPipeFixture(t)
	f.objects.edit(func(in *accept.Input) {
		in.Tenants = []v1alpha1.Tenant{
			{ObjectMeta: metav1.ObjectMeta{Name: "alpha", UID: "alpha-uid"}, Spec: v1alpha1.TenantSpec{Namespaces: []string{"ns-a"}, Pipelines: &v1alpha1.TenantPipelinesSpec{}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "beta", UID: "beta-uid"}, Spec: v1alpha1.TenantSpec{Namespaces: []string{"ns-b"}, Pipelines: &v1alpha1.TenantPipelinesSpec{}}},
		}
		in.Tasks[0].Namespace, in.Tasks[0].Spec.TenantRef.Name = "ns-b", "beta"
		in.Tasks[0].Spec.Triggers[1].Jobs = []string{"deploy", "alpha/deploy"}
	})
	ask := pipeAsk("r1")
	ask.Tenant, ask.TenantUID = "beta", "beta-uid"
	ask.Caller.Tenant, ask.Caller.JobPath = "alpha", "alpha/deploy"
	f.want(t, ask, Refused, pipeapi.ReasonTaskNotAvailable)
	// A caller that names a job of the other tenant gets nothing too.
	ask.Caller.JobPath = "beta/deploy"
	f.want(t, ask, Refused, pipeapi.ReasonTaskNotAvailable)
	ask.Caller.Tenant = "beta"
	f.want(t, ask, Created, "")
}

// export makes the Tenant object of the task export it to the tenant alpha.
func (f *pipeFixture) export() {
	f.objects.edit(func(in *accept.Input) {
		in.Tenants[0].Spec.Pipelines.Exports = []v1alpha1.TenantExport{{Tasks: []string{"review"}, Callers: []string{"alpha"}}}
	})
}

// foreignAsk is the start of the step from the job alpha/deploy.
func foreignAsk() pipeapi.StartAsk {
	ask := pipeAsk("r1")
	ask.Caller.Tenant, ask.Caller.JobPath = "alpha", "alpha/deploy"
	return ask
}

func TestExportUnderTheLock(t *testing.T) {
	const gone = pipeapi.ReasonTaskNotAvailable
	t.Run("An export that ended before the lock", func(t *testing.T) {
		f := newPipeFixture(t)
		f.export()
		before, _ := f.counts(t)
		wantRefused(t, f.during(t, foreignAsk(), func() {
			f.objects.edit(func(in *accept.Input) { in.Tenants[0].Spec.Pipelines.Exports = nil })
		}), gone)
		if after, _ := f.counts(t); after != before {
			t.Error("the refused start wrote a row")
		}
	})
	t.Run("The export decides for a job that `jobs` does not hold", func(t *testing.T) {
		f := newPipeFixture(t, "release")
		f.export()
		f.want(t, foreignAsk(), Created, "")
		// The export gives no right to a job of the own tenant.
		f.want(t, pipeAsk("r2"), Refused, gone)
	})
	t.Run("An export does not replace the trigger", func(t *testing.T) {
		f := newPipeFixture(t)
		f.export()
		f.task(func(t *v1alpha1.AgentTask) {
			t.Spec.Triggers = []v1alpha1.AgentTaskTrigger{{Type: "cron", Schedule: "0 3 * * *"}}
		})
		f.want(t, foreignAsk(), Refused, gone)
	})
	t.Run("The run belongs to the tenant of the task", func(t *testing.T) {
		f := newPipeFixture(t)
		f.export()
		s := f.want(t, foreignAsk(), Created, "")
		snap, err := snapshot.Read(s)
		if err != nil || s.Tenant != "tenant-a" || s.Principal != principal || snap.Caller == nil || snap.Caller.Tenant != "alpha" {
			t.Errorf("row of %s for %s, caller %+v, %v; want %s for tenant-a from alpha", s.Principal, s.Tenant, snap.Caller, err, principal)
		}
		// It holds the only place of the task for each caller.
		f.want(t, pipeAsk("r2"), Skipped, string(agent.SkipConcurrency))
	})
	for name, exports := range map[string][]v1alpha1.TenantExport{
		"no export":                      nil,
		"an export of another task":      {{Tasks: []string{"scan"}, Callers: []string{"alpha"}}},
		"an export to another tenant":    {{Tasks: []string{"review"}, Callers: []string{"payments"}}},
		"two entries with one half each": {{Tasks: []string{"review"}, Callers: []string{"payments"}}, {Tasks: []string{"scan"}, Callers: []string{"alpha"}}},
		"a pattern":                      {{Tasks: []string{"re*", "**"}, Callers: []string{"alpha"}}},
		"an export of a job":             {{Job: "review", Callers: []string{"alpha"}}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPipeFixture(t)
			f.objects.edit(func(in *accept.Input) { in.Tenants[0].Spec.Pipelines.Exports = exports })
			f.want(t, foreignAsk(), Refused, gone)
		})
	}
	t.Run("a Tenant that was created again", func(t *testing.T) {
		f := newPipeFixture(t)
		f.export()
		f.objects.edit(func(in *accept.Input) { in.Tenants[0].UID = "tenant-uid-2" })
		f.want(t, foreignAsk(), Refused, gone)
	})
}

// TestExportIsReadFromTheAPI gives the start a cache that still holds an export that ended.
func TestExportIsReadFromTheAPI(t *testing.T) {
	const gone = pipeapi.ReasonTaskNotAvailable
	ended := func(t *v1alpha1.Tenant) { t.Spec.Pipelines.Exports = nil }
	for name, api := range map[string]func(f *pipeFixture) (*v1alpha1.Tenant, error){
		"the export ended": func(f *pipeFixture) (*v1alpha1.Tenant, error) { return f.tenant(ended), nil },
		"the Tenant was made anew": func(f *pipeFixture) (*v1alpha1.Tenant, error) {
			return f.tenant(func(t *v1alpha1.Tenant) { t.UID = "tenant-uid-2" }), nil
		},
		"the namespace left": func(f *pipeFixture) (*v1alpha1.Tenant, error) {
			return f.tenant(func(t *v1alpha1.Tenant) { t.Spec.Namespaces = nil }), nil
		},
		"the Tenant is gone": func(*pipeFixture) (*v1alpha1.Tenant, error) {
			return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "tenants"}, "tenant-a")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPipeFixture(t)
			f.export()
			f.api = func(string) (*v1alpha1.Tenant, error) { return api(f) }
			f.want(t, foreignAsk(), Refused, gone)
			if rows, _ := f.counts(t); rows != 0 {
				t.Errorf("%d rows after the refusal", rows)
			}
			// The own tenant uses the cache.
			reads := f.apiReads.Load()
			f.want(t, pipeAsk("r2"), Created, "")
			if f.apiReads.Load() != reads {
				t.Error("a start of the own tenant read the API server")
			}
		})
	}
	for name, cached := range map[string]func(in *accept.Input){
		"the cache holds the old Tenant object": func(in *accept.Input) {
			in.Tenants[0].UID, in.Tenants[0].Spec.Pipelines.Exports = "tenant-uid-old", nil
		},
		"the cache holds no Tenant": func(in *accept.Input) { in.Tenants = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := newPipeFixture(t)
			f.export()
			fresh := f.tenant(func(*v1alpha1.Tenant) {})
			f.api = func(string) (*v1alpha1.Tenant, error) { return fresh, nil }
			f.objects.edit(cached)
			first := f.want(t, foreignAsk(), Created, "")
			f.end(t, first)
			// The recorder can know the Tenant object of the own tenant first too.
			f.want(t, pipeAsk("r2"), Created, "")
		})
	}
	t.Run("a repeat gets its session after the Tenant is gone", func(t *testing.T) {
		f := newPipeFixture(t)
		f.export()
		foreign := f.want(t, foreignAsk(), Created, "")
		f.end(t, foreign)
		own := f.want(t, pipeAsk("r2"), Created, "")
		f.objects.edit(func(in *accept.Input) { in.Tenants, in.Tasks = nil, nil })
		reads := f.apiReads.Load()
		if got := f.want(t, foreignAsk(), Existing, ""); got.ID != foreign.ID {
			t.Errorf("session = %s, want %s", got.ID, foreign.ID)
		}
		if got := f.want(t, pipeAsk("r2"), Existing, ""); got.ID != own.ID {
			t.Errorf("session = %s, want %s", got.ID, own.ID)
		}
		if f.apiReads.Load() != reads {
			t.Error("a repeat read the API server")
		}
		// Another caller of the key learns nothing.
		other := foreignAsk()
		other.Caller.Tenant = "payments"
		f.want(t, other, Refused, gone)
	})
	t.Run("the export is newer than the cache", func(t *testing.T) {
		f := newPipeFixture(t)
		fresh := f.tenant(func(t *v1alpha1.Tenant) {
			t.Spec.Pipelines.Exports = []v1alpha1.TenantExport{{Tasks: []string{"review"}, Callers: []string{"alpha"}}}
		})
		f.api = func(string) (*v1alpha1.Tenant, error) { return fresh, nil }
		f.want(t, foreignAsk(), Created, "")
	})
	t.Run("a repeat gets its session after the end of the export", func(t *testing.T) {
		f := newPipeFixture(t)
		f.export()
		first := f.want(t, foreignAsk(), Created, "")
		f.api = func(string) (*v1alpha1.Tenant, error) { return f.tenant(ended), nil }
		if got := f.want(t, foreignAsk(), Existing, ""); got.ID != first.ID {
			t.Errorf("session = %s, want %s", got.ID, first.ID)
		}
	})
	t.Run("a follow-up with no export reads no forge", func(t *testing.T) {
		f, ask := roundFixture(t)
		f.export()
		ask.Caller = foreignAsk().Caller
		f.api = func(string) (*v1alpha1.Tenant, error) { return f.tenant(ended), nil }
		f.want(t, ask, Refused, gone)
		if len(f.forge.pulls) != 0 {
			t.Errorf("%d forge reads before the refusal", len(f.forge.pulls))
		}
		f.api = nil
		f.want(t, ask, Created, "")
		if len(f.forge.pulls) == 0 {
			t.Error("the permitted follow-up read no forge")
		}
		// The end of the export takes no session from a repeat.
		f.api = func(string) (*v1alpha1.Tenant, error) { return f.tenant(ended), nil }
		f.want(t, ask, Existing, "")
	})
}

// TestTenantReadWithNoAnswer has an API server that fails. The start gets no reply and
// makes no row, so the recorder can ask again.
func TestTenantReadWithNoAnswer(t *testing.T) {
	for name, fault := range map[string]error{"an error": errors.New("the API server is down"), "the time limit": context.DeadlineExceeded} {
		for good, place := range map[int32]string{0: "before the lock", 1: "under the lock"} {
			t.Run(name+" "+place, func(t *testing.T) {
				f, ask := roundFixture(t)
				f.export()
				ask.Caller = foreignAsk().Caller
				before, _ := f.counts(t)
				f.api = func(string) (*v1alpha1.Tenant, error) {
					if f.apiReads.Load() > good {
						return nil, fault
					}
					return f.tenant(func(*v1alpha1.Tenant) {}), nil
				}
				responder := PipelineResponder{Creator: f.Creator, FollowUps: f.pulls(), Now: f.Now, Logger: quiet}
				if reply, ok := responder.Start(context.Background(), ask); ok {
					t.Fatalf("reply = %+v, want none", reply)
				}
				if after, _ := f.counts(t); after != before || f.apiReads.Load() != good+1 || len(f.forge.pulls) != int(good) {
					t.Errorf("%d new rows, %d API reads, and %d forge reads; want 0, %d, and %d", after-before, f.apiReads.Load(), len(f.forge.pulls), good+1, good)
				}
				// The lock is free, and the next ask makes the one session.
				f.api = nil
				first := f.want(t, ask, Created, "")
				f.api = func(string) (*v1alpha1.Tenant, error) { return nil, fault }
				if got := f.want(t, ask, Existing, ""); got.ID != first.ID {
					t.Errorf("session = %s, want %s", got.ID, first.ID)
				}
			})
		}
	}
}

// TestPipelineUsesOneConnection checks that a start on a task branch completes on a pool
// with one connection.
func TestPipelineUsesOneConnection(t *testing.T) {
	f, ask := roundFixture(t)
	cfg := f.pool.Config()
	cfg.MaxConns = 1
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	one, err := newPool(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	if f.PG, err = store.FromPool(ctx, one, store.Options{Now: f.Now}); err != nil {
		t.Fatal(err)
	}
	f.Settings = func(ctx context.Context, tx pgx.Tx) (agent.Settings, error) {
		return f.PG.GetSettingsTx(ctx, tx, agent.ScopeGlobal)
	}
	if got, err := f.StartPipeline(ctx, ask, f.pulls()); err != nil || got.Outcome != Created {
		t.Fatalf("start = %s, %v", got.Outcome, err)
	}
}
