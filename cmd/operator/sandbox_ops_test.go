package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/sandboxapi"
	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/sandboxrelay"
	v2 "github.com/varroaci/varroa-jenkins/internal/agent/sandbox/v2"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller/agenttasks"
	"github.com/varroaci/varroa-jenkins/internal/controller/forgeops"
	"github.com/varroaci/varroa-jenkins/internal/controller/sharding"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/keylock"
)

const (
	sandboxRun     = "0198f3c2-7c1e-7d7a-9f50-3b1f0a7c2d11"
	sandboxCommitA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sandboxCommitB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// fakeSandboxes is a v2.Runtime that keeps the spec of each sandbox.
type fakeSandboxes struct {
	mu       sync.Mutex
	runs     map[string]v2.Spec
	starts   int
	stops    int
	startErr error
	baseErr  error
	getErr   error
	// entered gets one value for each Start. gate holds Start until it closes.
	entered chan struct{}
	gate    chan struct{}
}

func (f *fakeSandboxes) Name() string { return "fake" }

func (f *fakeSandboxes) Status(context.Context) (v2.Status, error) {
	return v2.Status{Reason: "NoWorker", Message: "no active worker"}, nil
}

func (f *fakeSandboxes) Start(_ context.Context, spec v2.Spec) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	if f.entered != nil {
		f.entered <- struct{}{}
	}
	if f.gate != nil {
		<-f.gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts++
	if f.startErr != nil {
		return f.startErr
	}
	if old, ok := f.runs[spec.RunID]; ok && !reflect.DeepEqual(old, spec) {
		return fmt.Errorf("start: %w", v2.ErrSpecMismatch)
	}
	f.runs[spec.RunID] = spec
	return nil
}

func (f *fakeSandboxes) Get(_ context.Context, runID string) (v2.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.runs[runID]; !ok {
		return v2.State{Phase: v2.PhaseGone}, f.getErr
	}
	return v2.State{Phase: v2.PhaseCrashed, Message: "memory limit"}, f.getErr
}

func (f *fakeSandboxes) Stop(_ context.Context, runID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops++
	delete(f.runs, runID)
	return nil
}

func (f *fakeSandboxes) BaseCommit(_ context.Context, runID string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	spec, ok := f.runs[runID]
	if f.baseErr != nil || !ok || spec.Workspace == nil {
		return "", ok && f.baseErr == nil, f.baseErr
	}
	return spec.Workspace.BaseCommit, true, nil
}

func (f *fakeSandboxes) count() (runs, starts, stops int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.runs), f.starts, f.stops
}

// fakeBase answers the commits in order. The last one repeats.
type fakeBase struct {
	mu      sync.Mutex
	commits []string
	calls   int
	err     error
	// held maps a full ref to the commit that it holds.
	held map[string]string
}

func (f *fakeBase) ResolveBase(context.Context, string, string, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return "", f.err
	}
	return f.commits[min(f.calls, len(f.commits))-1], nil
}

// ResolveTrusted answers the commit when held names it for the ref.
func (f *fakeBase) ResolveTrusted(_ context.Context, _, _, ref, commit string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return "", f.err
	}
	if f.held[ref] != commit {
		return "", fmt.Errorf("%w: the ref does not hold the commit", forgeops.ErrInvalidBase)
	}
	return commit, nil
}

func (f *fakeBase) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// fakeSecretList answers the tenant credentials of the agent namespace.
type fakeSecretList struct {
	names     []string
	namespace string
	selector  string
	err       error
}

func (f *fakeSecretList) ListSecrets(_ context.Context, namespace, selector string) ([]map[string][]byte, error) {
	f.namespace, f.selector = namespace, selector
	out := make([]map[string][]byte, 0, len(f.names))
	for _, n := range f.names {
		out = append(out, map[string][]byte{"_name": []byte(n)})
	}
	return out, f.err
}

type sandboxFixture struct {
	*sandboxServer
	runtime *fakeSandboxes
	forge   *fakeBase
	secrets *fakeSecretList
	store   *crdstore.Fake
}

