package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/sandboxapi"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
)

var (
	testStart = time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	errFault  = errors.New("fault")
)

// fakeRelay answers each verb from a function and records the stops and starts.
type fakeRelay struct {
	mu     sync.Mutex
	starts []sandboxapi.StartRequest
	gets   int
	stops  []sandboxapi.StopRequest

	start func(n int) (sandboxapi.StartReply, error)
	get   func() (sandboxapi.GetReply, error)
	stop  func(n int) (sandboxapi.StopReply, error)
}

func (r *fakeRelay) Start(_ context.Context, _ string, req sandboxapi.StartRequest) (sandboxapi.StartReply, error) {
	r.mu.Lock()
	r.starts = append(r.starts, req)
	n := len(r.starts)
	r.mu.Unlock()
	if r.start != nil {
		return r.start(n)
	}
	return sandboxapi.StartReply{OK: true, BaseCommit: "abc"}, nil
}

func (r *fakeRelay) Get(context.Context, string, sandboxapi.GetRequest) (sandboxapi.GetReply, error) {
	r.mu.Lock()
	r.gets++
	r.mu.Unlock()
	if r.get != nil {
		return r.get()
	}
	return sandboxapi.GetReply{OK: true, Phase: "Running"}, nil
}

func (r *fakeRelay) Stop(_ context.Context, _ string, req sandboxapi.StopRequest) (sandboxapi.StopReply, error) {
	r.mu.Lock()
	r.stops = append(r.stops, req)
	n := len(r.stops)
	r.mu.Unlock()
	if r.stop != nil {
		return r.stop(n)
	}
	return sandboxapi.StopReply{OK: true}, nil
}

func (r *fakeRelay) stopCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.stops)
}

type fakeCache struct {
	in       accept.Input
	unsynced bool
}

func (c *fakeCache) Snapshot() accept.Input { return c.in }
func (c *fakeCache) Synced() bool           { return !c.unsynced }

// flakyStore fails the first MarkTaskStarted calls and the first MarkOnce calls.
type flakyStore struct {
	*store.Memory
	failMarks, failOnce int
}

func (s *flakyStore) MarkOnce(ctx context.Context, id uuid.UUID, key string, events ...agent.EventInput) (bool, error) {
	if s.failOnce > 0 {
		s.failOnce--
		return false, errFault
	}
	return s.Memory.MarkOnce(ctx, id, key, events...)
}

func (s *flakyStore) MarkTaskStarted(ctx context.Context, id uuid.UUID, owner, base string) (bool, bool, error) {
	if s.failMarks > 0 {
		s.failMarks--
		return false, false, errFault
	}
	return s.Memory.MarkTaskStarted(ctx, id, owner, base)
}

type fixture struct {
	t     *testing.T
	mu    sync.Mutex
	at    time.Time
	st    *flakyStore
	relay *fakeRelay
	cache *fakeCache
	pause bool
	*Supervisor
	run uuid.UUID
}

func (f *fixture) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.at
}

func (f *fixture) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.at = f.at.Add(d)
}

// testSnapshot is the snapshot of a run with a deadline of 30 minutes.
func testSnapshot() snapshot.Snapshot {
	prefix := "Token "
	return snapshot.Snapshot{
		Task: snapshot.Task{Namespace: "ns-a", Name: "review", UID: "task-uid"}, Tenant: "tenant-a", TenantUID: "tenant-uid",
		Cluster: "core", Trigger: snapshot.Trigger{Type: "manual"}, Image: "registry.example.com/agent", Command: []string{"run", "it"},
		Env:       []v1alpha1.AgentTaskEnv{{Name: "MODE", Value: "fast"}},
		Workspace: &v1alpha1.AgentTaskWorkspace{Repository: "https://git.example.com/a/b", Ref: "main"},
		Reach: []v1alpha1.AgentTaskReach{
			{Host: "api.example.com", Port: 443, Scheme: "https", AllowForks: true, Env: "API", Credential: &v1alpha1.AgentTaskReachCredential{
				SecretRef: &v1alpha1.AgentTaskSecretRef{Name: "model", Key: "secret-key-name"}, Header: "X-Key", Prefix: &prefix,
			}},
			{Host: "b.example.com", Port: 8443, Scheme: "https", Passthrough: true},
			{Host: "c.example.com", Port: 443, Scheme: "https", Credential: &v1alpha1.AgentTaskReachCredential{EngineCredential: "declared", Header: "Authorization"}},
		},
		Limits:   v1alpha1.AgentTaskLimits{CPU: resource.MustParse("1500m"), Memory: resource.MustParse("1Gi"), Timeout: &metav1.Duration{Duration: 30 * time.Minute}},
		Deadline: testStart.Add(30 * time.Minute),
	}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, at: testStart, relay: &fakeRelay{}}
	f.st = &flakyStore{Memory: store.NewMemory(store.Options{Now: f.clock})}
	f.cache = &fakeCache{in: accept.Input{
		Tasks:   []v1alpha1.AgentTask{{ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "review", UID: "task-uid"}}},
		Tenants: []v1alpha1.Tenant{{ObjectMeta: metav1.ObjectMeta{Name: "tenant-a", UID: "tenant-uid"}}},
	}}
	f.Supervisor = f.replica("pod-a")
	f.run = f.addRun(testSnapshot())
	return f
}

