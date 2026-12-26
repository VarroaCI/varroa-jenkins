package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/sandboxapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/tokenapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/tokenreply"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller/agenttasks/tokenendpoint"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
	"github.com/varroaci/varroa-jenkins/internal/secrets/secretstest"
)

const (
	taskEngineRole = "task-role-5d1e"
	taskEnginePath = secretstest.MountV2 + "/task-path-8c04"
	taskModelHost  = "models.example.org"
	taskValue      = "stub-model-key <&> 41bb7e"
)

var taskRunID = uuid.MustParse("019a0000-0000-7000-8000-000000000005")

// TestTaskEvents proves that an event names its task, and that two tasks have their
// own events.
func TestTaskEvents(t *testing.T) {
	var got []string
	events := &secretEvents{cluster: "core", publish: func(e activity.Event) {
		got = append(got, e.Type+" "+e.SecretName+" "+e.Message)
	}, now: func() time.Time { return time.Unix(1_750_000_000, 0) }}
	locked := fmt.Errorf("with a second text: %w", secrets.NewError(secrets.ReasonEngineLocked))
	events.noteTask("payments", "review", "model", locked)
	events.noteTask("payments", "review", "model", locked)
	events.noteTask("payments", "triage", "model", locked)
	events.noteTask("payments", "review", "model", nil)
	want := []string{
		"secret.refused model The read of model for the task review failed: EngineLocked.",
		"secret.refused model The read of model for the task triage failed: EngineLocked.",
		"secret.read model The secrets engine gave model to the task review.",
	}
	if !slices.Equal(got, want) {
		t.Errorf("events\n%q\nwant\n%q", got, want)
	}
}

// TestEachClaimGetsAnEvent refuses one login for two rules. Each rule gets its event,
// and an equal refusal gets none, for a task and for a forge call.
func TestEachClaimGetsAnEvent(t *testing.T) {
	for _, task := range []string{"review", ""} {
		var got []string
		events := &secretEvents{cluster: "core", publish: func(e activity.Event) { got = append(got, e.Message) },
			now: func() time.Time { return time.Unix(1_750_000_000, 0) }}
		for _, claim := range []string{"task", "fork", "task", "stub-unknown", "stub-other"} {
			refused := secrets.NewError(secrets.ReasonLoginRefused)
			refused.Claim = claim
			events.noteTask("payments", task, "model", refused)
		}
		if len(got) != 3 || !strings.HasSuffix(got[0], "LoginRefused (task).") ||
			!strings.HasSuffix(got[1], "LoginRefused (fork).") || !strings.HasSuffix(got[2], "LoginRefused.") {
			t.Errorf("task %q: events %q, want one for each known claim and one for the others", task, got)
		}
	}
}

// TestTaskEngineOff passes no store and no connection: a use of one is a panic.
func TestTaskEngineOff(t *testing.T) {
	if tasks, workspace := taskEngine(nil, nil, nil, "core", nil, nil); tasks != nil || workspace != nil {
		t.Error("the token endpoint reads the engine with the feature off")
	}
}

// taskRuns is the session row of one run, and the cache of the agent runner.
type taskRuns struct {
	session agent.Session
	tenant  v1alpha1.Tenant
}

func (r taskRuns) GetSession(context.Context, uuid.UUID) (agent.Session, error) {
	return r.session, nil
}
func (r taskRuns) Snapshot() accept.Input { return accept.Input{Tenants: []v1alpha1.Tenant{r.tenant}} }
func (r taskRuns) Synced() bool           { return true }

// taskActors accepts each token as the token of the run.
type taskActors struct{}

func (taskActors) Verify(context.Context, string) (string, error) { return taskRunID.String(), nil }

