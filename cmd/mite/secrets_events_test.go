package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
)

// secretEventSink holds the secret events that a mite sends.
type secretEventSink struct {
	mu     sync.Mutex
	events []*mitev1.SecretEvent
	fail   int
	failed int
}

// watchSecretEvents takes the secret events of m, and passes on each other message.
func watchSecretEvents(m *secretsMite) *secretEventSink {
	s := &secretEventSink{}
	next := m.gateway.sendFn
	m.gateway.sendFn = func(msg *mitev1.MiteMessage) error {
		e := msg.GetSecretEvent()
		if e == nil {
			return next(msg)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.fail > 0 {
			s.fail--
			s.failed++
			return errors.New("the stream ended")
		}
		s.events = append(s.events, e)
		return nil
	}
	return s
}

func (s *secretEventSink) all() []*mitev1.SecretEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.events)
}

// waitCount waits for n events. An event more than n is an error of a later check.
func (s *secretEventSink) waitCount(t *testing.T, n int) []*mitev1.SecretEvent {
	t.Helper()
	deadline := time.Now().Add(secretsTestWait)
	for {
		if got := s.all(); len(got) >= n || time.Now().After(deadline) {
			if len(got) != n {
				t.Fatalf("%d secret events, want %d: %+v", len(got), n, got)
			}
			return got
		}
		time.Sleep(time.Millisecond)
	}
}