func newSandboxFixture() *sandboxFixture {
	store := crdstore.NewFake()
	crdstore.MustSeed(store, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments", UID: "uid-1"},
		Spec:       v1alpha1.TenantSpec{Pipelines: &v1alpha1.TenantPipelinesSpec{AgentNamespace: "agents-payments"}},
	})
	fx := &sandboxFixture{
		runtime: &fakeSandboxes{runs: map[string]v2.Spec{}},
		forge:   &fakeBase{commits: []string{sandboxCommitA, sandboxCommitB}},
		secrets: &fakeSecretList{names: []string{"forge-read"}},
		store:   store,
	}
	fx.sandboxServer = &sandboxServer{
		runtime: fx.runtime, forge: fx.forge, store: store, secrets: fx.secrets,
		enter:  func(ctx context.Context, _ string) (context.Context, func(), bool) { return ctx, func() {}, true },
		rules:  agenttasks.RuleOptions{DashboardHost: "varroa.example.com"},
		locks:  keylock.New(),
		now:    time.Now,
		logger: slog.New(slog.DiscardHandler),
	}
	return fx
}

func sandboxStart() sandboxapi.StartRequest {
	return sandboxapi.StartRequest{
		Tenant: "payments", TenantUID: "uid-1", RunID: sandboxRun, Image: "registry.invalid/a", Command: []string{"run"},
		Workspace: &sandboxapi.Workspace{Repository: "https://git.example.com/a/b", Ref: "main"},
		Reach:     []sandboxapi.Reach{{Host: "api.example.com", SecretName: "model", Header: "Authorization", Prefix: "Bearer "}},
		CPUMillis: 1000, MemoryBytes: 1 << 30,
		Deadline: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}
}

func (fx *sandboxFixture) doStart(t *testing.T, req sandboxapi.StartRequest) sandboxapi.StartReply {
	t.Helper()
	return callSandbox[sandboxapi.StartReply](t, fx.handleStart, req)
}

func (fx *sandboxFixture) doStop(t *testing.T) sandboxapi.StopReply {
	t.Helper()
	return callSandbox[sandboxapi.StopReply](t, fx.handleStop, sandboxapi.StopRequest{Tenant: "payments", RunID: sandboxRun})
}

func callSandbox[Reply any](t *testing.T, handle func(context.Context, []byte) []byte, req any) Reply {
	t.Helper()
	var reply Reply
	data, err := json.Marshal(req)
	if err != nil {
		t.Error(err)
		return reply
	}
	if err := json.Unmarshal(handle(context.Background(), data), &reply); err != nil {
		t.Error(err)
	}
	return reply
}

// TestSandboxStart checks the reply and the spec of a start with a workspace.
func TestSandboxStart(t *testing.T) {
	t.Parallel()

	fx := newSandboxFixture()
	if got := fx.doStart(t, sandboxStart()); got != (sandboxapi.StartReply{OK: true, BaseCommit: sandboxCommitA}) {
		t.Fatalf("start = %+v", got)
	}
	spec := fx.runtime.runs[sandboxRun]
	if spec.Workspace.BaseCommit != sandboxCommitA || len(spec.Rules) != 3 || spec.Rules[2].Inject.Audience != "reach/0" {
		t.Fatalf("spec = %+v", spec)
	}
	if fx.secrets.namespace != "agents-payments" || fx.secrets.selector != v1alpha1.TenantCredentialSelector {
		t.Fatalf("the Secret list read %s with %s", fx.secrets.namespace, fx.secrets.selector)
	}

	plain := newSandboxFixture()
	req := sandboxStart()
	req.Workspace, req.Reach = nil, nil
	if got := plain.doStart(t, req); got != (sandboxapi.StartReply{OK: true}) || plain.forge.count() != 0 || plain.secrets.namespace != "" {
		t.Fatalf("start with no workspace and no reach = %+v", got)
	}
}

