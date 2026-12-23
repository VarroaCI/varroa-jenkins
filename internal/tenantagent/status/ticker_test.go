package status

import (
	"context"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/provider"
	"github.com/varroaci/varroa-jenkins/internal/assistantconfig"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/accept"
	tenantstore "github.com/varroaci/varroa-jenkins/internal/tenantagent/store"
)

var testNow = time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

// fakeSource is the cache view: one TenantAgent, one CatalogSource, and the
// Tenants that exist in the core.
type fakeSource struct {
	ta       v1alpha1.TenantAgent
	cs       *v1alpha1.CatalogSource
	tenants  map[string]*v1alpha1.Tenant
	unsynced bool
}

func (f *fakeSource) List() []v1alpha1.TenantAgent { return []v1alpha1.TenantAgent{f.ta} }

func (f *fakeSource) Synced() bool { return !f.unsynced }

func (f *fakeSource) AcceptInput() accept.Input {
	return accept.Input{TenantAgents: f.List(), Tenants: f.tenants, ReleaseNamespace: "team-a"}
}

func (f *fakeSource) CatalogSource(string, string) (*v1alpha1.CatalogSource, bool) {
	return f.cs, f.cs != nil
}

// fakeWriter counts the status writes and stores each one on the source, as the
// API server does.
type fakeWriter struct {
	mu     sync.Mutex
	writes int
	src    *fakeSource
}

func (w *fakeWriter) WriteStatus(_ context.Context, _ *v1alpha1.TenantAgent, st v1alpha1.TenantAgentStatus) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes++
	if w.src != nil {
		w.src.ta.Status = st
	}
	return nil
}

func (w *fakeWriter) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writes
}

type fakeSessions struct{}

func (fakeSessions) LastSession(context.Context, string, string) (tenantstore.LastSession, bool, error) {
	return tenantstore.LastSession{}, false, nil
}

type fakeSpend struct{ total int64 }

func (f fakeSpend) TenantDaySpend(context.Context, string, time.Time) (int64, error) {
	return f.total, nil
}

// fakeRelay counts the reads and answers with a fixed reply.
type fakeRelay struct {
	mu    sync.Mutex
	reads int
	reply forgeapi.ReadReply
	err   error
}

func (r *fakeRelay) Read(context.Context, string, forgeapi.ReadRequest) (forgeapi.ReadReply, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads++
	return r.reply, r.err
}

func (r *fakeRelay) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reads
}

func baseTA() v1alpha1.TenantAgent {
	ta := v1alpha1.TenantAgent{}
	ta.Name = "triage"
	ta.Namespace = "team-a"
	ta.UID = "uid-triage"
	ta.Generation = 1
	ta.Spec.TenantRef.Name = "obj"
	ta.Spec.Instructions = &v1alpha1.TenantAgentInstructions{Source: "obj-src"}
	return ta
}

func baseSource() *fakeSource {
	cs := &v1alpha1.CatalogSource{}
	cs.Spec.RepoURL = "https://git.example.org/x/y"
	cs.Status.ObservedRevision = "rev-1"
	return &fakeSource{
		ta:      baseTA(),
		cs:      cs,
		tenants: map[string]*v1alpha1.Tenant{"obj": {Spec: v1alpha1.TenantSpec{Pipelines: &v1alpha1.TenantPipelinesSpec{}}}},
	}
}

func baseTicker(src *fakeSource, relay *fakeRelay, out *fakeWriter, now *time.Time) *Ticker {
	return &Ticker{
		Src:       src,
		Out:       out,
		Sessions:  fakeSessions{},
		Spend:     fakeSpend{},
		Settings:  func(context.Context) (agent.Settings, error) { return agent.Settings{}, nil },
		Placement: func(string) (string, bool) { return "core", true },
		Live:      testLive(),
		Relay:     relay,
		Cluster:   "core",
		Now:       func() time.Time { return *now },
	}
}

