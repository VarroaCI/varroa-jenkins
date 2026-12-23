package starts

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/testdb"
)

const principal = "agent:ns-a/tenant-a/tasks/review"

var noon = time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

type fakeCache struct {
	in       accept.Input
	unsynced bool
}

func (f *fakeCache) Snapshot() accept.Input { return f.in }
func (f *fakeCache) Synced() bool           { return !f.unsynced }

type fixture struct {
	*Creator
	pool     *pgxpool.Pool
	cache    *fakeCache
	settings agent.Settings
	ready    bool
	now      time.Time
	mu       sync.Mutex
	notices  []map[string]any
}

// newFixture returns a creator with one accepted task and a ready sandbox.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	pool, _ := testdb.FreshDB(t)
	f := &fixture{ready: true, now: noon, pool: pool}
	clock := func() time.Time { return f.now }
	pg, err := store.FromPool(context.Background(), pool, store.Options{Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	f.cache = &fakeCache{in: accept.Input{
		MaxPerTenant: 20,
		Tenants: []v1alpha1.Tenant{{
			ObjectMeta: metav1.ObjectMeta{Name: "tenant-a", UID: "tenant-uid"},
			Spec:       v1alpha1.TenantSpec{Namespaces: []string{"ns-a"}, Pipelines: &v1alpha1.TenantPipelinesSpec{}},
		}},
		Tasks: []v1alpha1.AgentTask{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "review", UID: "uid-1", Generation: 3},
			Spec: v1alpha1.AgentTaskSpec{
				TenantRef: v1alpha1.AgentTaskTenantRef{Name: "tenant-a"}, Model: "m", Goal: "goal", Command: []string{"run"},
				Image: "registry.example.com/agent@sha256:" + strings.Repeat("a", 64),
			},
		}},
	}}
	f.Creator = &Creator{
		PG: pg, Cache: f.cache, Cluster: "core", Now: clock,
		Settings: func(context.Context, pgx.Tx) (agent.Settings, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.settings, nil
		},
		SandboxReady: func(context.Context, string) (bool, string) { return f.ready, "SubstrateUnreachable" },
		Validate:     validate.Options{MaxTimeout: time.Hour, MaxCPU: resource.MustParse("2"), MaxMemory: resource.MustParse("4Gi")},
		Publish: func(subject string, data []byte) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			var n map[string]any
			err := json.Unmarshal(data, &n)
			n["subject"] = subject
			f.notices = append(f.notices, n)
			return err
		},
	}
	return f
}

func request(key string) startreq.StartRequest {
	return startreq.StartRequest{
		Namespace: "ns-a", Name: "review", Tenant: "tenant-a", TenantUID: "tenant-uid",
		TriggerType: "cron", TriggerIndex: 1, TriggerKey: key, Inputs: map[string]any{"ticket": "A-1"},
	}
}

func (f *fixture) start(t *testing.T, key string, facts Facts, want Outcome) agent.Session {
	t.Helper()
	s, got, err := f.Create(context.Background(), request(key), facts)
	if err != nil || got != want {
		t.Fatalf("%s = %q, %v; want %q", key, got, err, want)
	}
	return s
}

func (f *fixture) wantSkip(t *testing.T, key string, facts Facts, reason agent.SkipReason) {
	t.Helper()
	s := f.start(t, key, facts, Skipped)
	if s.State != agent.StateSkipped || s.SkipReason != reason {
		t.Errorf("%s = %s %s, want skipped %s", key, s.State, s.SkipReason, reason)
	}
	f.wantDone(t, s, agent.StateSkipped)
	if snap, err := snapshot.Read(s); err != nil || snap.TenantUID != "tenant-uid" {
		t.Errorf("%s has the Tenant UID %q, %v", key, snap.TenantUID, err)
	}
}