// TestSandboxUsesTheBuildRevision checks the base commit of a run with the commit of a
// build. TestHoldsCommit of agenttasks reads the refs from a repository.
func TestSandboxUsesTheBuildRevision(t *testing.T) {
	t.Parallel()

	start := func(ref string) sandboxapi.StartRequest {
		req := sandboxStart()
		req.Workspace.Ref, req.Workspace.Commit = ref, sandboxCommitB
		return req
	}
	held := map[string]string{"refs/heads/main": sandboxCommitB, "refs/tags/v1": sandboxCommitB, "refs/heads/moved": sandboxCommitA}
	for _, ref := range []string{"refs/heads/main", "refs/tags/v1"} {
		fx := newSandboxFixture()
		fx.forge.held = held
		if got := fx.doStart(t, start(ref)); !got.OK || got.BaseCommit != sandboxCommitB {
			t.Errorf("%s = %+v, want the commit of the build", ref, got)
		}
		// A force push loses the commit. The second start keeps it and reads no forge.
		fx.forge.held = nil
		if got := fx.doStart(t, start(ref)); !got.OK || got.BaseCommit != sandboxCommitB || fx.forge.count() != 1 {
			t.Errorf("second start of %s = %+v after %d reads, want the same commit after 1", ref, got, fx.forge.count())
		}
	}
	lost := newSandboxFixture()
	lost.forge.held = held
	if got := lost.doStart(t, start("refs/heads/moved")); got.Code != sandboxapi.CodeInvalid || got.BaseCommit != "" {
		t.Errorf("a branch that lost the commit = %+v, want a refusal and no other commit", got)
	}
	if runs, _, _ := lost.runtime.count(); runs != 0 {
		t.Errorf("%d sandboxes for a commit that the ref does not hold", runs)
	}
}

// TestSandboxStartRefusals checks the code of each failure, and that no failure
// makes a sandbox.
func TestSandboxStartRefusals(t *testing.T) {
	t.Parallel()

	gvr, err := crdstore.GVRFor[v1alpha1.Tenant]()
	if err != nil {
		t.Fatal(err)
	}
	down := errors.New("down")
	for name, tc := range map[string]struct {
		setup         func(*sandboxFixture, *sandboxapi.StartRequest)
		code, message string
		// resolves is the number of forge reads before the refusal.
		resolves int
	}{
		"no run id":       {func(_ *sandboxFixture, r *sandboxapi.StartRequest) { r.RunID = "" }, "invalid", "run id", 0},
		"no deadline":     {func(_ *sandboxFixture, r *sandboxapi.StartRequest) { r.Deadline = time.Time{} }, "invalid", "deadline", 0},
		"replaced Tenant": {func(_ *sandboxFixture, r *sandboxapi.StartRequest) { r.TenantUID = "uid-0" }, "invalid", "the Tenant of the run changed", 0},
		"failed read":     {func(fx *sandboxFixture, _ *sandboxapi.StartRequest) { fx.store.FailAlways("get", gvr, down) }, "unavailable", "down", 0},
		"refused reach":   {func(_ *sandboxFixture, r *sandboxapi.StartRequest) { r.Reach[0].Host = "db.data.svc" }, "invalid", "reach[0]", 0},
		"tenant secret":   {func(_ *sandboxFixture, r *sandboxapi.StartRequest) { r.Reach[0].SecretName = "forge-read" }, "invalid", "reach[0] (api.example.com)", 0},
		"failed list":     {func(fx *sandboxFixture, _ *sandboxapi.StartRequest) { fx.secrets.err = down }, "unavailable", "down", 0},
		"template read":   {func(fx *sandboxFixture, _ *sandboxapi.StartRequest) { fx.runtime.baseErr = down }, "unavailable", "down", 0},
		"push credential": {func(fx *sandboxFixture, _ *sandboxapi.StartRequest) { fx.forge.err = forgeops.ErrNoReadOnlyCredential }, "no_read_only_credential", "for git.example.com. The token must hold only read permissions, and its repository access must include this repository.", 1},
		"unknown ref":     {func(fx *sandboxFixture, _ *sandboxapi.StartRequest) { fx.forge.err = forgeops.ErrInvalidBase }, "invalid", "no commit", 1},
		"forge down":      {func(fx *sandboxFixture, _ *sandboxapi.StartRequest) { fx.forge.err = down }, "unavailable", "down", 1},
		"no worker":       {func(fx *sandboxFixture, _ *sandboxapi.StartRequest) { fx.runtime.startErr = v2.ErrNoWorker }, "no_worker", "no worker of the pool can take the sandbox", 1},
		"small workers": {func(fx *sandboxFixture, _ *sandboxapi.StartRequest) {
			fx.runtime.startErr = fmt.Errorf("start: %w", v2.ErrWorkerTooSmall)
		}, "worker_too_small", "no worker of the pool is large enough for the CPU and memory limits of the task", 1},
		"refused spec": {func(fx *sandboxFixture, _ *sandboxapi.StartRequest) {
			fx.runtime.startErr = fmt.Errorf("start: %w: command[2]: Too long", v2.ErrInvalidSpec)
		}, "invalid", "command[2]: Too long", 1},
		"crashed sandbox": {func(fx *sandboxFixture, _ *sandboxapi.StartRequest) {
			fx.runtime.startErr = fmt.Errorf("start: %w", &v2.CrashError{Message: "resume failed:\nUNAUTHORIZED"})
		}, "crashed", "the sandbox crashed at its start: resume failed: UNAUTHORIZED", 1},
		"no runtime":       {func(fx *sandboxFixture, _ *sandboxapi.StartRequest) { fx.runtime.startErr = v2.ErrUnsupported }, "unsupported", "", 1},
		"control plane":    {func(fx *sandboxFixture, _ *sandboxapi.StartRequest) { fx.runtime.startErr = down }, "unavailable", "down", 1},
		"credential value": {func(_ *sandboxFixture, r *sandboxapi.StartRequest) { r.Env = map[string]string{"KEY": "sk" + "-abc"} }, "invalid", "KEY", 1},
	} {
		t.Run(name, func(t *testing.T) {
			fx, req := newSandboxFixture(), sandboxStart()
			tc.setup(fx, &req)
			got := fx.doStart(t, req)
			if got.OK || got.Code != tc.code || !strings.Contains(got.Error, tc.message) || got.BaseCommit != "" {
				t.Errorf("start = %+v, want %s with %q", got, tc.code, tc.message)
			}
			if runs, _, stops := fx.runtime.count(); runs != 0 || stops != 0 || fx.forge.count() != tc.resolves {
				t.Errorf("%d sandboxes, %d stops, %d resolves; want 0, 0, %d", runs, stops, fx.forge.count(), tc.resolves)
			}
		})
	}
}