// TestTicker_NonLeaderWritesNothing proves that a replica without the status
// Lease never writes a status, while the holder of the Lease is another replica.
func TestTicker_NonLeaderWritesNothing(t *testing.T) {
	now := testNow
	src := baseSource()
	out := &fakeWriter{}
	tk := baseTicker(src, &fakeRelay{reply: forgeapi.ReadReply{Status: forgeapi.Status{OK: true}}}, out, &now)

	kube := fake.NewSimpleClientset(&coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: LeaseName, Namespace: "team-a"},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       ptr("other"),
			LeaseDurationSeconds: ptr(int32(15)),
			RenewTime:            &metav1.MicroTime{Time: time.Now()},
			AcquireTime:          &metav1.MicroTime{Time: time.Now()},
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// The other replica holds a fresh Lease. This replica never takes it, so
	// its ticker does not run.
	_ = RunElected(ctx, kube, "team-a", "me", tk, nil)
	if got := out.count(); got != 0 {
		t.Fatalf("a non-leader wrote %d statuses", got)
	}
}

// TestRunElectedExtras proves that an extra function starts when the replica
// leads, that its context ends with the lead context, that RunElected waits for
// it, and that it never starts on a replica that does not lead.
func TestRunElectedExtras(t *testing.T) {
	now := testNow
	newTicker := func() *Ticker { return baseTicker(baseSource(), &fakeRelay{}, &fakeWriter{}, &now) }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{}, 2)
	var ended atomic.Int32
	extra := func(lead context.Context) {
		started <- struct{}{}
		<-lead.Done()
		time.Sleep(50 * time.Millisecond)
		ended.Add(1)
	}
	kube := fake.NewSimpleClientset()
	done := make(chan error, 1)
	go func() { done <- RunElected(ctx, kube, "ns-a", "me", newTicker(), nil, extra, extra) }()
	for range 2 {
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("an extra function did not start")
		}
	}
	if n := ended.Load(); n != 0 {
		t.Fatalf("%d extra functions ended while the replica leads", n)
	}

	// The Lease of the first replica is fresh, so the second one never leads.
	other, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	_ = RunElected(other, kube, "ns-a", "other", newTicker(), nil, func(context.Context) { t.Error("an extra function ran on a replica that does not lead") })

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunElected did not return")
	}
	if n := ended.Load(); n != 2 {
		t.Errorf("ended = %d when RunElected returned, want 2", n)
	}
}

func ptr[T any](v T) *T { return &v }