// TestEngineValueIsInNoStore writes a task, starts its sandbox, and asks the token
// endpoint over a bus with the real agent runner. Only the answer to the egress
// gateway has the value. No message between two processes has the role or the path.
func TestEngineValueIsInNoStore(t *testing.T) {
	engine := secretstest.NewMemory(time.Now)
	engine.Write(taskEnginePath, map[string]any{"token": taskValue + "\n"})
	engine.Allow(secretstest.Rule{Role: taskEngineRole, Claims: map[string]string{"purpose": "agent_task", "tenant": "payments", "task": "review", "fork": "false"},
		Paths: []string{taskEnginePath}})
	declare := func(id, use string) v1alpha1.EngineCredential {
		return v1alpha1.EngineCredential{ID: id, Kind: v1alpha1.EngineCredentialSecretText, Use: use, AllowedHosts: []string{taskModelHost},
			From: v1alpha1.EngineRef{Engine: "main", Role: taskEngineRole, Path: taskEnginePath, Fields: map[string]string{"secret": "token"}}}
	}
	tenant := v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments", UID: "uid-1"},
		Spec: v1alpha1.TenantSpec{Namespaces: []string{"ns-a"}, Pipelines: &v1alpha1.TenantPipelinesSpec{AgentNamespace: "agents",
			Secrets: &v1alpha1.TenantSecretsSpec{Credentials: []v1alpha1.EngineCredential{
				declare("model", v1alpha1.EngineCredentialUseAgentTask), declare("build", v1alpha1.EngineCredentialUsePipeline),
			}}}},
	}
	sandboxes := newSandboxFixture()
	store := sandboxes.store
	crdstore.MustSeed(store, engineObject("main", "u1", "memory", 1, 0), &tenant)

	reach := func(id string) v1alpha1.AgentTaskReach {
		return v1alpha1.AgentTaskReach{Host: taskModelHost, Credential: &v1alpha1.AgentTaskReachCredential{EngineCredential: id, Header: "Authorization"}}
	}
	spec := v1alpha1.AgentTaskSpec{Reach: []v1alpha1.AgentTaskReach{reach("model")}}
	if r := applyTask(t, agentTaskOps{store: store, cluster: fakeTaskCluster{}, logger: slog.New(slog.DiscardHandler)},
		taskapi.ApplyRequest{Tenant: "payments", Namespace: "ns-a", Name: "review", Spec: spec, Create: true}); !r.OK {
		t.Fatalf("the write of the task = %+v", r)
	}
	start := sandboxStart()
	start.Workspace, start.Reach = nil, []sandboxapi.Reach{{Host: taskModelHost, Declaration: "model", Header: "Authorization"}}
	if r := sandboxes.doStart(t, start); !r.OK || len(sandboxes.runtime.runs[sandboxRun].Rules) != 2 {
		t.Fatalf("the start of the sandbox = %+v", r)
	}

	// The bus: the tap, the stub of the recorder, the agent runner, and the operator.
	server := startLedgerActionNATS(t)
	connect := func() *bus.Conn {
		conn, err := bus.Connect(server.ClientURL())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Close)
		return conn
	}
	tap := &busTap{inboxes: map[string]bool{}, subjects: map[string]int{}}
	tapConn, recorder, runner, operator := connect(), connect(), connect(), connect()
	if _, err := tapConn.NATSConn().Subscribe(">", tap.take); err != nil {
		t.Fatal(err)
	}
	var signedMu sync.Mutex
	var identities []string
	var asked []identity.Subject
	if _, err := recorder.NATSConn().Subscribe(bus.LedgerIdentitySubject("core", bus.IdentityKindOperator), func(m *nats.Msg) {
		var req identity.Request
		if err := json.Unmarshal(m.Data, &req); err != nil {
			t.Error("the identity request is not JSON")
		}
		claims := forgeClaims(req.Subject)
		claims["task"], claims["fork"] = req.Subject.Task, req.Subject.Fork
		token := engine.Sign(secretstest.KeyCurrent, claims)
		signedMu.Lock()
		identities, asked = append(identities, token.Raw()), append(asked, req.Subject)
		signedMu.Unlock()
		reply, err := identity.EncodeReply(identity.Reply{Token: token})
		if err != nil {
			t.Error("the reply has no encoded form")
		}
		_ = m.Respond(reply)
	}); err != nil {
		t.Fatal(err)
	}
	for _, conn := range []*bus.Conn{tapConn, recorder} {
		if err := conn.NATSConn().Flush(); err != nil {
			t.Fatal(err)
		}
	}

	log := &lockedBuffer{}
	logger := slog.New(slog.NewJSONHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	runs := taskRuns{tenant: tenant}
	values, err := snapshot.Snapshot{Task: snapshot.Task{Namespace: "ns-a", Name: "review", UID: "task-uid"}, Tenant: "payments", TenantUID: "uid-1", Cluster: "core",
		Reach: []v1alpha1.AgentTaskReach{reach("model"), reach("build")}}.Context()
	if err != nil {
		t.Fatal(err)
	}
	runs.session = agent.Session{ID: taskRunID, Kind: agent.KindAgentTask, State: agent.StateRunning, Context: values}
	responder := &tokenreply.Responder{Sessions: runs, Cache: runs, Key: []byte(strings.Repeat("k", 32)), Now: time.Now, Logger: logger}
	go func() { _ = responder.Run(t.Context(), runner) }()

	var events []activity.Event
	publisher := activity.NewPublisher("core", operator)
	publish := func(e activity.Event) {
		events = append(events, e)
		publisher.Publish(e)
	}
	tasks, workspace := taskEngine(forgeEngine(true, store, operator, "core", publish, logger), store, operator, "core", publish, logger)
	reader := tasks.Reader.(*engineReader)
	if reader.limits != tokenendpoint.EngineLimits || workspace.Reader != tasks.Reader || workspace.Events == nil {
		t.Errorf("the readers of the token endpoint have the limits %+v", reader.limits)
	}
	reader.open = func(v1alpha1.SecretsEngineSpec) (secrets.Provider, error) { return engine, nil }
	handler := &tokenendpoint.Handler{Cluster: "core", Actors: taskActors{}, Runs: tokenapi.Relay{Conn: operator}, Tenants: store, Engine: tasks, Logger: logger}
	var refusals strings.Builder
	ask := func(audience string) (int, string) {
		form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:token-exchange"}, "subject_token": {"actor"},
			"subject_token_type": {"urn:ietf:params:oauth:token-type:jwt"}, "audience": {audience}}
		req := httptest.NewRequest(http.MethodPost, tokenendpoint.Path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			refusals.WriteString(rec.Body.String())
		}
		return rec.Code, rec.Body.String()
	}

	// The agent runner subscribes in its own goroutine.
	code, answer := ask("reach/0")
	for deadline := 0; code != http.StatusOK && deadline < 500; deadline++ {
		time.Sleep(10 * time.Millisecond)
		code, answer = ask("reach/0")
	}
	forms := secretstest.Forms(t, taskValue)
	if code != http.StatusOK || !secretstest.Holds(answer, forms) {
		t.Fatalf("the answer has the code %d and not the value", code)
	}
	if code, _ := ask("reach/1"); code != http.StatusForbidden {
		t.Errorf("a build credential = %d, want 403", code)
	}
	engine.SetLocked(true)
	if code, _ := ask("reach/0"); code != http.StatusServiceUnavailable {
		t.Errorf("a locked engine = %d, want 503", code)
	}
	signedMu.Lock()
	want := identity.Subject{Purpose: identity.PurposeAgentTask, Tenant: "payments", Task: "review", Fork: "false"}
	if len(asked) != 2 || asked[0] != want || asked[1] != want {
		t.Errorf("the identity requests are %+v, want two times %+v", asked, want)
	}
	forms = secretstest.Forms(t, append([]string{taskValue}, identities...)...)
	signedMu.Unlock()
	kinds := make([]string, 0, len(events))
	for _, e := range events {
		kinds = append(kinds, e.Type+" "+e.SecretName+" "+e.Reason)
	}
	if !slices.Equal(kinds, []string{"secret.read model ", "secret.refused build InvalidReference", "secret.refused model EngineLocked"}) {
		t.Errorf("events = %q", kinds)
	}

	waitTap := func(subject, text string) {
		t.Helper()
		if err := operator.NATSConn().Publish(subject, []byte(text)); err != nil {
			t.Fatal(err)
		}
		for range 500 {
			tap.mu.Lock()
			seen := tap.subjects[subject]
			tap.mu.Unlock()
			if seen > 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("the tap has no message on %s", subject)
	}
	// A message after the others proves that the tap has them all.
	waitTap("test.last", "end")

	objects := func() string {
		var out strings.Builder
		for _, kind := range []string{"tenants", "agenttasks", "secretsengines"} {
			list, err := store.ListObjects(t.Context(), v1alpha1.SchemeGroupVersion.WithResource(kind), "", "")
			if err != nil || len(list) == 0 {
				t.Fatalf("%d objects of %s, %v", len(list), kind, err)
			}
			for _, o := range list {
				raw, err := json.Marshal(o.Object)
				if err != nil {
					t.Fatal(err)
				}
				out.Write(raw)
			}
		}
		return out.String()
	}
	marshal := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	places := func() map[string]string {
		tap.mu.Lock()
		defer tap.mu.Unlock()
		return map[string]string{"the log": log.String(), "an event": marshal(events), "a refusal": refusals.String(), "the bus": tap.messages.String(),
			"an object": objects(), "the sandbox": marshal(sandboxes.runtime.runs)}
	}
	found := places()
	for place, text := range found {
		if text == "" {
			t.Errorf("the search does not see %s", place)
		}
		if secretstest.Holds(text, forms) {
			t.Errorf("the value or an identity is in %s", place)
		}
	}
	if text := found["the bus"]; !strings.Contains(text, `"declaration":"model"`) || strings.Contains(text, taskEngineRole) || strings.Contains(text, taskEnginePath) {
		t.Error("a message has the role or the path, or no message names the declaration")
	}
	if !secretstest.Holds(tap.identities.String(), forms) {
		t.Error("the search does not find the identity in the answer to its request")
	}

	// Each place gives a planted text to the search.
	logger.Info("planted", "text", taskValue)
	events = append(events, activity.Event{Message: taskValue})
	refusals.WriteString(taskValue)
	waitTap("test.planted", taskValue)
	planted := &v1alpha1.AgentTask{ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "planted"}, Spec: v1alpha1.AgentTaskSpec{Goal: taskValue}}
	crdstore.MustSeed(store, planted)
	run := sandboxes.runtime.runs[sandboxRun]
	run.Env = map[string]string{"KEY": taskValue}
	sandboxes.runtime.runs[sandboxRun] = run
	for place, text := range places() {
		if !secretstest.Holds(text, forms) {
			t.Errorf("the search does not find a planted text in %s", place)
		}
	}
}