// TestCrashCause checks that the text is one line that holds no credential and
// keeps the answer of the registry.
func TestCrashCause(t *testing.T) {
	t.Parallel()

	image := "registry.example.com/apps/review@sha256:" + strings.Repeat("0a", 32)
	pull := `resume failed: atelet Restore: while creating "main" OCI bundle: in imageCache.EnsureImage(` + image + `): while fetching image: `
	for name, tc := range map[string]struct{ in, want string }{
		"empty":      {"", "the runtime gives no cause"},
		"characters": {"a\x00\x1b[31m\r\n\tb\u202ec\xff", "a [31m b c"},
		"URL query":  {`Get "https://cdn.example.com/blob?X-Sig=abc&e=1": EOF`, `Get "https://cdn.example.com/blob": EOF`},
		"URL user":   {"GET https://user:word@registry.example.com/v2/a@sha256:1: no", "GET https://registry.example.com/v2/a@sha256:1: no"},
		"bearer":     {"sent bearer abc.def-1 to the host", "sent bearer [removed] to the host"},
		"basic":      {"sent Basic dTpw== to the host", "sent Basic [removed] to the host"},
		"header":     {"GET /v2/\r\nAuthorization: Custom abc def\r\nAccept: all", "GET /v2/ Authorization: [removed] Accept: all"},
		"JSON header": {
			`{"Authorization":"Custom abc def","a":1}`, `{"Authorization":"[removed]","a":1}`,
		},
		"pair":           {"refresh_token=abc&scope=pull API-Key='a b' ok", "refresh_token=[removed]&scope=pull API-Key=[removed] ok"},
		"bearer in pair": {"token=Bearer abc ok", "token=[removed] [removed] ok"},
		"JSON pair":      {`{"password": "a\"b c","user":"d"}`, `{"password": [removed],"user":"d"}`},
		"escaped JSON":   {`body "{\"client_secret\":\"abc\",\"a\":1}"`, `body "{\"client_secret\":[removed],\"a\":1}"`},
		"cause of a key": {"fetch the token: UNAUTHORIZED: authentication required", "fetch the token: UNAUTHORIZED: authentication required"},
		"image pull": {
			pull + "GET https://registry.example.com/token?scope=repository%3Aa%3Apull&service=registry.example.com: UNAUTHORIZED: authentication required",
			pull + "GET https://registry.example.com/token UNAUTHORIZED: authentication required",
		},
	} {
		if got := crashCause(tc.in); got != tc.want {
			t.Errorf("%s: crashCause(%q) = %q, want %q", name, tc.in, got, tc.want)
		}
	}
}