// TestSecretEventOnce proves that a run gives one event for each name, and one more
// for each reason of a refusal. The read of another run gives its own event.
func TestSecretEventOnce(t *testing.T) {
	m := newSecretsMite(t, nil)
	sink := watchSecretEvents(m)
	m.sendState("r1")
	m.waitMode(t, secretsOn, "r1")

	for range 3 {
		wantValue(t, m.read(t, nil))
	}
	missing := func(b *secretsReadBody) { b.Refs[0].Path = testSecretPath + "-absent" }
	for range 3 {
		if got := m.read(t, missing); got.Reason == "" {
			t.Fatal("the read of an absent path has a value")
		}
	}
	wrongRole := func(b *secretsReadBody) { b.Role = "absent" }
	refused := m.read(t, wrongRole)
	if refused.Reason != string(secrets.ReasonLoginRefused) {
		t.Fatalf("reason = %q, want LoginRefused", refused.Reason)
	}
	wantValue(t, m.read(t, func(b *secretsReadBody) { b.RunID, b.BuildNumber = "run-2", 8 }))

	got := sink.waitCount(t, 4)
	slices.SortFunc(got, func(a, b *mitev1.SecretEvent) int {
		return strings.Compare(a.RunId+a.Type+a.SecretName, b.RunId+b.Type+b.SecretName)
	})
	for i, want := range []mitev1.SecretEvent{
		{Type: activity.SecretReadType, RunId: "run-1", BuildNumber: 7, SecretName: "deploy"},
		{Type: activity.SecretRefusedType, RunId: "run-1", BuildNumber: 7, SecretName: "absent", Reason: refused.Reason, Claim: refused.Claim},
		{Type: activity.SecretRefusedType, RunId: "run-1", BuildNumber: 7, SecretName: "deploy", Reason: string(secrets.ReasonReadRefused)},
		{Type: activity.SecretReadType, RunId: "run-2", BuildNumber: 8, SecretName: "deploy"},
	} {
		want.ItemPath = "payments/deploy"
		if *got[i] != want {
			t.Errorf("event %d = %+v, want %+v", i, got[i], &want)
		}
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if text := string(raw); strings.Contains(text, testSecretValue) || strings.Contains(text, testSecretPath) {
		t.Error("an event holds a value or a path of the engine")
	}
}

// TestSecretEventWithNoRunOnceAnHour proves that a read that names no live run
// gives the same event one time in an hour.
func TestSecretEventWithNoRunOnceAnHour(t *testing.T) {
	var clock sync.Mutex
	now := time.Unix(1700000000, 0)
	step := func(d time.Duration) {
		clock.Lock()
		defer clock.Unlock()
		now = now.Add(d)
	}
	m := newSecretsMite(t, func(a *Agent) {
		a.secretEvents.now = func() time.Time {
			clock.Lock()
			defer clock.Unlock()
			return now
		}
	})
	sink := watchSecretEvents(m)
	m.sendState("r1")
	m.waitMode(t, secretsOn, "r1")
	poll := func(b *secretsReadBody) { b.Lookup, b.RunID, b.BuildNumber, b.Role = lookupItem, "", 0, "absent" }

	m.read(t, poll)
	m.read(t, poll)
	sink.waitCount(t, 1)
	step(secretEventEvery - time.Second)
	m.read(t, poll)
	step(time.Second)
	m.read(t, poll)
	for _, e := range sink.waitCount(t, 2) {
		if e.RunId != "" || e.Type != activity.SecretRefusedType {
			t.Errorf("event = %+v, want a refusal with no run", e)
		}
	}
}

// TestSecretEventAfterAFailedSend proves that a failed send does not use up the
// event of the run.
func TestSecretEventAfterAFailedSend(t *testing.T) {
	a := mustNewAgent(t, Config{})
	m := &secretsMite{Agent: a, gateway: &falseGateway{concurrentSendStream: &concurrentSendStream{}}}
	sink := watchSecretEvents(m)
	sink.fail = 1
	setTestStream(a, m.gateway)
	body := &secretsReadBody{ItemPath: "payments/deploy", RunID: "run-1", Lookup: lookupRun, Role: "deploy"}
	deadline := time.Now().Add(secretsTestWait)
	for len(sink.all()) == 0 && time.Now().Before(deadline) {
		// The failed send closes the session, as in a real stream end.
		setTestStream(a, m.gateway)
		a.noteSecretRead(body.Role, body, &secretsReadAnswer{})
		time.Sleep(time.Millisecond)
	}
	if len(sink.all()) != 1 || sink.failed != 1 {
		t.Fatalf("%d events after %d failed sends, want one of each", len(sink.all()), sink.failed)
	}
}

// TestSecretEventLogHasABound proves that the memory of the events has a bound, and
// that it keeps the newest keys.
func TestSecretEventLogHasABound(t *testing.T) {
	var l secretEventLog
	take := func(run string) bool {
		out, _ := l.take(run, run+"/deploy", 0)
		return out
	}
	for i := range 5 * secretEventKeys {
		key := fmt.Sprint(i)
		if !take(key) || take(key) {
			t.Fatalf("key %d does not go out exactly one time", i)
		}
	}
	if n := max(len(l.recent)+len(l.previous), len(l.counts)+len(l.previousCounts)); n > 2*secretEventKeys {
		t.Errorf("%d keys, want at most %d", n, 2*secretEventKeys)
	}
	if take(fmt.Sprint(4 * secretEventKeys)) {
		t.Error("one of the newest keys goes out again")
	}
}

// TestNoEventWithFeatureOff proves that a mite sends no secret event with the
// feature off, and none before the first word of the operator.
func TestNoEventWithFeatureOff(t *testing.T) {
	m := newSecretsMite(t, nil)
	sink := watchSecretEvents(m)
	m.read(t, nil)
	m.sendDesired(&mitev1.DesiredStateCommand{Cell: true})
	m.waitMode(t, secretsOff, "")
	if status, _, err := m.call(t, http.MethodPost, "/v1/secrets/read", m.loopbackToken, readBody(nil)); err != nil || status != http.StatusNotFound {
		t.Fatalf("status %d, %v, want 404", status, err)
	}
	m.sendState("r1")
	m.waitMode(t, secretsOn, "r1")
	m.read(t, func(b *secretsReadBody) { b.RunID = "run-of-the-mode-on" })
	if got := sink.waitCount(t, 1); got[0].RunId != "run-of-the-mode-on" {
		t.Errorf("event = %+v, want only the one of the mode on", got[0])
	}
}

// TestSecretEventBudgetOfARun proves that a run with many names gives a bounded
// number of events, and that it takes no event and no memory of another run.
func TestSecretEventBudgetOfARun(t *testing.T) {
	var l secretEventLog
	if out, _ := l.take("run-2", "run-2/deploy", 0); !out {
		t.Fatal("the first event of run-2 does not go out")
	}
	const names = secretEventRunBudget + 2*secretEventKeys
	sent := 0
	for i := range names {
		out, unsent := l.take("run-1", fmt.Sprintf("run-1/%d", i), 0)
		if out {
			sent++
		}
		if want := max(0, i+1-secretEventRunBudget); unsent != want {
			t.Fatalf("event %d: %d events not sent, want %d", i, unsent, want)
		}
	}
	if sent != secretEventRunBudget {
		t.Errorf("%d events of run-1 went out, want %d", sent, secretEventRunBudget)
	}
	if out, unsent := l.take("run-1", "run-1/0", 0); out || unsent != 0 {
		t.Errorf("a repeated event: out = %t, unsent = %d, want neither", out, unsent)
	}
	if out, _ := l.take("run-2", "run-2/deploy", 0); out {
		t.Error("run-1 pushed the event of run-2 out of the memory")
	}
	if out, _ := l.take("run-2", "run-2/other", 0); !out {
		t.Error("the limit of run-1 stops an event of run-2")
	}

	// A failed send gives its place back.
	var f secretEventLog
	for i := range secretEventRunBudget {
		f.take("run-3", fmt.Sprintf("run-3/%d", i), 0)
	}
	f.forget("run-3", "run-3/0")
	if out, _ := f.take("run-3", "run-3/0", 0); !out {
		t.Error("the event of a failed send does not go out again")
	}
}