// replica returns one more supervisor over the same store.
func (f *fixture) replica(owner string) *Supervisor {
	return &Supervisor{
		Store: f.st, Relay: f.relay, Cache: f.cache, Owner: owner, Cluster: "core", Now: f.clock,
		Settings: func(context.Context) (agent.Settings, error) { return agent.Settings{Paused: f.pause}, nil },
		Logger:   slog.New(slog.DiscardHandler),
	}
}

func (f *fixture) addRun(snap snapshot.Snapshot) uuid.UUID {
	f.t.Helper()
	values, err := snap.Context()
	if err != nil {
		f.t.Fatal(err)
	}
	sess, _, err := f.st.CreateSession(context.Background(), agent.Session{
		Kind: agent.KindAgentTask, Principal: "agent:ns-a/tenant-a/tasks/review", Tenant: "tenant-a", Cluster: "core", Trigger: "manual",
		KeySource: agent.KeySourceTenant, DataSharing: agent.DataMetadata, State: agent.StateRunning, Context: values,
	}, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return sess.ID
}

// tick runs one tick and waits for the work that it started.
func (f *fixture) tick() {
	f.Tick(context.Background())
	f.wg.Wait()
}

func (f *fixture) row() agent.Session {
	f.t.Helper()
	sess, err := f.st.GetSession(context.Background(), f.run)
	if err != nil {
		f.t.Fatal(err)
	}
	return sess
}

func (f *fixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) report() { f.t.Helper(); f.must(f.st.Report(context.Background(), f.run, f.clock())) }

func (f *fixture) exit(code int) {
	f.t.Helper()
	if set, err := f.st.SetExitCode(context.Background(), f.run, code, f.clock()); err != nil || !set {
		f.t.Fatalf("SetExitCode = %t, %v", set, err)
	}
}

// cancel ends the row as the cancel route does. The route sends no stop.
func (f *fixture) cancel() {
	f.t.Helper()
	done, _ := agent.NewEvent(agent.EventDone, agent.DonePayload{State: agent.StateCancelled})
	_, err := f.st.EndSession(context.Background(), f.run, store.EndInput{
		From: []agent.SessionState{agent.StateRunning}, State: agent.StateCancelled, Events: []agent.EventInput{done},
	})
	f.must(err)
}

func (f *fixture) events() []agent.Event {
	f.t.Helper()
	evs, err := f.st.Events(context.Background(), f.run, 0, 100)
	f.must(err)
	return evs
}

// wantRunning checks that the run did not end and that no stop was sent.
func (f *fixture) wantRunning() {
	f.t.Helper()
	if got := f.row().State; got != agent.StateRunning {
		f.t.Fatalf("state = %s, want running", got)
	}
	if n := f.relay.stopCount(); n != 0 {
		f.t.Fatalf("stops = %d, want none", n)
	}
}

// wantEnd checks the end of the run: the state, the code and a part of the
// message, done as the last event, and one stop that the row records.
func (f *fixture) wantEnd(state agent.SessionState, code agent.ErrorCode, message string) {
	f.t.Helper()
	row, evs := f.row(), f.events()
	if row.State != state || !row.TaskReport().Stopped || f.relay.stopCount() != 1 {
		f.t.Fatalf("state = %s, stopped = %t, stops = %d; want %s, true, 1", row.State, row.TaskReport().Stopped, f.relay.stopCount(), state)
	}
	if got := f.relay.stops[0]; got != (sandboxapi.StopRequest{Tenant: "tenant-a", RunID: f.run.String()}) {
		f.t.Errorf("stop = %+v", got)
	}
	if last := evs[len(evs)-1]; last.Type != agent.EventDone {
		f.t.Errorf("last event = %s, want done", last.Type)
	}
	var failures []agent.ErrorPayload
	for _, ev := range evs {
		if ev.Type == agent.EventError {
			var p agent.ErrorPayload
			f.must(json.Unmarshal(ev.Payload, &p))
			failures = append(failures, p)
		}
	}
	if code == "" {
		if len(failures) != 0 {
			f.t.Errorf("errors = %+v, want none", failures)
		}
		return
	}
	if len(failures) != 1 || failures[0].Code != code || !strings.Contains(failures[0].Message, message) {
		f.t.Errorf("errors = %+v, want %s with %q", failures, code, message)
	}
}

// TestStartBuildsTheRequest checks the request and the record of a start. The
// request names a Secret and holds no key.
func TestStartBuildsTheRequest(t *testing.T) {
	f := newFixture(t)
	f.tick()
	want := sandboxapi.StartRequest{
		Tenant: "tenant-a", TenantUID: types.UID("tenant-uid"), RunID: f.run.String(),
		Image: "registry.example.com/agent", Command: []string{"run", "it"}, Env: map[string]string{"MODE": "fast"},
		Workspace: &sandboxapi.Workspace{Repository: "https://git.example.com/a/b", Ref: "main"},
		Reach: []sandboxapi.Reach{
			{Host: "api.example.com", Port: 443, Scheme: "https", AllowForks: true, SecretName: "model", Header: "X-Key", Prefix: "Token "},
			{Host: "b.example.com", Port: 8443, Scheme: "https", Passthrough: true},
			{Host: "c.example.com", Port: 443, Scheme: "https", Declaration: "declared", Header: "Authorization"},
		},
		CPUMillis: 1500, MemoryBytes: 1 << 30, Deadline: testStart.Add(30 * time.Minute),
	}
	if len(f.relay.starts) != 1 || !reflect.DeepEqual(f.relay.starts[0], want) {
		t.Fatalf("starts = %+v, want %+v", f.relay.starts, want)
	}
	if raw, _ := json.Marshal(f.relay.starts[0]); strings.Contains(string(raw), "secret-key-name") {
		t.Error("the request names the key of a Secret")
	}
	f.wantRunning()
	row := f.row()
	snap, err := snapshot.Read(row)
	f.must(err)
	if snap.BaseCommit != "abc" || row.LeaseOwner != "pod-a" || !row.LeaseExpiresAt.Equal(testStart.Add(leaseFor)) {
		t.Errorf("base commit = %q, lease = %s until %v", snap.BaseCommit, row.LeaseOwner, row.LeaseExpiresAt)
	}
	if evs := f.events(); len(evs) != 1 || evs[0].Type != agent.EventTaskStatus || string(evs[0].Payload) != `{"phase":"started"}` {
		t.Errorf("events = %+v, want one started event", evs)
	}
	// A started run gets no second start.
	f.advance(tickEvery)
	f.tick()
	if len(f.relay.starts) != 1 {
		t.Errorf("starts = %d, want 1", len(f.relay.starts))
	}
}

// TestStartUsesThePullRequestHead checks that a run of a pull request gets the
// head commit as its workspace ref, and that a run of a push does not.
func TestStartUsesThePullRequestHead(t *testing.T) {
	snap := testSnapshot()
	snap.Forge = &snapshot.ForgeContext{Repository: "https://git.example.com/A/B.git", Number: 7, HeadSHA: "abc123"}
	if got := StartRequest(agent.Session{ID: uuid.New()}, snap).Workspace.Ref; got != "abc123" {
		t.Errorf("ref = %q, want the head commit", got)
	}
	snap.Forge.Number = 0
	if got := StartRequest(agent.Session{ID: uuid.New()}, snap).Workspace.Ref; got != "main" {
		t.Errorf("ref of a push = %q, want main", got)
	}
}

// TestRules has one case for each row of the event table of a run. Each case
// starts with a run whose sandbox started at testStart.
func TestRules(t *testing.T) {
	for _, tc := range []struct {
		name    string
		act     func(f *fixture)
		state   agent.SessionState
		code    agent.ErrorCode
		message string
	}{
		{"nothing to do", func(*fixture) {}, agent.StateRunning, "", ""},
		{"exit code 0", func(f *fixture) { f.exit(0) }, agent.StateCompleted, "", ""},
		{"exit code 3", func(f *fixture) { f.exit(3) }, agent.StateFailed, agent.CodeExitNonzero, "exit code 3"},
		{"an exit after the deadline", func(f *fixture) { f.exit(0); f.advance(31 * time.Minute) }, agent.StateCompleted, "", ""},
		{"at the deadline", func(f *fixture) { f.advance(30 * time.Minute); f.report() }, agent.StateRunning, "", ""},
		{"past the deadline", func(f *fixture) { f.advance(30*time.Minute + time.Second); f.report() }, agent.StateFailed, agent.CodeDeadline, "deadline"},
		{"90 seconds without a report", func(f *fixture) {
			f.relay.get = func() (sandboxapi.GetReply, error) { return sandboxapi.GetReply{OK: true, Phase: "Gone"}, nil }
			f.advance(checkAfter)
		}, agent.StateRunning, "", ""},
		{"a live sandbox", func(f *fixture) { f.advance(checkAfter + time.Second) }, agent.StateRunning, "", ""},
		{"a gone sandbox", func(f *fixture) {
			f.relay.get = func() (sandboxapi.GetReply, error) { return sandboxapi.GetReply{OK: true, Phase: "Gone"}, nil }
			f.advance(checkAfter + time.Second)
		}, agent.StateFailed, agent.CodeSandboxLost, "gone"},
		{"a crashed sandbox", func(f *fixture) {
			f.relay.get = func() (sandboxapi.GetReply, error) {
				return sandboxapi.GetReply{OK: true, Phase: "Crashed", Message: "out of\x00memory"}, nil
			}
			f.advance(checkAfter + time.Second)
		}, agent.StateFailed, agent.CodeSandboxLost, "the sandbox crashed: out of\uFFFDmemory"},
		{"no answer about the sandbox", func(f *fixture) {
			f.relay.get = func() (sandboxapi.GetReply, error) { return sandboxapi.GetReply{}, errFault }
			f.advance(checkAfter + time.Second)
		}, agent.StateRunning, "", ""},
		{"a report restarts the count", func(f *fixture) { f.advance(4 * time.Minute); f.report(); f.advance(4 * time.Minute) }, agent.StateRunning, "", ""},
		{"5 minutes without a report", func(f *fixture) { f.advance(lostAfter + time.Second) }, agent.StateFailed, agent.CodeSandboxLost, "5 minutes"},
		{"an exit during the check", func(f *fixture) {
			f.relay.get = func() (sandboxapi.GetReply, error) {
				f.exit(0)
				return sandboxapi.GetReply{OK: true, Phase: "Gone"}, nil
			}
			f.advance(checkAfter + time.Second)
		}, agent.StateRunning, "", ""},
		{"the kill switch", func(f *fixture) { f.pause = true }, agent.StateCancelled, "", ""},
		{"a deleted task", func(f *fixture) { f.cache.in.Tasks = nil; f.advance(cacheGrace) }, agent.StateCancelled, "", ""},
		{"a new task of the name", func(f *fixture) { f.cache.in.Tasks[0].UID = "new"; f.advance(cacheGrace) }, agent.StateCancelled, "", ""},
		{"a deleted Tenant", func(f *fixture) { f.cache.in.Tenants = nil; f.advance(cacheGrace) }, agent.StateCancelled, "", ""},
		{"a new Tenant of the name", func(f *fixture) { f.cache.in.Tenants[0].UID = "new"; f.advance(cacheGrace) }, agent.StateCancelled, "", ""},
		{"a cache behind a new run", func(f *fixture) { f.cache.in.Tasks = nil }, agent.StateRunning, "", ""},
		{"a cache that is not synced", func(f *fixture) {
			f.cache.in, f.cache.unsynced = accept.Input{}, true
			f.advance(cacheGrace)
		}, agent.StateRunning, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.tick()
			tc.act(f)
			f.tick()
			if tc.state == agent.StateRunning {
				f.wantRunning()
				return
			}
			f.wantEnd(tc.state, tc.code, tc.message)
			// The run is complete, so a later tick does nothing.
			before := len(f.events())
			f.tick()
			if len(f.events()) != before || f.relay.stopCount() != 1 {
				t.Errorf("a later tick changed the run")
			}
		})
	}
}

