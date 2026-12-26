package tokenreply

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	agentstore "github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/tokenapi"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/bus/bustest"
)

var (
	runID = uuid.MustParse("019a0000-0000-7000-8000-000000000001")
	noon  = time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
)

type fixture struct {
	sess     agent.Session
	snap     snapshot.Snapshot
	err      error
	in       accept.Input
	unsynced bool
	log      bytes.Buffer
}

func (f *fixture) Snapshot() accept.Input { return f.in }
func (f *fixture) Synced() bool           { return !f.unsynced }

func (f *fixture) GetSession(_ context.Context, id uuid.UUID) (agent.Session, error) {
	if f.err != nil {
		return agent.Session{}, f.err
	}
	if id != f.sess.ID {
		return agent.Session{}, fmt.Errorf("%w: session %s", agentstore.ErrNotFound, id)
	}
	values, err := f.snap.Context()
	f.sess.Context = values
	return f.sess, err
}

func newFixture() *fixture {
	credential := func(name string) *v1alpha1.AgentTaskReachCredential {
		return &v1alpha1.AgentTaskReachCredential{SecretRef: &v1alpha1.AgentTaskSecretRef{Name: name, Key: "key"}}
	}
	return &fixture{
		sess: agent.Session{ID: runID, Kind: agent.KindAgentTask, State: agent.StateRunning, Principal: "agent:ns-a/tenant-a/tasks/review"},
		snap: snapshot.Snapshot{
			Task: snapshot.Task{Namespace: "ns-a", Name: "review", UID: "uid-1"}, Tenant: "tenant-a", TenantUID: "tenant-uid", Cluster: "core",
			Workspace: &v1alpha1.AgentTaskWorkspace{Repository: "https://git.example.com/a/b"},
			Reach: []v1alpha1.AgentTaskReach{
				{Host: "open.example.com"},
				{Host: "models.example.com", Credential: credential("model")},
				{Host: "forks.example.com", Credential: credential("forks"), AllowForks: true},
			},
		},
		in: accept.Input{Tenants: []v1alpha1.Tenant{{
			ObjectMeta: metav1.ObjectMeta{Name: "tenant-a", UID: "tenant-uid"},
			Spec:       v1alpha1.TenantSpec{Pipelines: &v1alpha1.TenantPipelinesSpec{AgentNamespace: "agents-a"}},
		}}},
	}
}

func (f *fixture) responder() *Responder {
	return &Responder{
		Sessions: f, Cache: f, Key: []byte(strings.Repeat("k", 32)), Now: func() time.Time { return noon },
		Logger: slog.New(slog.NewTextHandler(&f.log, nil)),
	}
}

func (f *fixture) ask(t *testing.T, req tokenapi.Request) tokenapi.Reply {
	t.Helper()
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var reply tokenapi.Reply
	if err := json.Unmarshal(f.responder().handle(context.Background(), data), &reply); err != nil {
		t.Fatal(err)
	}
	return reply
}

func request(audience string) tokenapi.Request {
	return tokenapi.Request{Cluster: "core", RunID: runID.String(), Audience: audience}
}

func TestAnswerByAudience(t *testing.T) {
	f := newFixture()
	got := f.ask(t, request("varroa"))
	if !got.OK || strings.Count(got.SessionToken, ".") != 2 || got.ExpiresIn != 600 || got.Tenant != "tenant-a" || got.TenantUID != "tenant-uid" || got.Reach != nil {
		t.Errorf("varroa: reply = %v, expires in %d", got, got.ExpiresIn)
	}
	if strings.Contains(f.log.String(), got.SessionToken) {
		t.Error("the log holds the session token")
	}

	got = f.ask(t, request("workspace"))
	if !got.OK || got.Repository != "https://git.example.com/a/b" || got.TenantUID != "tenant-uid" || got.SessionToken != "" {
		t.Errorf("workspace: reply = %v, repository %q", got, got.Repository)
	}

	got = f.ask(t, request("reach/1"))
	if !got.OK || got.AgentNamespace != "agents-a" || got.Reach == nil ||
		*got.Reach != (tokenapi.ReachRef{SecretName: "model", Key: "key", Host: "models.example.com"}) || got.SessionToken != "" {
		t.Errorf("reach/1: reply = %v, reach %+v", got, got.Reach)
	}

	for _, audience := range []string{"", "reach/0", "reach/3", "reach/01", "reach/-1", "reach/", "reach/x", "Varroa", "varroa-agent-tasks"} {
		if got := f.ask(t, request(audience)); got.OK || got.Code != tokenapi.CodeUnknownAudience {
			t.Errorf("audience %q: reply = %v", audience, got)
		}
	}
	f.snap.Workspace = nil
	if got := f.ask(t, request("workspace")); got.OK || got.Code != tokenapi.CodeUnknownAudience {
		t.Errorf("no workspace: reply = %v", got)
	}
}

func TestForkRunGetsOnlyAllowedCredentials(t *testing.T) {
	f := newFixture()
	f.snap.Fork = true
	if got := f.ask(t, request("reach/1")); got.OK || got.Code != tokenapi.CodeUnknownAudience || got.Reach != nil {
		t.Errorf("reach/1: reply = %v", got)
	}
	if got := f.ask(t, request("reach/2")); !got.OK || got.Reach == nil || got.Reach.SecretName != "forks" {
		t.Errorf("reach/2: reply = %v", got)
	}
}

