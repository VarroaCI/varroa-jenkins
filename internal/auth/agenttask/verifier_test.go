package agenttask

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	agentstore "github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	tasktoken "github.com/varroaci/varroa-jenkins/internal/agenttask/token"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/auth/tenantagent"
	agentaccept "github.com/varroaci/varroa-jenkins/internal/tenantagent/accept"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/token"
)

const principal = "agent:ns-a/tenant-a/tasks/review"

var (
	testKey = []byte(strings.Repeat("k", 32))
	testNow = time.Unix(1700000000, 0)
	runA    = uuid.MustParse("019a0000-0000-7000-8000-00000000000a")
	runB    = uuid.MustParse("019a0000-0000-7000-8000-00000000000b")
)

type fixture struct {
	sess     agent.Session
	snap     snapshot.Snapshot
	in       accept.Input
	unsynced bool
	err      error
}

func (f *fixture) Snapshot() accept.Input { return f.in }
func (f *fixture) Synced() bool           { return !f.unsynced }

func (f *fixture) GetSession(_ context.Context, id uuid.UUID) (agent.Session, error) {
	if f.err != nil {
		return agent.Session{}, f.err
	}
	if id != runA && id != runB {
		return agent.Session{}, fmt.Errorf("%w: session %s", agentstore.ErrNotFound, id)
	}
	values, err := f.snap.Context()
	f.sess.ID, f.sess.Context = id, values
	return f.sess, err
}

func newFixture() *fixture {
	return &fixture{
		sess: agent.Session{Kind: agent.KindAgentTask, State: agent.StateRunning, Principal: principal},
		snap: snapshot.Snapshot{
			Task: snapshot.Task{Namespace: "ns-a", Name: "review", UID: "uid-task"}, Tenant: "tenant-a", TenantUID: "uid-tenant", Cluster: "core",
		},
		in: accept.Input{
			MaxPerTenant: 20,
			Tenants: []v1alpha1.Tenant{{
				ObjectMeta: metav1.ObjectMeta{Name: "tenant-a", UID: "uid-tenant"},
				Spec:       v1alpha1.TenantSpec{Namespaces: []string{"ns-a"}, Pipelines: &v1alpha1.TenantPipelinesSpec{}},
			}},
			Tasks: []v1alpha1.AgentTask{{
				ObjectMeta: metav1.ObjectMeta{Name: "review", Namespace: "ns-a", UID: "uid-task"},
				Spec:       v1alpha1.AgentTaskSpec{TenantRef: v1alpha1.AgentTaskTenantRef{Name: "tenant-a"}},
			}},
		},
	}
}