// TestStartErrors covers a start that a second try can repair and a start that
// is final.
func TestStartErrors(t *testing.T) {
	unavailable := sandboxapi.StartReply{Code: sandboxapi.CodeUnavailable, Error: "no answer"}
	t.Run("unavailable one time", func(t *testing.T) {
		f := newFixture(t)
		f.relay.start = func(n int) (sandboxapi.StartReply, error) {
			switch n {
			case 1:
				return unavailable, nil
			case 2:
				return sandboxapi.StartReply{}, errFault
			}
			return sandboxapi.StartReply{OK: true}, nil
		}
		for range 3 {
			f.wantRunning()
			f.tick()
			f.advance(tickEvery)
		}
		f.wantRunning()
		if len(f.relay.starts) != 3 || f.row().TaskReport().StartedAt == nil {
			t.Errorf("starts = %d, report = %+v", len(f.relay.starts), f.row().TaskReport())
		}
	})
	t.Run("unavailable for 10 minutes", func(t *testing.T) {
		f := newFixture(t)
		f.relay.start = func(int) (sandboxapi.StartReply, error) { return unavailable, nil }
		for f.clock().Sub(testStart) <= startWindow {
			f.tick()
			f.wantRunning()
			f.advance(time.Minute)
		}
		f.tick()
		f.wantEnd(agent.StateFailed, agent.CodeStartFailed, "the sandbox did not start in 10 minutes")
	})
	t.Run("past the deadline", func(t *testing.T) {
		f := newFixture(t)
		f.advance(31 * time.Minute)
		f.tick()
		f.wantEnd(agent.StateFailed, agent.CodeDeadline, "deadline")
		if len(f.relay.starts) != 0 {
			t.Error("a run past its deadline got a start")
		}
	})
	for _, code := range []string{sandboxapi.CodeInvalid, sandboxapi.CodeNoReadOnlyCredential, sandboxapi.CodeWorkerTooSmall, sandboxapi.CodeUnsupported} {
		t.Run(code, func(t *testing.T) {
			f := newFixture(t)
			f.relay.start = func(int) (sandboxapi.StartReply, error) { return sandboxapi.StartReply{Code: code, Error: "why"}, nil }
			f.tick()
			f.wantEnd(agent.StateFailed, agent.CodeStartFailed, "why")
		})
	}
}