// TestConditions_Reasons runs one case per reason of the Paused and the
// UnattendedAllowed conditions.
func TestConditions_Reasons(t *testing.T) {
	now := testNow
	src := baseSource()
	tk := baseTicker(src, &fakeRelay{}, &fakeWriter{}, &now)
	okVerdict := accept.Verdict{Accepted: true}

	cases := []struct {
		name   string
		mut    func(*v1alpha1.TenantAgent, *accept.Input, *agent.Settings)
		v      accept.Verdict
		spend  int64
		reason string
	}{
		{"tenant deleted", nil, accept.Verdict{Reason: accept.ReasonTenantDeleted}, 0, v1alpha1.TenantAgentReasonTenantDeleted},
		{"tenant with no pipelines", nil, accept.Verdict{Reason: accept.ReasonTenantNotPipelines}, 0, v1alpha1.TenantAgentReasonTenantNotPipelines},
		{"duplicate", nil, accept.Verdict{Reason: accept.ReasonDuplicate}, 0, v1alpha1.TenantAgentReasonDuplicate},
		{"namespace not owned", nil, accept.Verdict{Reason: accept.ReasonNamespaceNotOwned}, 0, v1alpha1.TenantAgentReasonNamespaceNotOwned},
		{"tenant not found", func(_ *v1alpha1.TenantAgent, in *accept.Input, _ *agent.Settings) {
			in.Tenants = map[string]*v1alpha1.Tenant{}
			tk.Placement = func(string) (string, bool) { return "", false }
		}, okVerdict, 0, v1alpha1.TenantAgentReasonTenantNotFound},
		{"disabled", func(t *v1alpha1.TenantAgent, _ *accept.Input, _ *agent.Settings) {
			off := false
			t.Spec.Enabled = &off
		}, okVerdict, 0, v1alpha1.TenantAgentReasonDisabled},
		{"kill switch", func(_ *v1alpha1.TenantAgent, _ *accept.Input, s *agent.Settings) { s.Paused = true }, okVerdict, 0, v1alpha1.TenantAgentReasonKillSwitch},
		{"budget day", nil, okVerdict, 2000000, v1alpha1.TenantAgentReasonBudgetDay},
		{"active", nil, okVerdict, 0, reasonActive},
	}
	for _, c := range cases {
		t.Run("paused "+c.name, func(t *testing.T) {
			cur := baseTA()
			in := src.AcceptInput()
			settings := agent.Settings{}
			tk.Placement = func(string) (string, bool) { return "core", true }
			if c.mut != nil {
				c.mut(&cur, &in, &settings)
			}
			reason, _ := tk.pausedReason(&cur, c.v, in, settings, c.spend, tk.Live.Load())
			if reason != c.reason {
				t.Fatalf("paused reason = %s, want %s", reason, c.reason)
			}
		})
	}

	grants := []struct {
		name   string
		grant  *agent.UnattendedGrant
		reason string
	}{
		{"none requested", nil, v1alpha1.TenantAgentReasonNoneRequested},
		{"not granted", nil, v1alpha1.TenantAgentReasonNotGranted},
		{"granted", &agent.UnattendedGrant{UID: "uid-triage", Tools: []string{"run_pipeline"}}, v1alpha1.TenantAgentReasonGranted},
		{"partially granted", &agent.UnattendedGrant{UID: "uid-triage", Tools: []string{"run_pipeline"}}, v1alpha1.TenantAgentReasonPartiallyGranted},
		{"uid mismatch", &agent.UnattendedGrant{UID: "other", Tools: []string{"run_pipeline"}}, v1alpha1.TenantAgentReasonNotGranted},
	}
	for _, g := range grants {
		t.Run("unattended "+g.name, func(t *testing.T) {
			cur := baseTA()
			switch g.name {
			case "none requested":
			case "partially granted":
				cur.Spec.UnattendedWrites = []string{"run_pipeline", "restart_run"}
			default:
				cur.Spec.UnattendedWrites = []string{"run_pipeline"}
			}
			settings := agent.Settings{TenantAgentUnattended: map[string]agent.UnattendedGrant{}}
			if g.grant != nil {
				settings.TenantAgentUnattended[cur.Namespace+"/"+cur.Name] = *g.grant
			}
			cond := unattendedOf(&cur, settings, now)
			if cond.Reason != g.reason {
				t.Fatalf("unattended reason = %s (%s), want %s", cond.Reason, cond.Message, g.reason)
			}
		})
	}
}