// TestCrashCauseIsCut checks the size of a long text, and that a credential at
// each position around the two cut points leaves no part.
func TestCrashCauseIsCut(t *testing.T) {
	t.Parallel()

	const end = ": UNAUTHORIZED: authentication required"
	got := crashCause("atelet Restore: " + strings.Repeat("é", 5000) + end)
	if len(got) > 500 || !utf8.ValidString(got) || !strings.HasPrefix(got, "atelet Restore: ") || !strings.HasSuffix(got, end) {
		t.Errorf("crashCause of 10000 bytes = %d bytes, %q", len(got), got)
	}
	credential := strings.Repeat("9", 60)
	for at := range 900 {
		got := crashCause(strings.Repeat("a ", at/2) + " Bearer " + credential + strings.Repeat(" b", 450-at/2) + end)
		if len(got) > 500 || strings.Contains(got, "9") || !strings.HasSuffix(got, end) {
			t.Fatalf("a credential at %d: crashCause = %d bytes, %q", at, len(got), got)
		}
	}
}

// TestSandboxFailedTemplateReadKeepsTheSandbox checks that a second start with
// a failed template read stops nothing.
func TestSandboxFailedTemplateReadKeepsTheSandbox(t *testing.T) {
	t.Parallel()

	fx := newSandboxFixture()
	fx.doStart(t, sandboxStart())
	fx.runtime.baseErr = errors.New("down")
	if got := fx.doStart(t, sandboxStart()); got.Code != sandboxapi.CodeUnavailable {
		t.Fatalf("second start = %+v, want unavailable", got)
	}
	if runs, _, stops := fx.runtime.count(); runs != 1 || stops != 0 || fx.forge.count() != 1 {
		t.Fatalf("%d sandboxes, %d stops, %d resolves; want 1, 0, 1", runs, stops, fx.forge.count())
	}
}

// TestSandboxStopDuringStart checks that a stop waits for a slow start and then
// removes its sandbox, and that a later start makes nothing.
func TestSandboxStopDuringStart(t *testing.T) {
	t.Parallel()

	fx := newSandboxFixture()
	fx.runtime.entered, fx.runtime.gate = make(chan struct{}, 1), make(chan struct{})
	started := make(chan sandboxapi.StartReply, 1)
	go func() { started <- fx.doStart(t, sandboxStart()) }()
	<-fx.runtime.entered
	stopped := make(chan sandboxapi.StopReply, 1)
	go func() { stopped <- fx.doStop(t) }()
	for !fx.isStopped(sandboxRun) {
		time.Sleep(time.Millisecond)
	}
	select {
	case <-stopped:
		t.Fatal("the stop did not wait for the start")
	case <-time.After(50 * time.Millisecond):
	}
	close(fx.runtime.gate)
	if s, e := <-started, <-stopped; !s.OK || !e.OK {
		t.Fatalf("start = %+v, stop = %+v", s, e)
	}
	if got := fx.doStart(t, sandboxStart()); got.Code != sandboxapi.CodeInvalid || got.Error != "the run is stopped" {
		t.Fatalf("start after stop = %+v", got)
	}
	if runs, starts, _ := fx.runtime.count(); runs != 0 || starts != 1 {
		t.Fatalf("%d sandboxes after %d starts, want 0 after 1", runs, starts)
	}
	if got := fx.doStop(t); !got.OK {
		t.Fatalf("stop of a sandbox that is gone = %+v", got)
	}
}

