// Package enginekeytest holds the surroundings of a session whose model key comes
// from the secrets engine: the engine, the recorder, the bus, the model, and the
// session store. Only tests import it.
package enginekeytest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/provider/providertest"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/bus/bustest"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
	"github.com/varroaci/varroa-jenkins/internal/secrets/secretstest"
)

const (
	// Provider is the name of the model provider with the reference.
	Provider = "lab"
	// Cluster is the cluster of the process.
	Cluster = "core"
	// Off is the text of a session with the feature off.
	Off = "Varroa cannot read the key of the provider " + Provider + ". The engine or the path is not in the configuration."
	// Locked is the text of a session while the engine is locked.
	Locked = "Varroa cannot read the key of the provider " + Provider + ". The secrets engine is locked. An administrator must unlock it."

	owner = "me"
	path  = secretstest.MountV2 + "/models/lab"
	// value has characters that JSON and XML write in another form.
	value = "stub-model-key <&> 5be1d0"
)

// Fixture is the surroundings of the sessions of one process.
type Fixture struct {
	Engine *secretstest.Memory
	Model  *providertest.Server
	// Dyn holds the AssistantConfig and the SecretsEngine object.
	Dyn dynamic.Interface
	// Conn is the connection of the process.
	Conn *bus.Conn
	// Store publishes the notices of the sessions on Conn, as the process does.
	Store  store.Store
	Logger *slog.Logger

	log      *lockedBuffer
	tap      *tap
	mu       sync.Mutex
	asked    []identity.Subject
	identity []string
	sessions []uuid.UUID
}

// New starts the surroundings with a model that answers each question. objects are
// more objects of Dyn, with their list kinds in kinds.
func New(t *testing.T, kinds map[schema.GroupVersionResource]string, objects ...runtime.Object) *Fixture {
	t.Helper()
	turns := make([]providertest.Turn, 4)
	for i := range turns {
		turns[i].Text = "The answer."
	}
	f := &Fixture{Engine: secretstest.NewMemory(time.Now), Model: providertest.New(providertest.Script{Turns: turns}),
		log: &lockedBuffer{}, tap: &tap{inboxes: map[string]bool{}, subjects: map[string]int{}}}
	f.Logger = slog.New(slog.NewJSONHandler(f.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.Engine.Write(path, map[string]any{"key": value})
	f.Engine.Allow(secretstest.Rule{Role: "models", Paths: []string{path},
		Claims: map[string]string{"purpose": string(identity.PurposeAssistant), "model_provider": Provider}})
	model := httptest.NewServer(f.Model)
	t.Cleanup(model.Close)

	object := func(kind, name string, spec map[string]any) runtime.Object {
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "varroa.dev/v1alpha1", "kind": kind,
			"metadata": map[string]any{"name": name, "uid": name + "-uid", "generation": int64(1)}, "spec": spec}}
	}
	all := map[schema.GroupVersionResource]string{
		v1alpha1.SchemeGroupVersion.WithResource("assistantconfigs"): "AssistantConfigList",
		v1alpha1.SchemeGroupVersion.WithResource("secretsengines"):   "SecretsEngineList",
	}
	for resource, kind := range kinds {
		all[resource] = kind
	}
	f.Dyn = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), all, append(objects,
		object("SecretsEngine", "main", map[string]any{"audience": "varroa"}),
		object("AssistantConfig", v1alpha1.AssistantConfigName, map[string]any{
			"defaultProvider": Provider,
			"providers": []any{map[string]any{
				"name": Provider, "kind": v1alpha1.AssistantProviderKindOpenAICompatible, "baseURL": model.URL + "/v1",
				"trust": v1alpha1.AssistantTrustInternal, "auth": v1alpha1.AssistantAuthAPIKey, "models": []any{"m1"},
				"engineRef": map[string]any{"engine": "main", "role": "models", "path": path, "field": "key"},
			}},
		}))...)
	f.startBus(t)
	f.Store = store.WithNotify(store.NewMemory(store.Options{Now: time.Now}), f.Conn.Publish, f.Logger)
	return f
}

// startBus starts the tap, the stub of the recorder, and the connection of the
// process, in this order.
func (f *Fixture) startBus(t *testing.T) {
	t.Helper()
	url := bustest.StartDenyServer(t).URL()
	connect := func() *bus.Conn {
		conn, err := bus.Connect(url, bus.Config{Username: bustest.ClientUser, Password: bustest.ClientPassword})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Close)
		return conn
	}
	subscribe := func(subject string, handle nats.MsgHandler) {
		conn := connect().NATSConn()
		if _, err := conn.Subscribe(subject, handle); err != nil {
			t.Fatal(err)
		}
		if err := conn.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	subscribe(">", f.tap.take)
	subscribe(identitySubject, func(m *nats.Msg) {
		var req identity.Request
		if err := json.Unmarshal(m.Data, &req); err != nil {
			t.Error("the identity request is not JSON")
		}
		token := f.Engine.Sign(secretstest.KeyCurrent, secretstest.Claims(time.Now(), map[string]any{
			"purpose": string(req.Subject.Purpose), "model_provider": req.Subject.ModelProvider}))
		f.mu.Lock()
		f.asked, f.identity = append(f.asked, req.Subject), append(f.identity, token.Raw())
		f.mu.Unlock()
		reply, err := identity.EncodeReply(identity.Reply{Token: token})
		if err != nil {
			t.Error("the reply has no encoded form")
		}
		_ = m.Respond(reply)
	})
	f.Conn = connect()
}

// Open gives the engine of the fixture for each settings.
func (f *Fixture) Open(v1alpha1.SecretsEngineSpec) (secrets.Provider, error) { return f.Engine, nil }

