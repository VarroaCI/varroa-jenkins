package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/loop"
	"github.com/varroaci/varroa-jenkins/internal/agent/provider"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/assistantconfig/enginekeytest"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/bus/bustest"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/enginewatch"
)

// noTools is a tool host with no tool.
type noTools struct{}

func (noTools) List(context.Context) ([]agent.ToolDef, error) { return nil, nil }

func (noTools) Call(context.Context, string, json.RawMessage) (agent.ToolResult, error) {
	return agent.ToolResult{}, errors.New("no tool")
}

// engineAssistant returns the surroundings of an assistant session, and a function
// that runs one session of the runtime of buildAssistant to its end.
func engineAssistant(t *testing.T, enabled bool) (*enginekeytest.Fixture, func() (agent.SessionState, string)) {
	t.Helper()
	f := enginekeytest.New(t, nil)
	var engines *enginewatch.Engines
	if enabled {
		engines = enginewatch.Start(t.Context(), f.Dyn)
	}
	engine := modelKeySource(engines, f.Conn, enginekeytest.Cluster, activity.NewPublisher(enginekeytest.Cluster, f.Conn).Publish)
	if engine != nil {
		engine.Open = f.Open
		bustest.Eventually(t, "the engine cache did not sync", func() bool { _, known := engine.Engines(); return known })
	}
	// The sessions use the store of the fixture, so the DSN has no server.
	rt, err := buildAssistant(t.Context(), true, silentRecordStoreDSN(t), enginekeytest.Cluster, "", f.Dyn, engine, f.Conn.Publish, f.Logger)
	if err != nil || rt == nil {
		t.Fatalf("buildAssistant = %v, %v", rt, err)
	}
	if rt.SecretsEngine != enabled {
		t.Errorf("the runtime says that the engine is on: %v, want %v", rt.SecretsEngine, enabled)
	}
	rt.Store, rt.Owner = f.Store, "me"
	rt.HostFor = func(*auth.Claims) loop.ToolHost { return noTools{} }
	return f, func() (agent.SessionState, string) {
		t.Helper()
		sess := f.Start(t, agent.Session{Kind: agent.KindAssistant, Principal: "ada", Trigger: agent.TriggerManual})
		if err := loop.Run(t.Context(), rt.RunConfig(rt.Live.Load(), &auth.Claims{Subject: "ada"}, sess, provider.Key{}, nil), loop.TriggerStart); err != nil {
			t.Fatal(err)
		}
		return f.Ended(t, sess.ID)
	}
}

func TestSessionWithEngineKey(t *testing.T) {
	f, run := engineAssistant(t, true)
	if state, message := run(); state != agent.StateCompleted {
		t.Fatalf("state %s, %q", state, message)
	}
	f.CheckModelCalls(t, 1)
}

func TestAssistantWithFeatureOff(t *testing.T) {
	f, run := engineAssistant(t, false)
	if state, message := run(); state != agent.StateFailed || message != enginekeytest.Off {
		t.Fatalf("state %s, %q", state, message)
	}
	f.CheckModelCalls(t, 0)
}

// TestNoSecretValueFromModelKey runs one session that the locked engine refuses and
// one session with a model answer.
func TestNoSecretValueFromModelKey(t *testing.T) {
	f, run := engineAssistant(t, true)
	f.Engine.SetLocked(true)
	for range 2 {
		if state, message := run(); state != agent.StateFailed || message != enginekeytest.Locked {
			t.Fatalf("a locked engine: state %s, %q", state, message)
		}
	}
	f.Engine.SetLocked(false)
	if state, message := run(); state != agent.StateCompleted {
		t.Fatalf("state %s, %q", state, message)
	}
	f.CheckModelCalls(t, 1)
	f.CheckNoValue(t)
	if n := f.Messages(bus.ActivityGlobal(enginekeytest.Cluster)); n != 1 {
		t.Errorf("%d activity events, want one refusal", n)
	}
}

func TestKeyRefusalEvents(t *testing.T) {
	now := time.Unix(1_750_000_000, 0)
	var got []string
	refusals := &keyRefusals{cluster: "core", now: func() time.Time { return now }, publish: func(e activity.Event) {
		if e.Type != activity.SecretRefusedType || e.Tenant != "" || e.ItemPath != "" || e.Severity != "warning" || e.Source != "assistant" || e.Cluster != "core" {
			t.Errorf("event %+v", e)
		}
		got = append(got, e.SecretName+" "+e.Reason+": "+e.Message)
	}}
	refused := secrets.NewError(secrets.ReasonLoginRefused)
	refused.Claim = "model_provider"
	refusals.note("lab", refused)
	refusals.note("lab", fmt.Errorf("with a second text: %w", refused))
	refusals.note("lab", secrets.NewError(secrets.ReasonEngineLocked))
	refusals.note("other", refused)
	now = now.Add(time.Hour)
	refusals.note("lab", refused)
	login := "lab LoginRefused: The read of the key of the model provider lab failed: LoginRefused (model_provider)."
	want := []string{login, "lab EngineLocked: The read of the key of the model provider lab failed: EngineLocked.",
		"other LoginRefused: The read of the key of the model provider other failed: LoginRefused (model_provider).", login}
	if !slices.Equal(got, want) {
		t.Errorf("events\n%q\nwant\n%q", got, want)
	}
	if len(refusals.sent) != 1 {
		t.Errorf("the list holds %d keys after one hour, want one", len(refusals.sent))
	}
}