// TestSandboxOverlappingStarts checks that two starts use the first base commit
// when the branch moves between them.
func TestSandboxOverlappingStarts(t *testing.T) {
	t.Parallel()

	fx := newSandboxFixture()
	fx.runtime.entered, fx.runtime.gate = make(chan struct{}, 2), make(chan struct{})
	replies := make(chan sandboxapi.StartReply, 2)
	for range 2 {
		go func() { replies <- fx.doStart(t, sandboxStart()) }()
	}
	<-fx.runtime.entered
	close(fx.runtime.gate)
	for range 2 {
		if got := <-replies; !got.OK || got.BaseCommit != sandboxCommitA {
			t.Errorf("start = %+v, want the first commit", got)
		}
	}
	if runs, starts, _ := fx.runtime.count(); runs != 1 || starts != 2 || fx.forge.count() != 1 {
		t.Fatalf("%d sandboxes, %d starts, %d resolves; want 1, 2, 1", runs, starts, fx.forge.count())
	}
}

// TestSandboxStartWithAnotherSpec checks that a run id never gets a second
// sandbox.
func TestSandboxStartWithAnotherSpec(t *testing.T) {
	t.Parallel()

	fx := newSandboxFixture()
	fx.doStart(t, sandboxStart())
	other := sandboxStart()
	other.Image = "registry.invalid/b"
	if got := fx.doStart(t, other); got.Code != sandboxapi.CodeInvalid || got.Error != "the sandbox of the run differs from the request" {
		t.Fatalf("start = %+v", got)
	}
	if got := fx.doStart(t, sandboxStart()); got.Error != "the run is stopped" {
		t.Fatalf("start after the mismatch = %+v", got)
	}
	if runs, _, stops := fx.runtime.count(); runs != 0 || stops != 1 {
		t.Fatalf("%d sandboxes and %d stops, want 0 and 1", runs, stops)
	}
}

// TestSandboxStoppedRunExpires checks the life of a stopped run id in memory.
func TestSandboxStoppedRunExpires(t *testing.T) {
	t.Parallel()

	fx := newSandboxFixture()
	now := time.Unix(0, 0)
	fx.now = func() time.Time { return now }
	fx.markStopped("a")
	now = now.Add(stoppedRunTTL - time.Second)
	if !fx.isStopped("a") {
		t.Fatal("the run id expired too early")
	}
	now = now.Add(time.Second)
	fx.markStopped("b")
	if fx.isStopped("a") || len(fx.stopped) != 1 {
		t.Fatalf("stopped = %v, want only b", fx.stopped)
	}
}