var noWorker = sandboxapi.StartReply{Code: sandboxapi.CodeNoWorker, Error: "no worker of the pool can take the sandbox"}

// waitingFixture returns a run whose starts find no worker until the start with
// the number free.
func waitingFixture(t *testing.T, free int) *fixture {
	f := newFixture(t)
	f.relay.start = func(n int) (sandboxapi.StartReply, error) {
		if n < free {
			return noWorker, nil
		}
		return sandboxapi.StartReply{OK: true, BaseCommit: "abc"}, nil
	}
	return f
}

// wantPhases checks the phases of the task_status events of the run.
func (f *fixture) wantPhases(want ...string) {
	f.t.Helper()
	var got []string
	for _, ev := range f.events() {
		if ev.Type == agent.EventTaskStatus {
			var p agent.TaskStatusPayload
			f.must(json.Unmarshal(ev.Payload, &p))
			got = append(got, p.Phase)
		}
	}
	if !slices.Equal(got, want) {
		f.t.Errorf("phases = %q, want %q", got, want)
	}
}

// TestWaitForWorker covers a run that finds each worker busy: it sends the same
// start again until a worker is free, and its transcript names the wait one time.
func TestWaitForWorker(t *testing.T) {
	f := waitingFixture(t, 4)
	// A run whose wait is not recorded sends its start again.
	f.st.failOnce = 1
	for range 3 {
		f.tick()
		f.wantRunning()
		f.advance(tickEvery)
	}
	f.wantPhases(agent.PhaseWaiting)
	if !f.row().TaskReport().WaitsForWorker() {
		t.Error("the run does not wait")
	}
	f.tick()
	f.wantRunning()
	f.wantPhases(agent.PhaseWaiting, agent.PhaseStarted)
	if got := f.row().TaskReport(); got.WaitsForWorker() || got.StartedAt == nil {
		t.Errorf("report = %+v, want a started run", got)
	}
	f.advance(tickEvery)
	f.tick()
	if len(f.relay.starts) != 4 {
		t.Errorf("starts = %d, want 4", len(f.relay.starts))
	}
}