// TestReachNamesDeclaration proves that the reply has the id of the declaration and
// the facts of the run, and that a reply for a Secret keeps its fields.
func TestReachNamesDeclaration(t *testing.T) {
	f := newFixture()
	f.snap.Reach = append(f.snap.Reach,
		v1alpha1.AgentTaskReach{Host: "engine.example.com", Credential: &v1alpha1.AgentTaskReachCredential{EngineCredential: "model"}},
		v1alpha1.AgentTaskReach{Host: "engine.example.com", Credential: &v1alpha1.AgentTaskReachCredential{EngineCredential: "model"}, AllowForks: true},
		v1alpha1.AgentTaskReach{Host: "none.example.com", Credential: &v1alpha1.AgentTaskReachCredential{}, AllowForks: true})
	raw := func(audience string) string {
		data, err := json.Marshal(f.ask(t, request(audience)))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	want := func(audience, reply string) {
		t.Helper()
		if got := raw(audience); got != reply {
			t.Errorf("%s, fork %v: reply = %s, want %s", audience, f.snap.Fork, got, reply)
		}
	}
	const refused = `{"ok":false,"code":"unknown_audience"}`
	want("reach/3", `{"ok":true,"tenant":"tenant-a","tenantUID":"tenant-uid","reach":{"host":"engine.example.com","declaration":"model","task":"review"}}`)
	want("reach/1", `{"ok":true,"tenant":"tenant-a","tenantUID":"tenant-uid","agentNamespace":"agents-a","reach":{"secretName":"model","key":"key","host":"models.example.com"}}`)
	want("reach/5", refused)
	f.snap.Fork = true
	want("reach/3", refused)
	want("reach/4", `{"ok":true,"tenant":"tenant-a","tenantUID":"tenant-uid","reach":{"host":"engine.example.com","declaration":"model","task":"review","fork":true}}`)
}

// TestRefusals proves that each refusal holds for each audience and holds no
// part of the run.
func TestRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(f *fixture, req *tokenapi.Request)
		want string
	}{
		{"ended run", func(f *fixture, _ *tokenapi.Request) { f.sess.State = agent.StateCompleted }, tokenapi.CodeNotRunning},
		{"waiting run", func(f *fixture, _ *tokenapi.Request) { f.sess.State = agent.StateWaitingApproval }, tokenapi.CodeNotRunning},
		{"other kind", func(f *fixture, _ *tokenapi.Request) { f.sess.Kind = agent.KindTenantAgent }, tokenapi.CodeNotRunning},
		{"no such run", func(_ *fixture, r *tokenapi.Request) { r.RunID = uuid.NewString() }, tokenapi.CodeNotRunning},
		{"no run id", func(_ *fixture, r *tokenapi.Request) { r.RunID = "run" }, tokenapi.CodeNotRunning},
		{"other cluster", func(_ *fixture, r *tokenapi.Request) { r.Cluster = "member-b" }, tokenapi.CodeNotRunning},
		{"no cluster", func(f *fixture, r *tokenapi.Request) { r.Cluster, f.snap.Cluster = "", "" }, tokenapi.CodeNotRunning},
		{"replaced Tenant", func(f *fixture, _ *tokenapi.Request) { f.in.Tenants[0].UID = "tenant-new" }, tokenapi.CodeNotRunning},
		{"deleted Tenant", func(f *fixture, _ *tokenapi.Request) { f.in.Tenants = nil }, tokenapi.CodeNotRunning},
		{"cache not synced", func(f *fixture, _ *tokenapi.Request) { f.unsynced, f.in.Tenants = true, nil }, tokenapi.CodeUnavailable},
		{"store down", func(f *fixture, _ *tokenapi.Request) { f.err = errors.New("no connection") }, tokenapi.CodeUnavailable},
	} {
		for _, audience := range []string{"varroa", "workspace", "reach/1"} {
			f, req := newFixture(), request(audience)
			tc.edit(f, &req)
			if got := f.ask(t, req); got != (tokenapi.Reply{Code: tc.want}) {
				t.Errorf("%s, %s: reply = %v, want the code %s", tc.name, audience, got, tc.want)
			}
		}
	}
	if out := newFixture().responder().handle(context.Background(), []byte("{")); string(out) != `{"ok":false,"code":"not_running"}` {
		t.Errorf("a request that does not decode: %s", out)
	}
}

// countedSessions counts the reads of all the replicas.
type countedSessions struct {
	Sessions
	reads *atomic.Int32
}

func (c countedSessions) GetSession(ctx context.Context, id uuid.UUID) (agent.Session, error) {
	c.reads.Add(1)
	return c.Sessions.GetSession(ctx, id)
}

// TestRunAnswersInOneQueueGroup proves that one of two replicas answers each
// request over the bus.
func TestRunAnswersInOneQueueGroup(t *testing.T) {
	url := bustest.StartDenyServer(t).URL()
	connect := func() *bus.Conn {
		conn, err := bus.Connect(url, bus.Config{Username: bustest.ClientUser, Password: bustest.ClientPassword, Logger: slog.Default()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Close)
		return conn
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var first, second atomic.Int32
	for _, reads := range []*atomic.Int32{&first, &second} {
		conn, r := connect(), newFixture().responder()
		r.Sessions = countedSessions{r.Sessions, reads}
		go func() { _ = r.Run(ctx, conn) }()
	}
	relay := tokenapi.Relay{Conn: connect()}
	asked := int32(0)
	bustest.Eventually(t, "each replica answers a request", func() bool {
		got, err := relay.Ask(ctx, request("varroa"))
		if err != nil {
			return false
		}
		asked++
		if !got.OK || got.SessionToken == "" {
			t.Fatalf("reply = %v", got)
		}
		return first.Load() > 0 && second.Load() > 0
	})
	if got := first.Load() + second.Load(); got != asked {
		t.Errorf("%d requests gave %d answers", asked, got)
	}
}
