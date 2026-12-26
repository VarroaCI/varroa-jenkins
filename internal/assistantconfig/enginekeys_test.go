package assistantconfig

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/loop"
	"github.com/varroaci/varroa-jenkins/internal/agent/provider"
	"github.com/varroaci/varroa-jenkins/internal/agent/provider/factories"
	"github.com/varroaci/varroa-jenkins/internal/agent/provider/providertest"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/secretstest"
)

const engineKeyPath = secretstest.MountV2 + "/models/lab"

// engineFixture is an engine in memory with the key of the provider lab, and a clock.
type engineFixture struct {
	memory   *secretstest.Memory
	engine   *v1alpha1.SecretsEngine
	known    bool
	now      time.Time
	reported []string
	source   *EngineSource
}

func newEngineFixture(key string) *engineFixture {
	f := &engineFixture{memory: secretstest.NewMemory(time.Now), known: true, now: time.Unix(1_750_000_000, 0),
		engine: &v1alpha1.SecretsEngine{ObjectMeta: metav1.ObjectMeta{Name: "main", UID: types.UID("u1"), Generation: 1}}}
	f.memory.Write(engineKeyPath, map[string]any{"key": key, "blank": " \n"})
	f.memory.Allow(secretstest.Rule{Role: "models", Paths: []string{engineKeyPath},
		Claims: map[string]string{"purpose": "assistant", "model_provider": "lab"}})
	f.source = &EngineSource{
		Engines: func() ([]*v1alpha1.SecretsEngine, bool) {
			if f.engine == nil {
				return nil, f.known
			}
			return []*v1alpha1.SecretsEngine{f.engine}, f.known
		},
		Tokens: secretstest.TokenFunc(func(_ context.Context, by secrets.Subject, _ string) (secrets.Token, error) {
			return f.memory.Sign(secretstest.KeyCurrent, secretstest.Claims(time.Now(), map[string]any{
				"purpose": string(by.Purpose), "model_provider": by.ModelProvider})), nil
		}),
		Report: func(name string, err error) { f.reported = append(f.reported, name+" "+err.Error()) },
		Open:   func(v1alpha1.SecretsEngineSpec) (secrets.Provider, error) { return f.memory, nil },
		Now:    func() time.Time { return f.now },
	}
	return f
}

// engineConfig is an object with the providers lab and other. Each one has a
// reference to the key of lab.
func engineConfig(baseURL string) *v1alpha1.AssistantConfig {
	ref := &v1alpha1.AssistantEngineRef{Engine: "main", Role: "models", Path: engineKeyPath, Field: "key"}
	p := v1alpha1.AssistantProvider{Name: "lab", Kind: v1alpha1.AssistantProviderKindOpenAICompatible, BaseURL: baseURL,
		Models: []string{"m1"}, Trust: v1alpha1.AssistantTrustInternal, EngineRef: ref}
	other := p
	other.Name = "other"
	return &v1alpha1.AssistantConfig{Spec: v1alpha1.AssistantConfigSpec{
		Providers: []v1alpha1.AssistantProvider{p, other}, DefaultProvider: "lab"}}
}

func bytesOf(k provider.Key) string {
	h := http.Header{}
	k.SetHeader(h, "X", "")
	return h.Get("X")
}