// TestWaitEnds covers each end of a run that waits. The end stops the sandbox
// objects of the run, and no start follows it.
func TestWaitEnds(t *testing.T) {
	short := testSnapshot()
	short.Deadline = testStart.Add(5 * time.Minute)
	for _, tc := range []struct {
		name    string
		act     func(f *fixture)
		state   agent.SessionState
		code    agent.ErrorCode
		message string
	}{
		{"the start limit", func(f *fixture) { f.advance(startWindow + time.Second) }, agent.StateFailed, agent.CodeStartFailed,
			"the sandbox did not start in 10 minutes; the run waited for a free worker"},
		{"a shorter timeout", func(f *fixture) {
			f.run = f.addRun(short)
			f.tick()
			f.advance(5*time.Minute + time.Second)
		}, agent.StateFailed, agent.CodeDeadline, "the run reached its deadline; the run waited for a free worker"},
		{"a cancel", func(f *fixture) { f.cancel() }, agent.StateCancelled, "", ""},
		{"the kill switch", func(f *fixture) { f.pause = true }, agent.StateCancelled, "", ""},
		{"a deleted task", func(f *fixture) { f.cache.in.Tasks = nil; f.advance(cacheGrace) }, agent.StateCancelled, "", ""},
		{"a new Tenant of the name", func(f *fixture) { f.cache.in.Tenants[0].UID = "new"; f.advance(cacheGrace) }, agent.StateCancelled, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := waitingFixture(t, 1000)
			f.tick()
			f.wantRunning()
			tc.act(f)
			before := len(f.relay.starts)
			f.tick()
			f.wantPhases(agent.PhaseWaiting)
			for _, req := range f.relay.starts[before:] {
				if req.RunID == f.run.String() {
					t.Error("the ended run sent a start")
				}
			}
			f.wantEnd(tc.state, tc.code, tc.message)
		})
	}
}

// TestCancelDuringAStartWithNoWorker checks that no event follows the end.
func TestCancelDuringAStartWithNoWorker(t *testing.T) {
	f := newFixture(t)
	f.relay.start = func(int) (sandboxapi.StartReply, error) { f.cancel(); return noWorker, nil }
	f.tick()
	f.tick()
	f.wantPhases()
	f.wantEnd(agent.StateCancelled, "", "")
}

// TestWaitMovesToAnotherReplica checks that the next owner of the lease sends the
// identical start, so the operator starts one sandbox, and records no second wait.
func TestWaitMovesToAnotherReplica(t *testing.T) {
	f := waitingFixture(t, 3)
	f.tick()
	f.Supervisor = f.replica("pod-b")
	f.advance(leaseFor + time.Second)
	f.tick()
	f.wantRunning()
	f.wantPhases(agent.PhaseWaiting)
	f.advance(tickEvery)
	f.tick()
	f.wantRunning()
	f.wantPhases(agent.PhaseWaiting, agent.PhaseStarted)
	if n := len(f.relay.starts); n != 3 || !reflect.DeepEqual(f.relay.starts[0], f.relay.starts[2]) || f.row().LeaseOwner != "pod-b" {
		t.Errorf("starts = %+v by %s, want 3 equal ones by pod-b at the end", f.relay.starts, f.row().LeaseOwner)
	}
}

// TestWaitingRunsAreBounded checks that a tick sends a bounded number of starts
// for the waiting runs, that a new run does not wait for them, and that each
// waiting run gets a turn.
func TestWaitingRunsAreBounded(t *testing.T) {
	f := waitingFixture(t, 1<<30)
	const waiting = 2*waitingStarts + 1
	for range waiting - 1 {
		f.addRun(testSnapshot())
	}
	f.tick()
	if n := len(f.relay.starts); n != waiting {
		t.Fatalf("starts of new runs = %d, want %d", n, waiting)
	}
	fresh := f.addRun(testSnapshot()).String()
	f.relay.starts = nil
	f.tick()
	if n := len(f.relay.starts); n != waitingStarts+1 || !slices.ContainsFunc(f.relay.starts, func(r sandboxapi.StartRequest) bool { return r.RunID == fresh }) {
		t.Errorf("starts = %d, want %d with the new run", n, waitingStarts+1)
	}
	seen := map[string]bool{}
	for range 100 {
		f.relay.starts = nil
		f.tick()
		if n := len(f.relay.starts); n != waitingStarts {
			t.Fatalf("starts = %d, want %d", n, waitingStarts)
		}
		for _, r := range f.relay.starts {
			seen[r.RunID] = true
		}
	}
	if len(seen) != waiting+1 {
		t.Errorf("%d runs got a turn, want %d", len(seen), waiting+1)
	}
}

