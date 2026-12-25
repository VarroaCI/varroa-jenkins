package main

import (
	"errors"
	"log/slog"
	"net"
	"runtime/debug"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
)

func tcpPort(t *testing.T, ln net.Listener) int {
	t.Helper()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("address %v", ln.Addr())
	}
	return addr.Port
}

// TestSecretsModes is the table of the three states. Each row is a list of
// messages in the order of arrival.
func TestSecretsModes(t *testing.T) {
	before := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(before) })
	type message struct {
		state   string
		desired bool
		on      bool
	}
	state := func(revision string) message { return message{state: revision} }
	desired := func(on bool) message { return message{desired: true, on: on} }
	for _, tc := range []struct {
		name     string
		messages []message
		mode     secretsMode
		revision string
	}{
		{"no message", nil, secretsUnknown, ""},
		{"a SecretsState", []message{state("r1")}, secretsOn, "r1"},
		{"a new SecretsState", []message{state("r1"), state("r2")}, secretsOn, "r2"},
		{"a desired state with the field", []message{desired(true)}, secretsUnknown, ""},
		{"a desired state with no field", []message{desired(false)}, secretsOff, ""},
		{"on, and the field", []message{state("r1"), desired(true)}, secretsOn, "r1"},
		{"on, and no field", []message{state("r1"), desired(false)}, secretsOff, ""},
		{"off, and the field", []message{desired(false), desired(true)}, secretsUnknown, ""},
		{"off, and the same SecretsState", []message{state("r1"), desired(false), state("r1")}, secretsOn, "r1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := mustNewAgent(t, Config{})
			agent.Logger = slog.New(slog.DiscardHandler)
			for _, m := range tc.messages {
				if m.desired {
					agent.noteDesiredSecretsEngine(m.on)
				} else {
					agent.storeSecretsState(&mitev1.SecretsState{Revision: m.state, EngineName: "main", EngineJson: `{"openbao":{"address":"https://engine.example.test"}}`})
				}
			}
			got := agent.currentSecrets()
			if got.mode != tc.mode || got.revision != tc.revision || (got.reader != nil) != (tc.mode == secretsOn) {
				t.Errorf("mode %v, revision %q, reader %v, want %v and %q", got.mode, got.revision, got.reader != nil, tc.mode, tc.revision)
			}
		})
	}
}

// TestSecretsStateSettings pins the memory limit, the settings that the mite
// cannot use, and that the same revision keeps its reader.
func TestSecretsStateSettings(t *testing.T) {
	before := debug.SetMemoryLimit(1 << 40)
	t.Cleanup(func() { debug.SetMemoryLimit(before) })
	agent := mustNewAgent(t, Config{})
	agent.Logger = slog.New(slog.DiscardHandler)
	opened := 0
	agent.openEngine = func(spec v1alpha1.SecretsEngineSpec) (secrets.Provider, error) {
		opened++
		return nil, errors.New("not usable")
	}
	agent.storeSecretsState(nil)
	if debug.SetMemoryLimit(-1) != 1<<40 {
		t.Error("the memory limit changed with no SecretsState")
	}
	first := &mitev1.SecretsState{Revision: "r1", EngineName: "main", EngineJson: `{}`}
	agent.storeSecretsState(first)
	agent.storeSecretsState(first)
	if got := debug.SetMemoryLimit(-1); got != secretsMemoryLimit {
		t.Errorf("memory limit %d, want 96 MiB", got)
	}
	if opened != 1 {
		t.Errorf("%d providers for one revision", opened)
	}
	_, err := agent.currentSecrets().reader.Read(t.Context(), secrets.Subject{}, []secrets.Ref{{Engine: "main", Role: "r", Path: "p", Fields: []string{"f"}}})
	if reason, _ := secrets.ReasonOf(err); reason != secrets.ReasonInvalidReference {
		t.Errorf("reason %q with settings that are not usable", reason)
	}
	agent.storeSecretsState(&mitev1.SecretsState{Revision: "r2", EngineName: "main", EngineJson: `{`})
	if got := agent.currentSecrets(); got.revision != "r1" || got.mode != secretsOn {
		t.Errorf("a message that is not readable replaced the state: %q", got.revision)
	}
}

// TestSecretsStateDuringIdleWait holds a desired state in the mailbox, because a
// build runs. The command that follows it still applies.
func TestSecretsStateDuringIdleWait(t *testing.T) {
	m := newSecretsMite(t, nil)
	m.setHealth("healthy", "")
	m.sendDesired(&mitev1.DesiredStateCommand{SecretsEngine: true, Cell: true, ApplyWhen: "idle", MaxDeferSec: 1800, DesiredStateHash: "h"})
	m.sendState("r1")
	m.waitMode(t, secretsOn, "r1")
	wantValue(t, m.read(t, nil))
	deadline := time.Now().Add(secretsTestWait)
	for {
		if waits, _ := m.loadDeferState(); waits {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the desired state does not wait")
		}
		time.Sleep(time.Millisecond)
	}
	m.sendState("r2")
	m.waitMode(t, secretsOn, "r2")
}

// TestDesiredStateAloneIsNotOn sends a desired state with the field and no
// SecretsState.
func TestDesiredStateAloneIsNotOn(t *testing.T) {
	m := newSecretsMite(t, nil)
	m.sendDesired(&mitev1.DesiredStateCommand{})
	m.waitMode(t, secretsOff, "")
	m.sendDesired(&mitev1.DesiredStateCommand{SecretsEngine: true, Cell: true})
	m.waitMode(t, secretsUnknown, "")
	if got := m.read(t, nil); got.Reason != string(secrets.ReasonIdentityUnavailable) || !got.Retry {
		t.Errorf("reason %q, want IdentityUnavailable", got.Reason)
	}
}

// TestDeletedEngineEndsReads sends a SecretsState that names no engine. The mite
// drops the settings that it had, and the next engine works again.
func TestDeletedEngineEndsReads(t *testing.T) {
	m := newSecretsMite(t, nil)
	m.sendState("r1")
	m.waitMode(t, secretsOn, "r1")
	wantValue(t, m.read(t, nil))
	logins, _, _ := m.engine.Calls()
	m.gateway.toMite <- &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_SecretsState{SecretsState: &mitev1.SecretsState{Revision: "none"}}}
	m.waitMode(t, secretsOn, "none")
	if got := m.read(t, nil); got.Reason != string(secrets.ReasonInvalidReference) || got.Retry || len(got.Values) != 0 {
		t.Errorf("reason %q and %d values, want InvalidReference", got.Reason, len(got.Values))
	}
	if after, _, _ := m.engine.Calls(); after != logins {
		t.Error("a read after the delete reaches the engine")
	}
	m.sendState("r2")
	m.waitMode(t, secretsOn, "r2")
	wantValue(t, m.read(t, nil))
}

// TestTurnOffReachesMite sends the desired state of an operator with the feature
// off, also with an apply that waits for a build.
func TestTurnOffReachesMite(t *testing.T) {
	m := newSecretsMite(t, nil)
	m.sendState("r1")
	m.waitMode(t, secretsOn, "r1")
	m.sendDesired(&mitev1.DesiredStateCommand{Cell: true, ApplyWhen: "idle", MaxDeferSec: 1800})
	m.waitMode(t, secretsOff, "")
	if status, _, err := m.call(t, "POST", "/v1/secrets/read", m.loopbackToken, readBody(nil)); err != nil || status != 404 {
		t.Errorf("status %d, %v, want 404", status, err)
	}
}