// TestInstructionsAttemptMemory_NotFoundNotRetriedUntilRevision proves that a
// NotFound answer is not read again until the source revision changes.
func TestInstructionsAttemptMemory_NotFoundNotRetriedUntilRevision(t *testing.T) {
	now := testNow
	src := baseSource()
	relay := &fakeRelay{reply: forgeapi.ReadReply{Status: forgeapi.Status{Code: "not_found", Error: "missing"}}}
	tk := baseTicker(src, relay, &fakeWriter{}, &now)
	for i := 0; i < 3; i++ {
		if err := tk.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := relay.count(); got != 1 {
		t.Fatalf("reads at one revision = %d, want 1", got)
	}
	src.cs.Status.ObservedRevision = "rev-2"
	if err := tk.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := relay.count(); got != 2 {
		t.Fatalf("reads after a new revision = %d, want 2", got)
	}
}

// TestFetchFailedRetriesAfter10m proves that a fetch failure waits ten minutes
// before the next read at the same revision.
func TestFetchFailedRetriesAfter10m(t *testing.T) {
	now := testNow
	src := baseSource()
	relay := &fakeRelay{err: context.DeadlineExceeded}
	tk := baseTicker(src, relay, &fakeWriter{}, &now)
	if err := tk.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(5 * time.Minute)
	if err := tk.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := relay.count(); got != 1 {
		t.Fatalf("reads at +5m = %d, want 1", got)
	}
	now = now.Add(6 * time.Minute)
	if err := tk.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := relay.count(); got != 2 {
		t.Fatalf("reads at +11m = %d, want 2", got)
	}
}

// TestTicker_WritesOnlyOnChange proves that an unchanged pass writes nothing.
func TestTicker_WritesOnlyOnChange(t *testing.T) {
	now := testNow
	src := baseSource()
	out := &fakeWriter{}
	out.src = src
	tk := baseTicker(src, &fakeRelay{reply: forgeapi.ReadReply{Status: forgeapi.Status{OK: true}, Revision: "sha-1",
		ReadFile: &forgeapi.ReadFile{Size: 4, Content: "text"}}}, out, &now)
	if err := tk.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := out.count()
	if first != 1 {
		t.Fatalf("first pass writes = %d, want 1", first)
	}
	if err := tk.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if out.count() != first {
		t.Fatalf("an unchanged pass wrote again")
	}
}

// testLive holds a snapshot with the day budget of the tests and no providers.
func testLive() *assistantconfig.Live {
	reg, err := provider.NewRegistry(provider.Config{}, nil, "")
	if err != nil {
		panic(err)
	}
	cfg := provider.Config{Budgets: provider.Budgets{TenantDay: 1000000}}
	return assistantconfig.NewLiveWith(&assistantconfig.Snapshot{Config: cfg, Registry: reg})
}

// recordingSessions records the principal and the object UID of each LastSession read.
type recordingSessions struct {
	mu        sync.Mutex
	principal string
	agentUID  string
}

func (r *recordingSessions) LastSession(_ context.Context, principal, agentUID string) (tenantstore.LastSession, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.principal = principal
	r.agentUID = agentUID
	return tenantstore.LastSession{}, false, nil
}

// TestTicker_LastSessionNamesTheObjectUID proves that the status ticker reads
// the last session by the TenantAgent object UID, not by the principal alone.
func TestTicker_LastSessionNamesTheObjectUID(t *testing.T) {
	now := testNow
	src := baseSource()
	out := &fakeWriter{}
	rec := &recordingSessions{}
	tk := baseTicker(src, &fakeRelay{reply: forgeapi.ReadReply{Status: forgeapi.Status{OK: true}}}, out, &now)
	tk.Sessions = rec
	if err := tk.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rec.principal != "agent:team-a/obj/triage" || rec.agentUID != "uid-triage" {
		t.Fatalf("LastSession read principal %q uid %q, want agent:team-a/obj/triage and uid-triage",
			rec.principal, rec.agentUID)
	}
}

// pausedOf returns the reason of the Paused condition, or "".
func pausedOf(st v1alpha1.TenantAgentStatus) string {
	if c := findCondition(st.Conditions, v1alpha1.TenantAgentCondPaused); c != nil {
		return c.Reason
	}
	return ""
}

// owningTenant returns a core Tenant that owns the namespace of baseTA.
func owningTenant(name string, uid types.UID) *v1alpha1.Tenant {
	return &v1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: name, UID: uid}, Spec: v1alpha1.TenantSpec{Namespaces: []string{"team-a"}, Pipelines: &v1alpha1.TenantPipelinesSpec{}}}
}

