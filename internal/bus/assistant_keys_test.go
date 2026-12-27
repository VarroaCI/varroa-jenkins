package bus

import (
	"bytes"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
)

// streamSubjectFilters lists the subject filter of every JetStream stream that
// the bus creates, and of each key-value bucket and object store. The agent task
// stream has a copy here, because its package imports this one. The test of
// internal/agenttask/startreq reads its real filters.
var streamSubjectFilters = slices.Concat(
	StreamConfig("s").Subjects,
	BuildsStreamConfig("s").Subjects,
	ActivityStreamConfig("s").Subjects,
	WebhookStreamConfig("s", 1).Subjects,
	[]string{"agenttasks.start.>", "agenttasks.conflict.>", "$KV.>", "$O.>"},
)

// natsSubjectMatches reports whether a NATS subject matches a filter. A "*"
// token matches one token, and a trailing ">" matches one or more tokens.
func natsSubjectMatches(filter, subject string) bool {
	f := strings.Split(filter, ".")
	s := strings.Split(subject, ".")
	for i, tok := range f {
		if tok == ">" {
			return i < len(s)
		}
		if i >= len(s) {
			return false
		}
		if tok != "*" && tok != s[i] {
			return false
		}
	}
	return len(f) == len(s)
}

// TestNoStreamCapturesCredentialSubjects pins that no JetStream stream holds a
// credential or log subject. The key subject, the desired-state subject, the
// controller log subject, the controller preview subject, and the identity
// subjects are core NATS requests that carry sensitive data. The two pipeline subjects
// of an agent task carry the inputs of a build, and the recorder needs their reply.
func TestNoStreamCapturesCredentialSubjects(t *testing.T) {
	credential := map[string]string{
		"assistant key set":   OperatorAssistantKeysSubject("core", "set"),
		"assistant key clear": OperatorAssistantKeysSubject("core", "clear"),
		// SecretsState and the token grant use this subject too.
		"desired state":       MiteDesiredSubject("core", "varroa-system", "smoke"),
		"tenant door":         OperatorTenantsSubject("member-b", "door"),
		"catalog door":        OperatorCatalogSubject("cluster-b", "sourcedoor"),
		"catalog webhook":     OperatorCatalogSubject("core", "sourcewebhook"),
		"controller log":      OperatorControllersSubject("core", "logs"),
		"controller preview":  OperatorControllersSubject("core", "preview"),
		"cell identity reply": "_INBOX_gateway.request.1",
		"cell identity":       LedgerIdentitySubject("core", IdentityKindCell),
		"operator identity":   LedgerIdentitySubject("member-b", IdentityKindOperator),
		"assistant identity":  LedgerIdentitySubject("core", IdentityKindAssistant),
		"pipeline start":      AgentTasksPipelineStartSubject,
		"pipeline cancel":     AgentTasksPipelineCancelSubject,
	}
	for name, subject := range credential {
		for _, filter := range streamSubjectFilters {
			if natsSubjectMatches(filter, subject) {
				t.Errorf("stream filter %q captures the %s subject %q", filter, name, subject)
			}
		}
	}
}

// TestNATSSubjectMatchesFilter pins the matcher the stream test relies on.
func TestNATSSubjectMatchesFilter(t *testing.T) {
	cases := []struct {
		filter, subject string
		want            bool
	}{
		{"mite.*.*.*.out", "mite.core.ns.name.out", true},
		{"mite.*.*.*.out", "mite.core.ns.name.desired", false},
		{"activity.>", "activity.a.b", true},
		{"activity.>", "activity", false},
		{"operator.>", "operator.core.assistantkeys.set", true},
	}
	for _, tc := range cases {
		if got := natsSubjectMatches(tc.filter, tc.subject); got != tc.want {
			t.Errorf("natsSubjectMatches(%q, %q) = %v, want %v", tc.filter, tc.subject, got, tc.want)
		}
	}
}

// TestAssistantKeyRequestRedactsInLogs pins that every log and format path of
// the key request hides the key.
func TestAssistantKeyRequestRedactsInLogs(t *testing.T) {
	const key = "sk-redact-probe-b41c"
	req := AssistantKeyRequest{Provider: "smoke", APIKey: []byte(key)}

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	logger.Info("key request", "req", req)
	logger.Info("key request by value", slog.Any("req", req))
	logger.Info("key request pointer", "req", &req)

	outputs := []string{
		buf.String(),
		fmt.Sprintf("%v", req),
		fmt.Sprintf("%+v", req),
		fmt.Sprintf("%#v", req),
		req.String(),
		fmt.Sprintf("%v", &req),
	}
	for i, out := range outputs {
		if strings.Contains(out, key) {
			t.Fatalf("output %d holds the key: %s", i, out)
		}
	}
	if !strings.Contains(outputs[1], "smoke") {
		t.Fatalf("redacted form drops the provider: %s", outputs[1])
	}
}
