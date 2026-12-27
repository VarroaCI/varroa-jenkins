package startreq

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestDecodeRefusesUnknownParts gives each request with a part that this version
// does not know. Each answers an UnknownPartError that names the part, and the
// error text holds no value of the request.
func TestDecodeRefusesUnknownParts(t *testing.T) {
	const head = `"namespace":"ns-a","name":"review","tenant":"tenant-a","tenantUID":"tenant-uid",`
	cases := []struct {
		name string
		body string
		part string
	}{
		{"unknown field", `{` + head + `"triggerType":"manual","triggerKey":"manual:1","future":"private-value"}`, "future"},
		{"unknown trigger type", `{` + head + `"triggerType":"weekly","triggerKey":"weekly:1"}`, "triggerType"},
		{"unknown field of the forge inputs", `{` + head + `"triggerType":"forge","triggerKey":"forge:1","inputs":{"event":"push","future":"private-value"}}`, "future"},
		{"unknown cause", `{` + head + `"triggerType":"manual","triggerKey":"manual:1","cause":"future-cause"}`, "cause"},
		{"comment input of a forge start", `{` + head + `"triggerType":"forge","triggerKey":"forge:1","inputs":{"event":"issue_comment.created","comment":"private-value"}}`, "comment"},
		{"unknown forge event", `{` + head + `"triggerType":"forge","triggerKey":"forge:1","inputs":{"event":"pull_request.labeled"}}`, "inputs.event"},
		{"number in a text field", `{"namespace":"ns-a","name":5,"tenant":"tenant-a","tenantUID":"tenant-uid","triggerType":"manual","triggerKey":"manual:1"}`, "name"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Decode([]byte(c.body))
			var unknown *UnknownPartError
			if !errors.As(err, &unknown) {
				t.Fatalf("Decode err = %v, want an UnknownPartError", err)
			}
			if unknown.Part != c.part {
				t.Fatalf("Part = %q, want %q", unknown.Part, c.part)
			}
			if strings.Contains(err.Error(), "private-value") {
				t.Fatalf("error text holds a value: %q", err.Error())
			}
		})
	}
}

// TestStreamRefusesPipeline refuses the two forms of a start by a build. A user of the
// stream could else start a run that no build asked for.
func TestStreamRefusesPipeline(t *testing.T) {
	const head = `{"namespace":"ns-a","name":"fix","tenant":"tenant-a","tenantUID":"tenant-uid","triggerKey":"pipeline:run-1:step-1:a1",`
	for _, c := range []struct{ name, rest, part string }{
		{"the trigger type pipeline", `"triggerType":"pipeline"}`, "triggerType"},
		{"a follow-up of the cause pipeline", `"triggerType":"follow_up","pullRequest":58,"cause":"pipeline"}`, "cause"},
	} {
		_, err := Decode([]byte(head + c.rest))
		var unknown *UnknownPartError
		if !errors.As(err, &unknown) || unknown.Part != c.part {
			t.Errorf("%s: Decode err = %v, want an UnknownPartError of the part %s", c.name, err, c.part)
		}
	}
}

// TestDecodeNoObject answers ErrNoObject for bytes that hold no JSON object.
func TestDecodeNoObject(t *testing.T) {
	for _, body := range []string{``, `[]`, `null`, `{`, `"text"`} {
		if _, err := Decode([]byte(body)); !errors.Is(err, ErrNoObject) {
			t.Errorf("Decode(%q) err = %v, want ErrNoObject", body, err)
		}
	}
}

// TestDecodeKnownRequests passes each request that a door makes today. A manual
// start with the input ticket and a webhook start with free inputs pass as well.
func TestDecodeKnownRequests(t *testing.T) {
	manual := StartRequest{Namespace: "ns-a", Name: "review", Tenant: "tenant-a", TenantUID: "tenant-uid",
		TriggerType: "manual", TriggerKey: ManualKey(uuid.New()), Inputs: map[string]any{"ticket": "X-1"}}
	webhook := StartRequest{Namespace: "ns-a", Name: "review", Tenant: "tenant-a", TenantUID: "tenant-uid",
		TriggerType: "webhook", TriggerKey: "webhook:u:1", Inputs: map[string]any{"anything": "value"}}
	forge := StartRequest{Namespace: "ns-a", Name: "review", Tenant: "tenant-a", TenantUID: "tenant-uid",
		TriggerType: "forge", TriggerKey: "forge:1", Inputs: map[string]any{"forge": "gitea", "event": EventPush, "repository": "ns/repo"}}
	followUp := StartRequest{Namespace: "ns-a", Name: "fix", Tenant: "tenant-a", TenantUID: "tenant-uid",
		TriggerType: TriggerFollowUp, PullRequest: 58, Cause: "build_failed", TriggerKey: "follow-up:uid-1:58:head-1:build_failed"}
	for _, r := range []StartRequest{manual, webhook, forge, followUp, request()} {
		raw, err := Encode(r)
		if err != nil {
			t.Fatal(err)
		}
		got, err := Decode(raw)
		if err != nil {
			t.Fatalf("Decode(%s) err = %v", raw, err)
		}
		if got.TriggerKey != r.TriggerKey || got.Name != r.Name {
			t.Fatalf("Decode = %+v, want %+v", got, r)
		}
	}
}