func TestKeyFromEngine(t *testing.T) {
	f := newEngineFixture("stub-engine-key\n")
	dir := t.TempDir()
	// The assistant never falls back to a stored key.
	if err := os.WriteFile(filepath.Join(dir, "lab"), []byte("stub-old-file-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := f.source.Build(engineConfig("http://192.0.2.1/v1"), factories.DefaultFactories(), dir).Registry
	if !reg.Available("lab") {
		t.Error("the provider is not available")
	}
	if logins, _, _ := f.memory.Calls(); logins != 0 {
		t.Errorf("%d logins before the first model call, want 0", logins)
	}
	key, err := reg.KeyFor(t.Context(), "lab")
	if err != nil || bytesOf(key) != "stub-engine-key" {
		t.Fatalf("another key, or the error %v", err)
	}
	if len(f.reported) != 0 {
		t.Errorf("reported %q", f.reported)
	}
}

func TestNewKeyAfterCache(t *testing.T) {
	f := newEngineFixture("stub-key-one")
	cfg := engineConfig("http://192.0.2.1/v1")
	reg := f.source.Build(cfg, factories.DefaultFactories(), t.TempDir()).Registry
	step := func(name, want string, wantLogins int) {
		t.Helper()
		key, err := reg.KeyFor(t.Context(), "lab")
		if logins, _, _ := f.memory.Calls(); err != nil || bytesOf(key) != want || logins != wantLogins {
			t.Errorf("%s: another key, the error %v, or %d logins; want %d", name, err, logins, wantLogins)
		}
	}
	step("the first call", "stub-key-one", 1)
	f.memory.Write(engineKeyPath, map[string]any{"key": "stub-key-two"})
	f.now = f.now.Add(299 * time.Second)
	step("after 299 seconds", "stub-key-one", 1)
	f.now = f.now.Add(time.Second)
	step("after 300 seconds", "stub-key-two", 2)

	f.memory.Write(engineKeyPath, map[string]any{"key": "stub-key-three"})
	f.engine = f.engine.DeepCopy()
	f.engine.Generation++
	step("after a change of the engine", "stub-key-three", 3)
	f.memory.Write(engineKeyPath, map[string]any{"key": "stub-key-four"})
	reg = f.source.Build(cfg, factories.DefaultFactories(), t.TempDir()).Registry
	step("after a change of the configuration", "stub-key-four", 4)
}

func TestRefusedKeyNamesProvider(t *testing.T) {
	refusal := func(s *EngineSource, cfg *v1alpha1.AssistantConfig, name string) string {
		t.Helper()
		_, err := s.Build(cfg, factories.DefaultFactories(), t.TempDir()).Registry.KeyFor(t.Context(), name)
		if err == nil {
			t.Fatal("the read gives a key")
		}
		if !errors.Is(err, provider.ErrKeyUnavailable) {
			t.Errorf("%v does not match ErrKeyUnavailable", err)
		}
		return err.Error()
	}
	cfg := engineConfig("http://192.0.2.1/v1")
	blank := engineConfig("http://192.0.2.1/v1")
	blank.Spec.Providers[0].EngineRef.Field = "blank"
	for name, c := range map[string]struct {
		change   func(*engineFixture)
		cfg      *v1alpha1.AssistantConfig
		provider string
		want     string
		reason   string
	}{
		"another claim": {func(*engineFixture) {}, cfg, "other", "The rule on model_provider does not match.", "LoginRefused"},
		"a locked engine": {func(f *engineFixture) { f.memory.SetLocked(true) }, cfg, "lab",
			"The secrets engine is locked. An administrator must unlock it.", "EngineLocked"},
		"a blank field": {func(*engineFixture) {}, blank, "lab", "The secret has no field blank.", "FieldMissing"},
		"no engine object": {func(f *engineFixture) { f.engine = nil }, cfg, "lab",
			"The engine or the path is not in the configuration.", "InvalidReference"},
		"another engine": {func(f *engineFixture) { f.engine.Name = "second" }, cfg, "lab",
			"The engine or the path is not in the configuration.", "InvalidReference"},
		"no first list": {func(f *engineFixture) { f.engine, f.known = nil, false }, cfg, "lab", "Varroa cannot sign", "IdentityUnavailable"},
		"an engine that does not open": {func(f *engineFixture) {
			f.source.Open = func(v1alpha1.SecretsEngineSpec) (secrets.Provider, error) { return nil, errors.New("a cause") }
		}, cfg, "lab", "The engine or the path is not in the configuration.", "InvalidReference"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEngineFixture("stub-engine-key")
			c.change(f)
			text := refusal(f.source, c.cfg, c.provider)
			if !strings.HasPrefix(text, "Varroa cannot read the key of the provider "+c.provider+". ") || !strings.Contains(text, c.want) {
				t.Errorf("text %q, want %q", text, c.want)
			}
			if len(f.reported) != 1 || !strings.HasPrefix(f.reported[0], c.provider+" "+c.reason+": ") {
				t.Errorf("reported %q, want one %s", f.reported, c.reason)
			}
		})
	}
	var off *EngineSource
	if text := refusal(off, cfg, "lab"); !strings.HasSuffix(text, "The engine or the path is not in the configuration.") {
		t.Errorf("the feature off: %q", text)
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	f := newEngineFixture("stub-engine-key")
	if _, err := f.source.Build(cfg, factories.DefaultFactories(), "").Registry.KeyFor(ended, "lab"); err == nil || len(f.reported) != 0 {
		t.Errorf("a run that ended: %v, reported %q", err, f.reported)
	}
}

// emptyHost is a tool host with no tool.
type emptyHost struct{}

func (emptyHost) List(context.Context) ([]agent.ToolDef, error) { return nil, nil }

func (emptyHost) Call(context.Context, string, json.RawMessage) (agent.ToolResult, error) {
	return agent.ToolResult{}, errors.New("no tool")
}

// TestEngineKeyStaysInAdapter runs one session with a key of the engine. The key is
// only in the header of the model call.
func TestEngineKeyStaysInAdapter(t *testing.T) {
	const value = "stub-engine-key-7f3a91c2"
	server := providertest.New(providertest.Script{Turns: []providertest.Turn{{Text: "The answer."}}})
	ts := httptest.NewServer(server)
	defer ts.Close()
	f := newEngineFixture(value)
	snap := f.source.Build(engineConfig(ts.URL+"/v1"), factories.DefaultFactories(), t.TempDir())
	entry, _ := snap.Registry.Get("lab")

	st := store.NewMemory(store.Options{Now: time.Now})
	ask, err := agent.NewEvent(agent.EventUser, agent.UserPayload{Text: "A question."})
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	sess, _, err := st.CreateSession(t.Context(), agent.Session{ID: id, Kind: agent.KindAssistant, Principal: "ada", Cluster: "core",
		Trigger: agent.TriggerManual, Provider: "lab", Model: "m1", KeySource: agent.KeySourceChart,
		DataSharing: agent.DataLogs, State: agent.StateRunning, LeaseOwner: "me", StartedAt: time.Now()}, []agent.EventInput{ask})
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	cfg := loop.RunConfig{
		Host: emptyHost{}, DecideWrite: loop.AlwaysApprove, Provider: entry.Provider, Model: "m1",
		KeyFor:   func(ctx context.Context) (provider.Key, error) { return snap.Registry.KeyFor(ctx, "lab") },
		DaySpend: func(context.Context) (int64, int64, error) { return 0, 1000, nil },
		Store:    st, SessionID: id, Owner: "me", SessionBudget: 1000, StepBudget: 4, ApprovalExpiry: time.Hour,
		Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	if err := loop.Run(t.Context(), cfg, loop.TriggerStart); err != nil {
		t.Fatal(err)
	}
	if sess, err = st.GetSession(t.Context(), id); err != nil || sess.State != agent.StateCompleted {
		t.Fatalf("state %s, %v", sess.State, err)
	}
	events, err := st.Events(t.Context(), id, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	output := logs.String() + fmt.Sprintf("%+v %+v %+v %+v", sess, cfg, snap.Registry, snap.Config)
	for _, e := range events {
		output += string(e.Payload)
	}
	requests := server.Requests()
	if len(requests) != 1 || requests[0].Header.Get("Authorization") != "Bearer "+value {
		t.Fatalf("%d model calls, or a call with another key", len(requests))
	}
	if secretstest.Holds(output+string(requests[0].Body), secretstest.Forms(t, value)) {
		t.Error("an output holds the key")
	}
}