// wantDone checks the state and that one done event is the whole transcript.
func (f *fixture) wantDone(t *testing.T, s agent.Session, state agent.SessionState) {
	t.Helper()
	got, err := f.PG.GetSession(context.Background(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := f.PG.Events(context.Background(), s.ID, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != state || got.EndedAt == nil || len(evs) != 1 || evs[0].Type != agent.EventDone || !strings.Contains(string(evs[0].Payload), string(state)) {
		t.Errorf("run = %s ended %v, events = %+v; want %s with one done event", got.State, got.EndedAt, evs, state)
	}
}

func (f *fixture) limits(l v1alpha1.AgentTaskLimits) { f.cache.in.Tasks[0].Spec.Limits = &l }

func (f *fixture) state(t *testing.T, s agent.Session) agent.SessionState {
	t.Helper()
	got, err := f.PG.GetSession(context.Background(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got.State
}

func (f *fixture) end(t *testing.T, s agent.Session) {
	t.Helper()
	if _, err := f.PG.EndSession(context.Background(), s.ID, store.EndInput{State: agent.StateCompleted}); err != nil {
		t.Fatal(err)
	}
}

func TestCreateWritesTheRow(t *testing.T) {
	f := newFixture(t)
	s := f.start(t, "cron:1", Facts{Forge: &snapshot.ForgeContext{Forge: "gitea"}, Fork: true}, Created)
	got, err := f.PG.GetSession(context.Background(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != agent.KindAgentTask || got.Principal != principal || got.Tenant != "tenant-a" || got.Cluster != "core" || got.Trigger != "cron" ||
		got.Provider != "" || got.Model != "m" || got.KeySource != agent.KeySourceTenant || got.DataSharing != agent.DataMetadata ||
		got.State != agent.StateRunning || got.LeaseOwner != "" || !got.StartedAt.Equal(noon) {
		t.Errorf("row = %+v", got)
	}
	snap, err := snapshot.Read(got)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Task.Generation != 3 || snap.Trigger != (snapshot.Trigger{Type: "cron", Index: 1, Key: "cron:1"}) || snap.Inputs["ticket"] != "A-1" ||
		snap.Goal != "goal" || !snap.Fork || snap.Forge == nil || snap.TenantUID != "tenant-uid" {
		t.Errorf("snapshot = %+v", snap)
	}
	if len(f.notices) != 1 || f.notices[0]["state"] != "running" || f.notices[0]["session_id"] != s.ID.String() {
		t.Errorf("notices = %v", f.notices)
	}
}

// TestCreateTakesANUL covers a text that a jsonb column refuses.
func TestCreateTakesANUL(t *testing.T) {
	f := newFixture(t)
	r := request("webhook:1")
	r.Inputs = map[string]any{"a\x00": []any{map[string]any{"b": "x\x00y"}, 1.5}}
	s, got, err := f.Create(context.Background(), r, Facts{})
	if err != nil || got != Created {
		t.Fatalf("Create = %q, %v", got, err)
	}
	snap, err := snapshot.Read(s)
	if err != nil {
		t.Fatal(err)
	}
	if list, _ := snap.Inputs["a\uFFFD"].([]any); len(list) != 2 || list[0].(map[string]any)["b"] != "x\uFFFDy" || list[1] != 1.5 {
		t.Errorf("inputs = %v", snap.Inputs)
	}
}

func TestCreateOneRowForEachKey(t *testing.T) {
	f := newFixture(t)
	f.limits(v1alpha1.AgentTaskLimits{Concurrency: 5})
	outcomes := make(chan Outcome, 8)
	var wg sync.WaitGroup
	for range cap(outcomes) {
		wg.Go(func() {
			_, got, err := f.Create(context.Background(), request("cron:1"), Facts{})
			if err != nil {
				t.Error(err)
			}
			outcomes <- got
		})
	}
	wg.Wait()
	close(outcomes)
	created := 0
	for got := range outcomes {
		if got == Created {
			created++
		}
	}
	if created != 1 {
		t.Errorf("created = %d, want 1", created)
	}
	f.now = noon.Add(keyWindow - time.Second)
	f.start(t, "cron:1", Facts{}, Dropped)
	f.now = noon.Add(keyWindow + time.Second)
	f.start(t, "cron:1", Facts{}, Created)
}

func TestCreateDrops(t *testing.T) {
	f := newFixture(t)
	for name, edit := range map[string]func(r *startreq.StartRequest){
		"no Tenant UID":  func(r *startreq.StartRequest) { r.TenantUID = "" },
		"no trigger key": func(r *startreq.StartRequest) { r.TriggerKey = "" },
	} {
		r := request("cron:1")
		edit(&r)
		if _, _, err := f.Create(context.Background(), r, Facts{}); err == nil {
			t.Errorf("%s gave no error", name)
		}
	}
	f.cache.unsynced = true
	if _, _, err := f.Create(context.Background(), request("cron:1"), Facts{}); !errors.Is(err, ErrNotSynced) {
		t.Errorf("error = %v, want ErrNotSynced", err)
	}
	f.cache.unsynced = false

	off := false
	task, tenant := &f.cache.in.Tasks[0], &f.cache.in.Tenants[0]
	// The kill switch is on, so a row would show that a check ran too late.
	f.settings.Paused = true
	task.Spec.Enabled = &off
	f.start(t, "disabled", Facts{}, Dropped)
	task.Spec.Enabled = nil
	tenant.Spec.Namespaces = []string{"ns-b"}
	f.start(t, "not accepted", Facts{}, Dropped)
	tenant.Spec.Namespaces = []string{"ns-a"}
	tenant.UID = "tenant-new"
	f.start(t, "another Tenant object", Facts{}, Dropped)
}

// TestCreateReadsSettingsUnderTheLock checks that a kill switch set while a
// start waits for the lock applies to that start.
func TestCreateReadsSettingsUnderTheLock(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// Another transaction holds the create lock of the task.
	holder, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "agenttask:ns-a/review"); err != nil {
		t.Fatal(err)
	}
	type result struct {
		s   agent.Session
		out Outcome
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, out, err := f.Create(ctx, request("cron:1"), Facts{})
		done <- result{s, out, err}
	}()
	// Wait until the start blocks on the lock.
	waiting := 0
	for i := 0; i < 500 && waiting == 0; i++ {
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if waiting == 0 {
		t.Fatal("the start did not wait for the lock")
	}
	f.mu.Lock()
	f.settings.Paused = true
	f.mu.Unlock()
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil || r.out != Skipped || r.s.SkipReason != agent.SkipKillSwitch {
		t.Errorf("start = %q %q, %v; want skipped with %q", r.out, r.s.SkipReason, r.err, agent.SkipKillSwitch)
	}
}

// TestCreateUsesOneConnection checks that a start completes on a pool with one
// connection. A second connection under the lock would wait without an end.
func TestCreateUsesOneConnection(t *testing.T) {
	f := newFixture(t)
	cfg := f.pool.Config()
	cfg.MaxConns = 1
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if f.PG, err = store.FromPool(ctx, pool, store.Options{Now: f.Now}); err != nil {
		t.Fatal(err)
	}
	paused := true
	if _, err := f.PG.PutSettings(ctx, agent.ScopeGlobal, store.SettingsPatch{Paused: &paused}, "admin"); err != nil {
		t.Fatal(err)
	}
	f.Settings = func(ctx context.Context, tx pgx.Tx) (agent.Settings, error) {
		return f.PG.GetSettingsTx(ctx, tx, agent.ScopeGlobal)
	}
	s, out, err := f.Create(ctx, request("cron:1"), Facts{})
	if err != nil || out != Skipped || s.SkipReason != agent.SkipKillSwitch {
		t.Errorf("start = %q %q, %v; want skipped with %q", out, s.SkipReason, err, agent.SkipKillSwitch)
	}
}

// TestCreateAsksTheSandboxOnce checks that no call to the operator runs under the
// lock: the settings are the first read under it.
func TestCreateAsksTheSandboxOnce(t *testing.T) {
	f := newFixture(t)
	calls, locked := 0, false
	settings := f.Settings
	f.Settings = func(ctx context.Context, tx pgx.Tx) (agent.Settings, error) {
		locked = true
		return settings(ctx, tx)
	}
	f.SandboxReady = func(context.Context, string) (bool, string) {
		if calls++; locked {
			t.Error("the sandbox is asked under the lock")
		}
		return true, ""
	}
	f.start(t, "once", Facts{}, Created)
	if calls != 1 {
		t.Errorf("calls = %d, want 1", calls)
	}
}

// TestCreateSkips checks each reason in the order of the checks: each case also
// holds the conditions of the later cases.
func TestCreateSkips(t *testing.T) {
	f := newFixture(t)
	f.limits(v1alpha1.AgentTaskLimits{Concurrency: 1, RunsPerDay: 1})
	f.start(t, "first", Facts{}, Created)
	f.ready, f.settings.Paused = false, true
	f.wantSkip(t, "a", Facts{Skip: agent.SkipFork}, agent.SkipKillSwitch)
	f.settings.Paused = false
	f.wantSkip(t, "b", Facts{Skip: agent.SkipFork}, agent.SkipFork)
	f.wantSkip(t, "c", Facts{}, agent.SkipRunsDay)
	f.limits(v1alpha1.AgentTaskLimits{Concurrency: 1, RunsPerDay: 2})
	f.wantSkip(t, "d", Facts{}, agent.SkipSandboxUnavailable)
	f.ready = true
	f.wantSkip(t, "e", Facts{}, agent.SkipConcurrency)
	// The count starts again at the UTC day. The rows in the state skipped never count.
	f.limits(v1alpha1.AgentTaskLimits{Concurrency: 2, RunsPerDay: 1})
	f.now = time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)
	f.start(t, "next day", Facts{}, Created)
}

func TestCreateReplace(t *testing.T) {
	f := newFixture(t)
	f.limits(v1alpha1.AgentTaskLimits{Concurrency: 2})
	oldest := f.start(t, "1", Facts{}, Created)
	f.now = f.now.Add(time.Minute)
	second := f.start(t, "2", Facts{}, Created)
	f.limits(v1alpha1.AgentTaskLimits{Concurrency: 2, ConcurrencyPolicy: "Replace"})
	f.now = f.now.Add(time.Minute)
	f.notices = nil
	third := f.start(t, "3", Facts{}, Created)
	f.wantDone(t, oldest, agent.StateCancelled)
	if f.state(t, second) != agent.StateRunning || f.state(t, third) != agent.StateRunning {
		t.Error("Replace ended more than the oldest run")
	}
	if len(f.notices) != 2 || f.notices[0]["session_id"] != oldest.ID.String() || f.notices[0]["state"] != "cancelled" || f.notices[1]["session_id"] != third.ID.String() {
		t.Errorf("notices = %v", f.notices)
	}

	// A skipped request replaces nothing.
	f.ready = false
	f.wantSkip(t, "4", Facts{}, agent.SkipSandboxUnavailable)
	f.ready = true
	if f.state(t, second) != agent.StateRunning {
		t.Error("a skipped request ended a run")
	}
	// A lower limit ends each run above it.
	f.limits(v1alpha1.AgentTaskLimits{Concurrency: 1, ConcurrencyPolicy: "Replace"})
	last := f.start(t, "5", Facts{}, Created)
	if f.state(t, second) != agent.StateCancelled || f.state(t, third) != agent.StateCancelled || f.state(t, last) != agent.StateRunning {
		t.Error("the runs above the lower limit did not end")
	}
}

// TestCreateIgnoresAWaitingRun proves that a run that waits for an approval does
// not count and is not replaced.
func TestCreateIgnoresAWaitingRun(t *testing.T) {
	f := newFixture(t)
	f.limits(v1alpha1.AgentTaskLimits{Concurrency: 1, ConcurrencyPolicy: "Replace"})
	waiting := f.start(t, "1", Facts{}, Created)
	ctx := context.Background()
	if _, err := f.PG.TakeLease(ctx, waiting.ID, "a", []agent.SessionState{agent.StateRunning}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.PG.ClearLease(ctx, waiting.ID, "a", nil); err != nil {
		t.Fatal(err)
	}
	next := f.start(t, "2", Facts{}, Created)
	if f.state(t, waiting) != agent.StateWaitingApproval {
		t.Error("the waiting run changed")
	}
	f.end(t, next)
	f.limits(v1alpha1.AgentTaskLimits{Concurrency: 1})
	f.start(t, "3", Facts{}, Created)
}

func TestCreateDebounce(t *testing.T) {
	f := newFixture(t)
	f.limits(v1alpha1.AgentTaskLimits{Concurrency: 9})
	start := func(key, item string, index int, want Outcome) {
		t.Helper()
		r := request(key)
		r.TriggerType, r.TriggerIndex, r.Inputs = "platform", index, map[string]any{InputItemKey: item}
		if _, got, err := f.Create(context.Background(), r, Facts{Debounce: 10 * time.Minute}); err != nil || got != want {
			t.Errorf("%s = %q, %v; want %q", key, got, err, want)
		}
	}
	start("1", "tenant-a/job", 0, Created)
	f.now = noon.Add(9 * time.Minute)
	start("2", "tenant-a/job", 0, Dropped)
	start("3", "tenant-a/other", 0, Created)
	start("4", "tenant-a/job", 1, Created)
	f.now = noon.Add(11 * time.Minute)
	again := request("2")
	again.TriggerType, again.Inputs = "platform", map[string]any{InputItemKey: "tenant-a/job"}
	if _, got, err := f.Create(context.Background(), again, Facts{Debounce: 10 * time.Minute, EventTime: noon.Add(9 * time.Minute)}); err != nil || got != Dropped {
		t.Errorf("a held event that comes again = %q, %v; want %q", got, err, Dropped)
	}
	start("5", "tenant-a/job", 0, Created)
}