func keyPath(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(path, testKey, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func (f *fixture) verifier(t *testing.T) *Verifier {
	t.Helper()
	v, err := NewVerifier(keyPath(t), f, f)
	if err != nil {
		t.Fatal(err)
	}
	v.now = func() time.Time { return testNow }
	return v
}

func mint(t *testing.T, sid uuid.UUID) string {
	t.Helper()
	raw, _, err := tasktoken.Mint(testKey, principal, "uid-task", sid, testNow)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func request(path string) *http.Request { return httptest.NewRequest(http.MethodPost, path, nil) }

func TestVerifyAcceptsARunningRun(t *testing.T) {
	f := newFixture()
	disabled := false
	f.in.Tasks[0].Spec.Enabled = &disabled
	for _, path := range []string{"/api/v1/mcp", "/api/v1/task-runs/" + runA.String() + "/report"} {
		claims, sid, matched, err := f.verifier(t).Verify(request(path), mint(t, runA))
		if !matched || err != nil || sid != runA.String() {
			t.Fatalf("%s: session %q, matched %v, %v", path, sid, matched, err)
		}
		if claims.Subject != principal || claims.PreferredUsername != principal || len(claims.Groups) != 0 {
			t.Errorf("%s: claims = %+v", path, claims)
		}
	}
}

func TestVerifyRefusesTheToken(t *testing.T) {
	custom := func(key []byte, aud, iss, sub string, life time.Duration) string {
		raw, _, err := token.MintWith(key, tasktoken.KeyID, aud, iss, sub, "uid-task", runA, testNow, life)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	good := mint(t, runA)
	for name, raw := range map[string]string{
		"other key":        custom([]byte(strings.Repeat("x", 32)), tasktoken.Audience, agentaccept.TokenIssuer, principal, time.Minute),
		"other audience":   custom(testKey, agentaccept.TokenAudience, agentaccept.TokenIssuer, principal, time.Minute),
		"other issuer":     custom(testKey, tasktoken.Audience, "other", principal, time.Minute),
		"human subject":    custom(testKey, tasktoken.Audience, agentaccept.TokenIssuer, "alice", time.Minute),
		"agent subject":    custom(testKey, tasktoken.Audience, agentaccept.TokenIssuer, "agent:ns-a/tenant-a/review", time.Minute),
		"other task":       custom(testKey, tasktoken.Audience, agentaccept.TokenIssuer, "agent:ns-a/tenant-a/tasks/other", time.Minute),
		"expired":          custom(testKey, tasktoken.Audience, agentaccept.TokenIssuer, principal, 0),
		"life too long":    custom(testKey, tasktoken.Audience, agentaccept.TokenIssuer, principal, time.Hour),
		"changed payload":  good[:strings.Index(good, ".")+1] + "e30" + good[strings.LastIndex(good, "."):],
		"unknown run":      mint(t, uuid.MustParse("019a0000-0000-7000-8000-00000000000c")),
		"no signature":     good[:strings.LastIndex(good, ".")+1],
		"another task UID": func() string { raw, _, _ := tasktoken.Mint(testKey, principal, "uid-old", runA, testNow); return raw }(),
	} {
		claims, sid, matched, err := newFixture().verifier(t).Verify(request("/api/v1/mcp"), raw)
		if !matched || err == nil || errors.Is(err, auth.ErrUnavailable) || claims != nil || sid != "" {
			t.Errorf("%s: matched %v, %v", name, matched, err)
		}
	}
}

// TestVerifyPaths proves that a token is valid only on the MCP endpoint and on
// the report routes of its own run.
func TestVerifyPaths(t *testing.T) {
	a, b := runA.String(), runB.String()
	for _, path := range []string{
		"/api/v1/task-runs/" + b + "/report",
		"/api/v1/task-runs/" + a,
		"/api/v1/task-runs/" + a + "/",
		"/api/v1/task-runs/" + a + "/../" + b + "/report",
		"/api/v1/task-runs/" + a + "/../../runs",
		"/api/v1/task-runs/" + a + "x/report",
		"/api/v1/mcp/tools",
		"/api/v1/runs/" + a,
		"/api/v1/me",
	} {
		if _, _, matched, err := newFixture().verifier(t).Verify(request(path), mint(t, runA)); !matched || err == nil {
			t.Errorf("%s: matched %v, %v", path, matched, err)
		}
	}
}

func TestVerifyFollowsTheRun(t *testing.T) {
	for _, tc := range []struct {
		name        string
		edit        func(f *fixture)
		unavailable bool
	}{
		{"ended run", func(f *fixture) { f.sess.State = agent.StateCompleted }, false},
		{"other kind", func(f *fixture) { f.sess.Kind = agent.KindTenantAgent }, false},
		{"other principal", func(f *fixture) { f.sess.Principal = "agent:ns-a/tenant-a/tasks/other" }, false},
		{"deleted task", func(f *fixture) { f.in.Tasks = nil }, false},
		{"replaced task", func(f *fixture) { f.in.Tasks[0].UID = "uid-new" }, false},
		{"task that is not accepted", func(f *fixture) { f.in.MaxPerTenant = 0 }, false},
		{"replaced Tenant", func(f *fixture) { f.in.Tenants[0].UID = "uid-new" }, false},
		{"deleted Tenant", func(f *fixture) { f.in.Tenants = nil }, false},
		{"store down", func(f *fixture) { f.err = errors.New("no connection") }, true},
		{"cache not synced", func(f *fixture) { f.unsynced, f.in = true, accept.Input{} }, true},
	} {
		f := newFixture()
		tc.edit(f)
		_, _, matched, err := f.verifier(t).Verify(request("/api/v1/mcp"), mint(t, runA))
		if !matched || err == nil || errors.Is(err, auth.ErrUnavailable) != tc.unavailable {
			t.Errorf("%s: matched %v, %v", tc.name, matched, err)
		}
	}
}

type noObjects struct{}

func (noObjects) ByUID(string) (*v1alpha1.TenantAgent, bool) { return nil, false }
func (noObjects) AcceptInput() agentaccept.Input             { return agentaccept.Input{} }

// TestVerifiersRouteTheirOwnTokens proves that the verifier of the Tenant agents
// and this verifier each pass over a token of the other.
func TestVerifiersRouteTheirOwnTokens(t *testing.T) {
	agents, err := tenantagent.NewVerifier(keyPath(t), noObjects{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, matched, err := agents.Verify(request("/api/v1/mcp"), mint(t, runA)); matched || err != nil {
		t.Errorf("the Tenant agent verifier with a task token: matched %v, %v", matched, err)
	}
	value, err := token.Mint(testKey, "agent:ns-a/tenant-a/helper", "uid", runA, testNow)
	if err != nil {
		t.Fatal(err)
	}
	h := http.Header{}
	value.SetHeader(h)
	for _, raw := range []string{strings.TrimPrefix(h.Get("Authorization"), "Bearer "), "", "opaque", "a.b.c"} {
		if _, _, matched, err := newFixture().verifier(t).Verify(request("/api/v1/mcp"), raw); matched || err != nil {
			t.Errorf("the task verifier with another token: matched %v, %v", matched, err)
		}
	}
}

func TestNewVerifierRejectsAMissingKey(t *testing.T) {
	if _, err := NewVerifier(filepath.Join(t.TempDir(), "absent"), newFixture(), newFixture()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("NewVerifier = %v", err)
	}
}