// TestSandboxOverTheBus checks the four verbs through the relay with two
// replicas, of which one holds the shard.
func TestSandboxOverTheBus(t *testing.T) {
	t.Parallel()

	srv := startLedgerActionNATS(t)
	connect := func() *bus.Conn {
		conn, err := bus.Connect(srv.ClientURL())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Close)
		return conn
	}
	ring := sharding.NewRing(8)
	owner, other := newSandboxFixture(), newSandboxFixture()
	owner.enter = ownerEnter(map[int]bool{ring.ShardFor(forgeops.ShardKey("payments")): true}, ring)
	other.enter = ownerEnter(nil, ring)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	for _, fx := range []*sandboxFixture{owner, other} {
		for _, r := range fx.runners(connect(), "core") {
			go func() { _ = r.Start(ctx) }()
		}
	}
	relay := sandboxrelay.Relay{Conn: connect()}
	var st sandboxapi.StatusReply
	for range 200 {
		var err error
		if st, err = relay.Status(ctx, "core", "payments"); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if want := (sandboxapi.StatusReply{OK: true, Reason: "NoWorker", Message: "no active worker"}); st != want {
		t.Fatalf("Status = %+v, want %+v", st, want)
	}
	retry := func(call func() error) {
		t.Helper()
		var err error
		for range 200 {
			if err = call(); !bus.IsNoResponder(err) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	retry(func() error {
		got, err := relay.Start(ctx, "core", sandboxStart())
		if err == nil && got.BaseCommit != sandboxCommitA {
			t.Errorf("Start = %+v", got)
		}
		return err
	})
	retry(func() error {
		got, err := relay.Get(ctx, "core", sandboxapi.GetRequest{Tenant: "payments", RunID: sandboxRun})
		if err == nil && got != (sandboxapi.GetReply{OK: true, Phase: "Crashed", Message: "memory limit"}) {
			t.Errorf("Get = %+v", got)
		}
		return err
	})
	retry(func() error {
		got, err := relay.Stop(ctx, "core", sandboxapi.StopRequest{Tenant: "payments", RunID: sandboxRun})
		if err == nil && !got.OK {
			t.Errorf("Stop = %+v", got)
		}
		return err
	})
	if runs, starts, stops := other.runtime.count(); runs+starts+stops != 0 {
		t.Error("the replica with no shard called its runtime")
	}
	if got := other.handleStart(ctx, []byte(`{"tenant":"payments"}`)); got != nil {
		t.Errorf("the replica with no shard answered %s", got)
	}
	if got := owner.handleGet(ctx, []byte(`{`)); !strings.Contains(string(got), `"code":"invalid"`) {
		t.Errorf("a request that does not decode answered %s", got)
	}
}

// TestNewSandboxRuntime checks the runtime of each environment.
func TestNewSandboxRuntime(t *testing.T) {
	t.Parallel()

	env := map[string]string{
		"VARROA_AGENT_TASKS_SUBSTRATE_NAMESPACE":       "sandboxes",
		"VARROA_AGENT_TASKS_SUBSTRATE_ATESPACE":        "varroa",
		"VARROA_AGENT_TASKS_SUBSTRATE_WORKER_SELECTOR": `{"pool":"varroa"}`,
		"VARROA_DASHBOARD_URL":                         "https://varroa.example.com/",
	}
	build := func(change map[string]string) (v2.Runtime, bool) {
		rt, sweeper := newSandboxRuntime(func(name string) string {
			if v, ok := change[name]; ok {
				return v
			}
			return env[name]
		}, slog.New(slog.DiscardHandler))
		return rt, sweeper != nil
	}
	rt, sweeps := build(nil)
	if rt.Name() != "substrate" || !sweeps {
		t.Fatalf("runtime = %s, sweeps = %v", rt.Name(), sweeps)
	}
	// The volume of the chart is absent here, as on a cluster with no install.
	if st, err := rt.Status(context.Background()); err != nil || st.Reason != "SubstrateNotInstalled" {
		t.Fatalf("Status = %+v, %v", st, err)
	}
	for name, value := range map[string]string{
		"VARROA_AGENT_TASKS_SUBSTRATE_NAMESPACE":       "",
		"VARROA_AGENT_TASKS_SUBSTRATE_ATESPACE":        "",
		"VARROA_AGENT_TASKS_SUBSTRATE_WORKER_SELECTOR": "pool=varroa",
	} {
		if rt, sweeps := build(map[string]string{name: value}); rt.Name() != "none" || sweeps {
			t.Errorf("%s=%q: runtime = %s, sweeps = %v; want none", name, value, rt.Name(), sweeps)
		}
	}
}

// agentTaskBlocks returns the text of each --agent-tasks block of main.go.
func agentTaskBlocks(src string) string {
	var blocks strings.Builder
	for {
		_, rest, ok := strings.Cut(src, "\n\tif *agentTasks {\n")
		if !ok {
			return blocks.String()
		}
		block, after, _ := strings.Cut(rest, "\n\t}\n")
		blocks.WriteString(block)
		blocks.WriteString("\n")
		src = after
	}
}

// TestMain_SandboxesBehindTheFlag guards the wiring: the runners and the sweep
// sit in a --agent-tasks block, and only the leader sweeps.
func TestMain_SandboxesBehindTheFlag(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	block := agentTaskBlocks(string(src))
	if block == "" {
		t.Fatal("main.go has no --agent-tasks block")
	}
	for _, want := range []string{"sandboxes.runners(busConn, cluster)", `"agenttasksweep"`, "sweepSandboxes(ctx, substrateRuntime, logger)",
		"loadAgentTasksCA(", "newTokenListener(", "mgr.Add(tokens)", "agenttasks.ApplyTrustBundle("} {
		if !strings.Contains(block, want) || strings.Count(string(src), want) != 1 {
			t.Errorf("%s is not one time in a --agent-tasks block", want)
		}
	}
	if strings.Contains(block, "everyReplica") {
		t.Error("a ticker of the --agent-tasks block runs on every replica")
	}
}