// TestTicker_WritesNothingBeforeSync proves that an unsynced cache writes no status.
func TestTicker_WritesNothingBeforeSync(t *testing.T) {
	now := testNow
	src := baseSource()
	src.unsynced = true
	out := &fakeWriter{src: src}
	tk := baseTicker(src, &fakeRelay{}, out, &now)
	if err := tk.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if out.count() != 0 {
		t.Fatalf("an unsynced cache wrote %d statuses", out.count())
	}
	src.unsynced = false
	if err := tk.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if out.count() != 1 {
		t.Fatalf("a synced cache wrote %d statuses, want 1", out.count())
	}
}

// TestTicker_BindsAndRefusesAReplacedTenant proves that the ticker binds an
// agent to its Tenant object, and refuses it when that object is replaced.
func TestTicker_BindsAndRefusesAReplacedTenant(t *testing.T) {
	now := testNow
	src := baseSource()
	src.tenants = map[string]*v1alpha1.Tenant{"obj": owningTenant("obj", "tenant-a")}
	out := &fakeWriter{src: src}
	relay := &fakeRelay{reply: forgeapi.ReadReply{Status: forgeapi.Status{OK: true}}}
	tk := baseTicker(src, relay, out, &now)

	if err := tk.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := (&v1alpha1.TenantAgentBoundTenant{Name: "obj", UID: "tenant-a"}); !reflect.DeepEqual(src.ta.Status.BoundTenant, want) {
		t.Fatalf("bound tenant = %v, want %v", src.ta.Status.BoundTenant, want)
	}
	if got := pausedOf(src.ta.Status); got != reasonActive {
		t.Fatalf("paused = %s, want %s", got, reasonActive)
	}

	before := out.count()
	if err := tk.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if out.count() != before {
		t.Fatal("a pass with a carried bound tenant wrote again")
	}

	src.tenants["obj"] = owningTenant("obj", "tenant-b")
	if err := tk.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := (&v1alpha1.TenantAgentBoundTenant{Name: "obj", UID: "tenant-a"}); !reflect.DeepEqual(src.ta.Status.BoundTenant, want) {
		t.Fatalf("after replacement, bound tenant = %v, want %v", src.ta.Status.BoundTenant, want)
	}
	if got := pausedOf(src.ta.Status); got != v1alpha1.TenantAgentReasonTenantDeleted {
		t.Fatalf("after replacement, paused = %s, want TenantDeleted", got)
	}

	delete(src.tenants, "obj")
	if err := tk.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := (&v1alpha1.TenantAgentBoundTenant{Name: "obj", UID: "tenant-a"}); !reflect.DeepEqual(src.ta.Status.BoundTenant, want) {
		t.Fatalf("after deletion, bound tenant = %v, want %v", src.ta.Status.BoundTenant, want)
	}
	if got := pausedOf(src.ta.Status); got != v1alpha1.TenantAgentReasonTenantDeleted {
		t.Fatalf("after deletion, paused = %s, want TenantDeleted", got)
	}
}

// TestTicker_TenantRefEditBindsTheNewTenant proves that a spec edit of the
// tenant name binds the object to the Tenant of the new name.
func TestTicker_TenantRefEditBindsTheNewTenant(t *testing.T) {
	now := testNow
	src := baseSource()
	src.ta.Status.BoundTenant = &v1alpha1.TenantAgentBoundTenant{Name: "obj", UID: "tenant-a"}
	src.ta.Spec.TenantRef.Name = "other"
	src.tenants = map[string]*v1alpha1.Tenant{"other": owningTenant("other", "tenant-c")}
	out := &fakeWriter{src: src}
	tk := baseTicker(src, &fakeRelay{reply: forgeapi.ReadReply{Status: forgeapi.Status{OK: true}}}, out, &now)
	if err := tk.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := (&v1alpha1.TenantAgentBoundTenant{Name: "other", UID: "tenant-c"}); !reflect.DeepEqual(src.ta.Status.BoundTenant, want) {
		t.Fatalf("bound tenant = %v, want %v", src.ta.Status.BoundTenant, want)
	}
	if got := pausedOf(src.ta.Status); got != reasonActive {
		t.Fatalf("paused = %s, want %s", got, reasonActive)
	}
}