// TestStartOfACrashedSandbox checks that the first answer ends the run with the
// cause, and that a later tick sends no second start and no second stop.
func TestStartOfACrashedSandbox(t *testing.T) {
	f := newFixture(t)
	f.relay.start = func(int) (sandboxapi.StartReply, error) {
		return sandboxapi.StartReply{Code: sandboxapi.CodeCrashed, Error: "the sandbox crashed at its start: UNAUTHORIZED"}, nil
	}
	for range 2 {
		f.tick()
		f.wantEnd(agent.StateFailed, agent.CodeStartFailed, "the sandbox crashed at its start: UNAUTHORIZED")
		f.advance(tickEvery)
	}
	if len(f.relay.starts) != 1 {
		t.Errorf("starts = %d, want 1", len(f.relay.starts))
	}
}

// TestStartErrorWithoutTheLease covers a replica that lost its lease during the
// start. Another replica can own a live sandbox, so no stop is sent.
func TestStartErrorWithoutTheLease(t *testing.T) {
	f := newFixture(t)
	f.relay.start = func(int) (sandboxapi.StartReply, error) {
		f.advance(leaseFor + time.Second)
		if ok, err := f.st.TakeExpiredLease(context.Background(), f.run, "pod-b", f.clock(), f.clock().Add(leaseFor)); err != nil || !ok {
			t.Errorf("lease of pod-b = %t, %v", ok, err)
		}
		return sandboxapi.StartReply{Code: sandboxapi.CodeInvalid, Error: "why"}, nil
	}
	f.tick()
	f.wantRunning()
	if got := f.row().LeaseOwner; got != "pod-b" {
		t.Errorf("lease owner = %s, want pod-b", got)
	}
}

func TestStartMarkErrorIsRepaired(t *testing.T) {
	f := newFixture(t)
	f.st.failMarks = 1
	f.tick()
	f.wantRunning()
	if f.row().TaskReport().StartedAt != nil {
		t.Fatal("the run is marked after a store error")
	}
	f.advance(tickEvery)
	f.tick()
	f.wantRunning()
	if len(f.relay.starts) != 2 || f.row().TaskReport().StartedAt == nil || len(f.events()) != 1 {
		t.Errorf("starts = %d, events = %d", len(f.relay.starts), len(f.events()))
	}
}

// TestStartAnswersAfterTheEnd covers a cancel during the start: the sandbox is
// stopped, and no event follows done.
func TestStartAnswersAfterTheEnd(t *testing.T) {
	f := newFixture(t)
	f.relay.start = func(int) (sandboxapi.StartReply, error) {
		f.cancel()
		return sandboxapi.StartReply{OK: true, BaseCommit: "abc"}, nil
	}
	f.tick()
	if evs := f.events(); f.relay.stopCount() != 1 || len(evs) != 1 || evs[0].Type != agent.EventDone {
		t.Fatalf("stops = %d, events = %+v; want one stop and done alone", f.relay.stopCount(), evs)
	}
	// The next tick records the stop.
	f.tick()
	if !f.row().TaskReport().Stopped {
		t.Error("the stop is not recorded")
	}
}

// TestInFlightStart checks that a run with a start in flight takes no rule, and
// that the start renews the lease of the run.
func TestInFlightStart(t *testing.T) {
	f := newFixture(t)
	f.renew = time.Millisecond
	answer := make(chan struct{})
	f.relay.start = func(int) (sandboxapi.StartReply, error) { <-answer; return sandboxapi.StartReply{OK: true}, nil }
	f.Tick(context.Background())
	f.advance(startWindow + time.Minute)
	want := f.clock().Add(leaseFor)
	for deadline := time.Now().Add(10 * time.Second); !f.row().LeaseExpiresAt.Equal(want); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the start did not renew the lease")
		}
	}
	f.Tick(context.Background())
	f.wantRunning()
	other := f.replica("pod-b")
	other.Tick(context.Background())
	other.wg.Wait()
	close(answer)
	f.wg.Wait()
	f.wantRunning()
	if f.relay.starts == nil || len(f.relay.starts) != 1 || f.row().TaskReport().StartedAt == nil {
		t.Errorf("starts = %d, report = %+v; want one late start", len(f.relay.starts), f.row().TaskReport())
	}
}

// TestLostReplica covers the loss of the replica that holds the lease, before
// and after the start. The other replica waits for the expiry.
func TestLostReplica(t *testing.T) {
	for _, started := range []bool{false, true} {
		f := newFixture(t)
		if started {
			f.tick()
		} else if ok, err := f.st.TakeExpiredLease(context.Background(), f.run, "pod-a", f.clock(), f.clock().Add(leaseFor)); err != nil || !ok {
			t.Fatal(ok, err)
		}
		before := len(f.relay.starts)
		f.Supervisor = f.replica("pod-b")
		f.tick()
		if got := f.row().LeaseOwner; got != "pod-a" || len(f.relay.starts) != before {
			t.Fatalf("lease owner = %s before the expiry, want pod-a", got)
		}
		f.advance(leaseFor + time.Second)
		f.tick()
		f.wantRunning()
		if got := f.row(); got.LeaseOwner != "pod-b" || got.TaskReport().StartedAt == nil || len(f.relay.starts) != 1 {
			t.Errorf("started %t: lease = %s, report = %+v, starts = %d", started, got.LeaseOwner, got.TaskReport(), len(f.relay.starts))
		}
	}
}