// Start stores a running session for the provider and returns it. s has the kind,
// the principal, and the context of the process.
func (f *Fixture) Start(t *testing.T, s agent.Session) agent.Session {
	t.Helper()
	ask, err := agent.NewEvent(agent.EventUser, agent.UserPayload{Text: "A question."})
	if err != nil {
		t.Fatal(err)
	}
	s.ID, s.Cluster, s.Provider, s.Model = uuid.Must(uuid.NewV7()), Cluster, Provider, "m1"
	s.KeySource, s.DataSharing = agent.KeySourceChart, agent.DataLogs
	s.State, s.LeaseOwner, s.StartedAt = agent.StateRunning, owner, time.Now()
	out, _, err := f.Store.CreateSession(t.Context(), s, []agent.EventInput{ask})
	if err != nil {
		t.Fatal(err)
	}
	f.sessions = append(f.sessions, out.ID)
	return out
}

// Ended returns the state of a session and the message of its error event.
func (f *Fixture) Ended(t *testing.T, id uuid.UUID) (agent.SessionState, string) {
	t.Helper()
	s, err := f.Store.GetSession(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	events, err := f.Store.Events(t.Context(), id, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var failure agent.ErrorPayload
	for _, e := range events {
		if e.Type == agent.EventError {
			if err := json.Unmarshal(e.Payload, &failure); err != nil {
				t.Fatal(err)
			}
		}
	}
	return s.State, failure.Message
}

// CheckModelCalls fails unless the model got want calls, each one with the key.
func (f *Fixture) CheckModelCalls(t *testing.T, want int) {
	t.Helper()
	requests := f.Model.Requests()
	if len(requests) != want {
		t.Errorf("%d model calls, want %d", len(requests), want)
	}
	for _, r := range requests {
		if r.Header.Get("Authorization") != "Bearer "+value {
			t.Error("a model call has another key")
		}
	}
}

// Messages returns the number of messages on a subject that the bus had until the last
// CheckNoValue.
func (f *Fixture) Messages(subject string) int { return f.tap.count(subject) }

// CheckNoValue looks for the key and for each identity in the log, in the rows of the
// sessions, in the bodies of the model calls, and in each message of the bus. Only the
// answer to an identity request may hold an identity.
func (f *Fixture) CheckNoValue(t *testing.T) {
	t.Helper()
	conn := f.Conn.NATSConn()
	publish := func(subject, text string) {
		t.Helper()
		if err := conn.Publish(subject, []byte(text)); err != nil {
			t.Fatal(err)
		}
		bustest.Eventually(t, "the tap has no message on "+subject, func() bool { return f.tap.count(subject) > 0 })
	}
	// A message after the others proves that the tap has them all.
	publish("test.last", "end")

	f.mu.Lock()
	asked, hidden := slices.Clone(f.asked), append([]string{value}, f.identity...)
	f.mu.Unlock()
	want := identity.Subject{Purpose: identity.PurposeAssistant, ModelProvider: Provider}
	if len(asked) == 0 || slices.ContainsFunc(asked, func(s identity.Subject) bool { return s != want }) {
		t.Errorf("the identity requests are %+v, want only %+v", asked, want)
	}
	forms := secretstest.Forms(t, hidden...)
	for place, text := range map[string]string{"the log": f.log.String(), "a session": f.rows(t), "a model call": f.bodies(), "the bus": f.tap.text(false)} {
		if text == "" {
			t.Errorf("the search does not see %s", place)
		}
		if secretstest.Holds(text, forms) {
			t.Errorf("a hidden text is in %s", place)
		}
	}
	if !secretstest.Holds(f.tap.text(true), forms) {
		t.Error("the search does not find the identity in the answer to its request")
	}

	// The search finds a planted text.
	f.Logger.Info("planted", "text", value)
	publish("test.planted", hidden[1])
	if !secretstest.Holds(f.log.String(), forms) || !secretstest.Holds(f.tap.text(false), forms) {
		t.Error("the search does not find a planted text")
	}
}

// rows returns each stored session with its events.
func (f *Fixture) rows(t *testing.T) string {
	t.Helper()
	var out strings.Builder
	for _, id := range f.sessions {
		s, err := f.Store.GetSession(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		events, err := f.Store.Events(t.Context(), id, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&out, "%+v\n", s)
		for _, e := range events {
			fmt.Fprintf(&out, "%s %s\n", e.Type, e.Payload)
		}
	}
	return out.String()
}

func (f *Fixture) bodies() string {
	var out strings.Builder
	for _, r := range f.Model.Requests() {
		out.Write(r.Body)
	}
	return out.String()
}

var identitySubject = bus.LedgerIdentitySubject(Cluster, bus.IdentityKindAssistant)

// tap keeps each message of the bus. The answer to an identity request holds the
// identity by design, so the tap keeps it apart.
type tap struct {
	mu         sync.Mutex
	inboxes    map[string]bool
	messages   strings.Builder
	identities strings.Builder
	subjects   map[string]int
}

func (b *tap) take(m *nats.Msg) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if m.Subject == identitySubject {
		b.inboxes[m.Reply] = true
	}
	if b.inboxes[m.Subject] {
		b.identities.Write(m.Data)
		return
	}
	b.subjects[m.Subject]++
	fmt.Fprintf(&b.messages, "%s %s\n", m.Subject, m.Data)
}

func (b *tap) count(subject string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.subjects[subject]
}

func (b *tap) text(identities bool) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if identities {
		return b.identities.String()
	}
	return b.messages.String()
}

// lockedBuffer is a log that two goroutines can write.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
