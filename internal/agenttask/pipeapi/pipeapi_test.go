package pipeapi

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/strict"
)

func ask() StartAsk {
	return StartAsk{
		Trigger: TriggerPipeline, Cause: CausePipeline, Tenant: "payments", TenantUID: "tenant-uid", Task: "review",
		Inputs:     map[string]any{"ticket": "A-1", "trigger": "free", "nested": map[string]any{"unknown": true}},
		Caller:     Caller{Cluster: "member-b", Tenant: "payments", JobPath: "payments/deploy", RunID: "r1", StepID: "s1", Attempt: 2, Wait: WaitWaited},
		BuildClass: ClassNotChangeRequest, SourceBranch: "main",
		Trusted:  &Revision{Repository: "https://git.example.com/a/b", Ref: "refs/heads/main", Commit: "c1"},
		Deadline: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC),
	}
}

func encode(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestAskRoundTrip(t *testing.T) {
	want := ask()
	if got, err := DecodeStartAsk(encode(t, want)); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("start = %+v, %v; want %+v", got, err, want)
	}
	cancel := CancelAsk{SessionID: "x", Reason: "why", Canceller: Actor("payments", "r1")}
	if got, err := DecodeCancelAsk(encode(t, cancel)); err != nil || got != cancel || got.Canceller != "run:payments/r1" {
		t.Errorf("cancel = %+v, %v", got, err)
	}
	if got := Key("r1", "s1", 2); got != "pipeline:r1:s1:a2" {
		t.Errorf("key = %q", got)
	}
	// A refusal holds no field of a session.
	if got := string(encode(t, StartReply{Outcome: OutcomeRefused, Reason: ReasonExpired})); got != `{"outcome":"refused","reason":"EXPIRED"}` {
		t.Errorf("refusal = %s", got)
	}
}

func TestAskRefusesUnknownParts(t *testing.T) {
	const value = "value-of-the-part"
	change := func(edit func(m map[string]any)) []byte {
		var m map[string]any
		if err := json.Unmarshal(encode(t, ask()), &m); err != nil {
			t.Fatal(err)
		}
		edit(m)
		return encode(t, m)
	}
	for part, raw := range map[string][]byte{
		"priority":   change(func(m map[string]any) { m["priority"] = value }),
		"hop":        change(func(m map[string]any) { m["caller"].(map[string]any)["hop"] = value }),
		"trigger":    change(func(m map[string]any) { m["trigger"] = value }),
		"cause":      change(func(m map[string]any) { m["cause"] = value }),
		"buildClass": change(func(m map[string]any) { m["buildClass"] = value }),
	} {
		got, err := DecodeStartAsk(raw)
		var unknown *strict.UnknownPartError
		if !errors.As(err, &unknown) || unknown.Part != part || strings.Contains(err.Error(), value) {
			t.Errorf("%s = %v, want its name and no value", part, err)
		}
		if part != "priority" && part != "hop" && got.Task != "review" {
			t.Errorf("%s: the task is %q, want the name for the log line", part, got.Task)
		}
	}
	for name, edit := range map[string]func(*StartAsk){
		"tenant uid": func(a *StartAsk) { a.TenantUID = "" },
		"run":        func(a *StartAsk) { a.Caller.RunID = "" },
		"attempt":    func(a *StartAsk) { a.Caller.Attempt = 0 },
		"deadline":   func(a *StartAsk) { a.Deadline = time.Time{} },
	} {
		a := ask()
		edit(&a)
		if _, err := DecodeStartAsk(encode(t, a)); !errors.Is(err, ErrIncomplete) {
			t.Errorf("no %s = %v, want ErrIncomplete", name, err)
		}
	}
	if _, err := DecodeCancelAsk([]byte(`{"sessionID":"x","canceller":"run:a/b","force":true}`)); err == nil {
		t.Error("a cancel with an unknown field was accepted")
	}
	if _, err := DecodeCancelAsk([]byte(`{"sessionID":"x"}`)); !errors.Is(err, ErrIncomplete) {
		t.Errorf("a cancel with no canceller = %v", err)
	}
}

func TestParseActor(t *testing.T) {
	for actor, want := range map[string][2]string{
		Actor("payments", "r1"):     {"payments", "r1"},
		Actor("ns/controller", "r"): {"ns/controller", "r"},
	} {
		tenant, run, ok := ParseActor(actor)
		if !ok || [2]string{tenant, run} != want {
			t.Errorf("%s = %q, %q, %t; want %q", actor, tenant, run, ok, want)
		}
	}
	for _, actor := range []string{"", "a.person", "run:payments", "run:/r1", "run:payments/", "system:expiry", "agent:ns-a/payments/tasks/review"} {
		if tenant, run, ok := ParseActor(actor); ok || tenant != "" || run != "" {
			t.Errorf("%q = %q, %q, %t; want no run", actor, tenant, run, ok)
		}
	}
}