// TestCancelledRunIsStopped covers the stop of a run that another writer ended,
// also without a synced cache, and a stop that fails one time.
func TestCancelledRunIsStopped(t *testing.T) {
	f := newFixture(t)
	f.tick()
	f.cancel()
	f.cache.unsynced = true
	f.relay.stop = func(n int) (sandboxapi.StopReply, error) {
		switch n {
		case 1:
			return sandboxapi.StopReply{}, errFault
		case 2:
			return sandboxapi.StopReply{Code: sandboxapi.CodeUnavailable}, nil
		}
		return sandboxapi.StopReply{OK: true}, nil
	}
	for n := 1; n <= 4; n++ {
		f.tick()
		if got, want := f.row().TaskReport().Stopped, n >= 3; got != want || f.relay.stopCount() != min(n, 3) {
			t.Errorf("tick %d: stopped = %t, stops = %d", n, got, f.relay.stopCount())
		}
	}
	if got := f.row(); got.State != agent.StateCancelled || got.LeaseOwner != "" {
		t.Errorf("row = %s with the lease of %q", got.State, got.LeaseOwner)
	}
}

// TestStopFailureAfterTheEnd keeps the end of the row and repeats the stop.
func TestStopFailureAfterTheEnd(t *testing.T) {
	f := newFixture(t)
	f.tick()
	f.exit(3)
	f.relay.stop = func(n int) (sandboxapi.StopReply, error) { return sandboxapi.StopReply{OK: n > 1}, nil }
	f.tick()
	if row := f.row(); row.State != agent.StateFailed || row.TaskReport().Stopped {
		t.Fatalf("row = %s, stopped = %t; want failed, false", row.State, row.TaskReport().Stopped)
	}
	f.tick()
	if !f.row().TaskReport().Stopped || f.relay.stopCount() != 2 {
		t.Errorf("stops = %d, want a second stop that the row records", f.relay.stopCount())
	}
}

func TestFinish(t *testing.T) {
	exited := func(t *testing.T, finish func(ctx context.Context, f *fixture) (bool, error)) *fixture {
		f := newFixture(t)
		f.tick()
		f.Finish = func(ctx context.Context, sess agent.Session, snap snapshot.Snapshot) (bool, error) {
			if sess.ID != f.run || snap.BaseCommit != "abc" {
				t.Errorf("finish of %s with the base commit %q", sess.ID, snap.BaseCommit)
			}
			return finish(ctx, f)
		}
		f.exit(0)
		f.tick()
		return f
	}
	t.Run("not handled", func(t *testing.T) {
		f := exited(t, func(context.Context, *fixture) (bool, error) { return false, nil })
		f.wantEnd(agent.StateCompleted, "", "")
	})
	t.Run("handled", func(t *testing.T) {
		exited(t, func(context.Context, *fixture) (bool, error) { return true, nil }).wantRunning()
	})
	t.Run("an error for 15 minutes", func(t *testing.T) {
		calls := 0
		f := exited(t, func(context.Context, *fixture) (bool, error) { calls++; return false, errFault })
		f.advance(finishWindow)
		f.tick()
		f.wantRunning()
		f.advance(time.Second)
		f.tick()
		f.wantEnd(agent.StateFailed, agent.CodeFinishFailed, "fault")
		if calls != 3 {
			t.Errorf("calls = %d, want 3", calls)
		}
	})
	t.Run("a nonzero code calls no finish", func(t *testing.T) {
		f := newFixture(t)
		f.tick()
		f.Finish = func(context.Context, agent.Session, snapshot.Snapshot) (bool, error) {
			t.Error("finish called")
			return true, nil
		}
		f.exit(3)
		f.tick()
		f.wantEnd(agent.StateFailed, agent.CodeExitNonzero, "3")
	})
	t.Run("a lost lease ends the call", func(t *testing.T) {
		f := newFixture(t)
		f.renew = time.Millisecond
		f.tick()
		f.exit(0)
		f.Finish = func(ctx context.Context, _ agent.Session, _ snapshot.Snapshot) (bool, error) {
			f.advance(leaseFor + time.Second)
			// The renewal can win one time before the other replica does.
			for {
				ok, err := f.st.TakeExpiredLease(context.Background(), f.run, "pod-b", f.clock(), f.clock().Add(leaseFor))
				if err != nil {
					return false, err
				}
				if ok {
					break
				}
				f.advance(leaseFor + time.Second)
			}
			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Second):
				t.Error("the call kept its context after the loss of the lease")
			}
			return false, nil
		}
		f.tick()
		f.wantRunning()
	})
}

// TestTickReadsManyRuns checks that one tick visits each run.
func TestTickReadsManyRuns(t *testing.T) {
	f := newFixture(t)
	want := make([]string, 0, 2*parallel+1)
	want = append(want, f.run.String())
	for range 2 * parallel {
		want = append(want, f.addRun(testSnapshot()).String())
	}
	f.tick()
	got := make([]string, 0, len(want))
	for _, r := range f.relay.starts {
		got = append(got, r.RunID)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("starts = %d, want %d", len(got), len(want))
	}
}

func TestCleanMessage(t *testing.T) {
	if got := []rune(cleanMessage(strings.Repeat("é", 2*messageMax))); len(got) != messageMax || got[len(got)-1] != '…' {
		t.Errorf("a long message has %d runes", len(got))
	}
	if got := cleanMessage("a\xffb"); got != "a\uFFFDb" {
		t.Errorf("message = %q", got)
	}
}

// TestSupervisorLeavesUnknownRow gives a running row with a part that this version does
// not know. Ten ticks start no sandbox and take no lease, and they write one warning. After
// the deadline, one tick ends the row. A row without the part takes its lease in the same tick.
func TestSupervisorLeavesUnknownRow(t *testing.T) {
	f := newFixture(t)
	var logs bytes.Buffer
	f.Logger = slog.New(slog.NewTextHandler(&logs, nil))

	values, err := testSnapshot().Context()
	f.must(err)
	values["future"] = "value"
	unknown, _, err := f.st.CreateSession(context.Background(), agent.Session{
		Kind: agent.KindAgentTask, Principal: "agent:ns-a/tenant-a/tasks/review", Tenant: "tenant-a", Cluster: "core", Trigger: "manual",
		KeySource: agent.KeySourceTenant, DataSharing: agent.DataMetadata, State: agent.StateRunning, Context: values,
	}, nil)
	f.must(err)
	row := func() agent.Session {
		t.Helper()
		sess, err := f.st.GetSession(context.Background(), unknown.ID)
		f.must(err)
		return sess
	}
	startsOf := func() int {
		n := 0
		for _, req := range f.relay.starts {
			if req.RunID == unknown.ID.String() {
				n++
			}
		}
		return n
	}

	for range 10 {
		f.tick()
		f.advance(time.Second)
	}
	if sess := row(); sess.State != agent.StateRunning || sess.LeaseOwner != "" {
		t.Fatalf("unknown row: state %s, lease %q; want running with no lease", sess.State, sess.LeaseOwner)
	}
	if n := startsOf(); n != 0 {
		t.Fatalf("sandbox starts of the unknown row = %d, want none", n)
	}
	if n := strings.Count(logs.String(), "leave the run to a newer version"); n != 1 {
		t.Fatalf("warnings = %d, want one: %q", n, logs.String())
	}

	// The known row of the fixture takes its lease in the same tick, so a run of this
	// version still gets one.
	if sess := f.row(); sess.LeaseOwner != "pod-a" {
		t.Fatalf("known row lease = %q, want pod-a", sess.LeaseOwner)
	}

	f.advance(31 * time.Minute)
	f.tick()
	if sess := row(); sess.State != agent.StateFailed {
		t.Fatalf("unknown row after the deadline: state %s, want failed", sess.State)
	}
	codes, err := f.st.ErrorCodes(context.Background(), []uuid.UUID{unknown.ID})
	f.must(err)
	if codes[unknown.ID] != agent.CodeDeadline {
		t.Fatalf("unknown row error = %q, want %q", codes[unknown.ID], agent.CodeDeadline)
	}
}

// buildRun is the snapshot of a run that a build started at its commit.
func buildRun() snapshot.Snapshot {
	snap := testSnapshot()
	snap.Trigger = snapshot.Trigger{Type: "pipeline", Key: "pipeline:r1:s1:a1"}
	snap.Caller = &snapshot.Caller{Cluster: "core", Tenant: "tenant-a", RunID: "r1", StepID: "s1", Attempt: 1, Wait: "waited"}
	snap.Build = &snapshot.BuildRevision{Ref: "refs/heads/topic", Commit: "c1"}
	return snap
}

// TestSupervisorTakesPipelineSession checks that a run of a build gets its lease and its
// sandbox.
func TestSupervisorTakesPipelineSession(t *testing.T) {
	f := newFixture(t)
	f.run = f.addRun(buildRun())
	f.tick()
	f.wantRunning()
	if row := f.row(); row.LeaseOwner != "pod-a" || row.TaskReport().StartedAt == nil {
		t.Errorf("lease = %q, started %v; want the lease and the start", row.LeaseOwner, row.TaskReport().StartedAt)
	}
}

// TestSandboxUsesTheBuildRevision checks the workspace of the start request. The operator
// has the other part of the rule.
func TestSandboxUsesTheBuildRevision(t *testing.T) {
	const repo = "https://git.example.com/a/b"
	branch, tag, plain, input, round := buildRun(), buildRun(), buildRun(), buildRun(), buildRun()
	tag.Build = &snapshot.BuildRevision{Ref: "refs/tags/v1", Commit: "c1"}
	plain.Build = nil
	input.Build, input.Inputs = nil, map[string]any{"ref": "refs/heads/evil", "commit": "c9", "build": map[string]any{"commit": "c9"}}
	round.Cause, round.PullRequest = agent.CauseBuildFailed, &agent.PullRequest{Repository: repo, Number: 58, StartHead: "c2", Head: "c2"}
	for name, tc := range map[string]struct {
		snap snapshot.Snapshot
		want sandboxapi.Workspace
	}{
		"the run uses the commit of the build":     {branch, sandboxapi.Workspace{Repository: repo, Ref: "refs/heads/topic", Commit: "c1"}},
		"a tag head":                               {tag, sandboxapi.Workspace{Repository: repo, Ref: "refs/tags/v1", Commit: "c1"}},
		"a build with no usable trusted revision":  {plain, sandboxapi.Workspace{Repository: repo, Ref: "main"}},
		"an input that looks like a commit":        {input, sandboxapi.Workspace{Repository: repo, Ref: "main"}},
		"a round starts at the head of its record": {round, sandboxapi.Workspace{Repository: repo, Ref: "c2"}},
	} {
		if got := StartRequest(agent.Session{ID: uuid.New()}, tc.snap).Workspace; got == nil || *got != tc.want {
			t.Errorf("%s: workspace = %+v, want %+v", name, got, tc.want)
		}
	}
}
