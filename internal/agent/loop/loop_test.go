package loop

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/guide"
	"github.com/varroaci/varroa-jenkins/internal/agent/provider"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
)

// stubHost offers one read tool and one write tool. Every call echoes its name.
type stubHost struct{ calls []string }

func (h *stubHost) List(context.Context) ([]agent.ToolDef, error) {
	return []agent.ToolDef{
		{Name: "get_run", Class: agent.ClassRead},
		{Name: "restart_run", Class: agent.ClassWrite, Schema: json.RawMessage(
			`{"additionalProperties":false,"properties":{"run":{"type":"string"}},"required":["run"],"type":"object"}`)},
		{Name: "call_jenkins_tool", Class: agent.ClassWrite, Hidden: true},
	}, nil
}

func (h *stubHost) Call(_ context.Context, name string, _ json.RawMessage) (agent.ToolResult, error) {
	h.calls = append(h.calls, name)
	return agent.ToolResult{Content: "ok:" + name}, nil
}

// scriptProvider answers one turn of deltas per call.
type scriptProvider struct {
	turns [][]provider.Delta
	n     int
}

func (p *scriptProvider) Stream(context.Context, provider.Key, provider.Request) (<-chan provider.Delta, error) {
	ch := make(chan provider.Delta, 64)
	turn := []provider.Delta{{Stop: provider.StopEndTurn}}
	if p.n < len(p.turns) {
		turn = p.turns[p.n]
	}
	p.n++
	go func() {
		defer close(ch)
		for _, d := range turn {
			ch <- d
		}
	}()
	return ch, nil
}

type noTenants struct{}

func (noTenants) RunTenant(context.Context, string) (string, error)    { return "", nil }
func (noTenants) TenantTenant(context.Context, string) (string, error) { return "", nil }

func toolTurn(id, name, args string) []provider.Delta {
	return []provider.Delta{
		{ToolCall: &provider.ToolCallDelta{Index: 0, ID: id, Name: name, ArgumentsFragment: args}},
		{Usage: &provider.Usage{PromptTokens: 10, CompletionTokens: 5}},
		{Stop: provider.StopToolUse},
	}
}

func textTurn(text string) []provider.Delta {
	return []provider.Delta{
		{Text: text},
		{Usage: &provider.Usage{PromptTokens: 10, CompletionTokens: 5}},
		{Stop: provider.StopEndTurn},
	}
}

type fixture struct {
	st   *store.Memory
	id   uuid.UUID
	host *stubHost
	cfg  RunConfig
}

// newFixture creates a running session under owner-1 with one user message.
func newFixture(t *testing.T, turns ...[]provider.Delta) fixture {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)
	st := store.NewMemory(store.Options{Now: func() time.Time { return now }})
	id, err := agent.NewID()
	if err != nil {
		t.Fatal(err)
	}
	sess := agent.Session{
		ID: id, Kind: agent.KindAssistant, Principal: "u", Cluster: "core",
		Trigger: agent.TriggerManual, Provider: "p", Model: "m",
		KeySource: agent.KeySourceChart, DataSharing: agent.DataLogs,
		State: agent.StateRunning, LeaseOwner: "owner-1",
	}
	user, err := agent.NewEvent(agent.EventUser, agent.UserPayload{Text: "why did it fail"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CreateSession(ctx, sess, []agent.EventInput{user}); err != nil {
		t.Fatal(err)
	}
	host := &stubHost{}
	cfg := RunConfig{
		Host:           host,
		DecideWrite:    AlwaysApprove,
		DaySpend:       func(context.Context) (int64, int64, error) { return 0, 1_000_000, nil },
		Provider:       &scriptProvider{turns: turns},
		Model:          "m",
		Store:          st,
		SessionID:      id,
		Owner:          "owner-1",
		SessionBudget:  100_000,
		StepBudget:     32,
		ApprovalExpiry: time.Hour,
		Tenants:        noTenants{},
		TenantLevels: func(context.Context) (map[string]agent.DataSharing, error) {
			return map[string]agent.DataSharing{}, nil
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return now },
	}
	return fixture{st: st, id: id, host: host, cfg: cfg}
}

func (f fixture) types(t *testing.T) []agent.EventType {
	t.Helper()
	evs, err := f.st.Events(context.Background(), f.id, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]agent.EventType, 0, len(evs))
	for _, e := range evs {
		out = append(out, e.Type)
	}
	return out
}

func (f fixture) session(t *testing.T) agent.Session {
	t.Helper()
	s, err := f.st.GetSession(context.Background(), f.id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRun_ReadToolCompletes(t *testing.T) {
	f := newFixture(t,
		toolTurn("c1", "get_run", `{"run":"r1"}`),
		textTurn("The stage failed."),
	)
	if err := Run(context.Background(), f.cfg, TriggerStart); err != nil {
		t.Fatal(err)
	}
	s := f.session(t)
	if s.State != agent.StateCompleted {
		t.Fatalf("state = %s, want completed", s.State)
	}
	if s.Steps != 2 || s.PromptTokens != 20 {
		t.Errorf("steps = %d prompt = %d, want 2 and 20", s.Steps, s.PromptTokens)
	}
	if len(f.host.calls) != 1 || f.host.calls[0] != "get_run" {
		t.Errorf("host calls = %v, want [get_run]", f.host.calls)
	}
	want := []agent.EventType{agent.EventUser, agent.EventAssistant, agent.EventToolCall,
		agent.EventToolResult, agent.EventAssistant, agent.EventDone}
	if got := f.types(t); !equalTypes(got, want) {
		t.Errorf("event types = %v, want %v", got, want)
	}
}

func TestRun_HiddenToolIsUnknown(t *testing.T) {
	f := newFixture(t,
		toolTurn("c1", "call_jenkins_tool", `{}`),
		textTurn("ok"),
	)
	if err := Run(context.Background(), f.cfg, TriggerStart); err != nil {
		t.Fatal(err)
	}
	if len(f.host.calls) != 0 {
		t.Errorf("a hidden tool ran: %v", f.host.calls)
	}
}

// TestRun_WriteRefusedBySchemaCreatesNoApproval pins that a write call that its
// schema refuses creates no approval, never reaches the host, and gives the
// model the refusal as an error result.
func TestRun_WriteRefusedBySchemaCreatesNoApproval(t *testing.T) {
	ctx := context.Background()
	cases := []struct{ name, args, want string }{
		{"undeclared argument", `{"run":"r1","scope":1}`,
			"input schema validation failed: <root>: additional properties 'scope' not allowed"},
		{"missing argument", `{}`,
			"input schema validation failed: <root>: missing property 'run'"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			kp := &keepProvider{scriptProvider: scriptProvider{turns: [][]provider.Delta{
				toolTurn("c1", "restart_run", tc.args),
				textTurn("ok"),
			}}}
			f.cfg.Provider = kp
			if err := Run(ctx, f.cfg, TriggerStart); err != nil {
				t.Fatal(err)
			}
			if s := f.session(t); s.State != agent.StateCompleted {
				t.Fatalf("state = %s, want completed", s.State)
			}
			page, err := f.st.ListApprovals(ctx, store.ApprovalQuery{Principal: "u", SessionID: f.id})
			if err != nil || len(page.Items) != 0 {
				t.Fatalf("approvals = %v, %v; want none", page.Items, err)
			}
			if len(f.host.calls) != 0 {
				t.Errorf("host calls = %v, want none", f.host.calls)
			}
			want := []agent.EventType{agent.EventUser, agent.EventAssistant, agent.EventToolCall,
				agent.EventToolResult, agent.EventAssistant, agent.EventDone}
			if got := f.types(t); !equalTypes(got, want) {
				t.Errorf("event types = %v, want %v", got, want)
			}
			evs, err := f.st.Events(ctx, f.id, 0, 1000)
			if err != nil {
				t.Fatal(err)
			}
			var res agent.ToolResultPayload
			for _, e := range evs {
				if e.Type == agent.EventToolResult {
					if err := json.Unmarshal(e.Payload, &res); err != nil {
						t.Fatal(err)
					}
				}
			}
			if !res.IsError || res.Content != tc.want {
				t.Errorf("tool_result = %+v, want error %q", res, tc.want)
			}
			var got *provider.Message
			for i := range kp.last.Messages {
				if kp.last.Messages[i].Role == provider.RoleTool {
					got = &kp.last.Messages[i]
				}
			}
			if got == nil || !got.IsError || got.Text != tc.want {
				t.Errorf("provider tool message = %+v, want error %q", got, tc.want)
			}
		})
	}
}

// TestRun_RefusedWriteBesideValidWriteParksOne pins that a refused write in a
// turn does not stop a valid write in the same turn from parking.
func TestRun_RefusedWriteBesideValidWriteParksOne(t *testing.T) {
	ctx := context.Background()
	turn := []provider.Delta{
		{ToolCall: &provider.ToolCallDelta{Index: 0, ID: "c1", Name: "restart_run", ArgumentsFragment: `{"run":"r1","scope":1}`}},
		{ToolCall: &provider.ToolCallDelta{Index: 1, ID: "c2", Name: "restart_run", ArgumentsFragment: `{"run":"r1"}`}},
		{Usage: &provider.Usage{PromptTokens: 10, CompletionTokens: 5}},
		{Stop: provider.StopToolUse},
	}
	f := newFixture(t, turn)
	if err := Run(ctx, f.cfg, TriggerStart); err != nil {
		t.Fatal(err)
	}
	if s := f.session(t); s.State != agent.StateWaitingApproval {
		t.Fatalf("state = %s, want waiting_approval", s.State)
	}
	page, err := f.st.ListApprovals(ctx, store.ApprovalQuery{Principal: "u", SessionID: f.id})
	if err != nil || len(page.Items) != 1 || page.Items[0].CallID != "c2" {
		t.Fatalf("approvals = %v, %v; want one for c2", page.Items, err)
	}
	evs, err := f.st.Events(ctx, f.id, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if e.Type != agent.EventToolResult {
			continue
		}
		var res agent.ToolResultPayload
		if err := json.Unmarshal(e.Payload, &res); err != nil {
			t.Fatal(err)
		}
		if res.CallID == "c1" && !res.IsError {
			t.Errorf("c1 tool_result = %+v, want an error", res)
		}
	}
}

func TestRun_WriteParksThenResumes(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t,
		toolTurn("c1", "restart_run", `{"run":"r1"}`),
		textTurn("Restarted."),
	)
	if err := Run(ctx, f.cfg, TriggerStart); err != nil {
		t.Fatal(err)
	}
	if s := f.session(t); s.State != agent.StateWaitingApproval || s.LeaseOwner != "" {
		t.Fatalf("after park: state = %s lease = %q", s.State, s.LeaseOwner)
	}
	page, err := f.st.ListApprovals(ctx, store.ApprovalQuery{Principal: "u", SessionID: f.id})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("approvals = %v, %v; want one", page.Items, err)
	}
	ap := page.Items[0]
	if ap.State != agent.ApprovalPending || ap.Tool != "restart_run" {
		t.Fatalf("approval = %+v", ap)
	}

	// The approver resolves the approval, appends its result, and takes the lease.
	if _, err := f.st.ResolveApproval(ctx, ap.ID, store.Resolution{State: agent.ApprovalApproved, By: "u", Owner: "u"}); err != nil {
		t.Fatal(err)
	}
	res, err := agent.NewEvent(agent.EventToolResult, agent.ToolResultPayload{CallID: "c1", Name: "restart_run", Content: "ok:restart_run"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.AppendEvent(ctx, f.id, store.Guard{}, res); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.TakeLease(ctx, f.id, "owner-2", []agent.SessionState{agent.StateWaitingApproval}); err != nil {
		t.Fatal(err)
	}
	f.cfg.Owner = "owner-2"
	if err := Run(ctx, f.cfg, TriggerResume); err != nil {
		t.Fatal(err)
	}
	if s := f.session(t); s.State != agent.StateCompleted {
		t.Fatalf("after resume: state = %s, want completed", s.State)
	}
}

func TestRun_KillSwitchCancels(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, textTurn("never"))
	paused := true
	if _, err := f.st.PutSettings(ctx, agent.ScopeGlobal, store.SettingsPatch{Paused: &paused}, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := Run(ctx, f.cfg, TriggerStart); err != nil {
		t.Fatal(err)
	}
	if s := f.session(t); s.State != agent.StateCancelled {
		t.Fatalf("state = %s, want cancelled", s.State)
	}
}

func TestRun_SessionBudgetFails(t *testing.T) {
	f := newFixture(t,
		toolTurn("c1", "get_run", `{}`),
		textTurn("never reached"),
	)
	f.cfg.SessionBudget = 10 // the first call spends 15 tokens
	if err := Run(context.Background(), f.cfg, TriggerStart); err != nil {
		t.Fatal(err)
	}
	if s := f.session(t); s.State != agent.StateFailed {
		t.Fatalf("state = %s, want failed", s.State)
	}
}

func TestRun_StepBudgetFails(t *testing.T) {
	f := newFixture(t, toolTurn("c1", "get_run", `{}`), toolTurn("c2", "get_run", `{}`))
	f.cfg.StepBudget = 1
	if err := Run(context.Background(), f.cfg, TriggerStart); err != nil {
		t.Fatal(err)
	}
	if s := f.session(t); s.State != agent.StateFailed {
		t.Fatalf("state = %s, want failed", s.State)
	}
}

func TestRun_MaxTokensPartialToolCallFails(t *testing.T) {
	f := newFixture(t, []provider.Delta{
		{ToolCall: &provider.ToolCallDelta{Index: 0, ID: "c1", Name: "get_run", ArgumentsFragment: `{"run":`}},
		{Stop: provider.StopMaxTokens},
	})
	if err := Run(context.Background(), f.cfg, TriggerStart); err != nil {
		t.Fatal(err)
	}
	if s := f.session(t); s.State != agent.StateFailed {
		t.Fatalf("state = %s, want failed", s.State)
	}
	if len(f.host.calls) != 0 {
		t.Errorf("a partial tool call ran: %v", f.host.calls)
	}
}

func TestRun_ProviderErrorIsGeneric(t *testing.T) {
	f := newFixture(t, []provider.Delta{{Stop: provider.StopError, Err: io.ErrUnexpectedEOF}})
	if err := Run(context.Background(), f.cfg, TriggerStart); err != nil {
		t.Fatal(err)
	}
	if s := f.session(t); s.State != agent.StateFailed {
		t.Fatalf("state = %s, want failed", s.State)
	}
	evs, _ := f.st.Events(context.Background(), f.id, 0, 1000)
	for _, e := range evs {
		if e.Type == agent.EventError && strings.Contains(string(e.Payload), "unexpected EOF") {
			t.Errorf("the raw provider error reached the transcript: %s", e.Payload)
		}
	}
}

func TestRebuild_TurnsAndResults(t *testing.T) {
	ev := func(typ agent.EventType, payload any) agent.Event {
		in, err := agent.NewEvent(typ, payload)
		if err != nil {
			t.Fatal(err)
		}
		return agent.Event{Type: in.Type, Payload: in.Payload}
	}
	events := []agent.Event{
		ev(agent.EventUser, agent.UserPayload{Text: "why"}),
		ev(agent.EventAssistant, agent.AssistantPayload{Turn: 1, Text: "Let me ", Final: false}),
		ev(agent.EventAssistant, agent.AssistantPayload{Turn: 1, Text: "check.", Final: true}),
		ev(agent.EventToolCall, agent.ToolCallPayload{CallID: "c1", Name: "get_run", Arguments: json.RawMessage(`{}`)}),
		ev(agent.EventToolResult, agent.ToolResultPayload{CallID: "c1", Name: "get_run", Content: "ok"}),
		ev(agent.EventAssistant, agent.AssistantPayload{Turn: 2, Text: "done", Final: true}),
		ev(agent.EventDone, agent.DonePayload{State: agent.StateCompleted}),
	}
	msgs, err := Rebuild(events)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 4 {
		t.Fatalf("got %d messages, want 4: %+v", len(msgs), msgs)
	}
	if msgs[1].Text != "Let me check." || len(msgs[1].ToolCalls) != 1 {
		t.Errorf("assistant turn 1 = %+v", msgs[1])
	}
	if msgs[2].Role != provider.RoleTool || msgs[2].ToolCallID != "c1" {
		t.Errorf("tool result = %+v", msgs[2])
	}
	if msgs[3].Text != "done" {
		t.Errorf("turn 2 = %+v", msgs[3])
	}
}

func TestCutResult(t *testing.T) {
	short := "abc"
	if CutResult(short) != short {
		t.Error("a short result changed")
	}
	long := strings.Repeat("é", MaxResultBytes)
	got := CutResult(long)
	if !strings.HasSuffix(got, "[truncated at 32768 bytes]") {
		t.Errorf("no truncation marker: %q", got[len(got)-40:])
	}
	if !json.Valid([]byte(`"` + strings.TrimSuffix(got, "\n[truncated at 32768 bytes]") + `"`)) {
		t.Error("the cut split a UTF-8 rune")
	}
}

func TestSystemText_NamesRepo(t *testing.T) {
	text := SystemText("", map[string]any{agent.CtxRepo: "https://git.example/r", agent.CtxRun: "r1"}, agent.DataMetadata)
	if !strings.Contains(text, "Context repo: https://git.example/r") {
		t.Errorf("repo missing: %q", text)
	}
	if !strings.Contains(text, "Data level: metadata") {
		t.Errorf("data level missing: %q", text)
	}
}

func TestSystemText_CarriesGuideBeforeContext(t *testing.T) {
	text := SystemText("", map[string]any{agent.CtxRun: "r1"}, agent.DataLogs)
	if !strings.HasPrefix(text, AssistantBase) {
		t.Fatalf("system text does not start with the base text: %.40q", text)
	}
	gi := strings.Index(text, guide.Text)
	if gi < 0 {
		t.Fatal("system text does not carry the operator guide")
	}
	for _, after := range []string{"Context run: r1", "Data level:"} {
		if ci := strings.Index(text, after); ci < 0 || ci < gi {
			t.Errorf("%q must follow the guide (guide at %d, %q at %d)", after, gi, after, ci)
		}
	}
}

func TestSystemText_EmptyBaseIsAssistant(t *testing.T) {
	text := SystemText("", map[string]any{}, agent.DataNone)
	if !strings.HasPrefix(text, AssistantBase+"\n") {
		t.Fatalf("empty base does not use the assistant base: %.60q", text)
	}
}

func TestSystemText_CustomBase(t *testing.T) {
	text := SystemText("X.", map[string]any{}, agent.DataNone)
	if !strings.HasPrefix(text, "X.\n") {
		t.Fatalf("custom base does not start the text: %.40q", text)
	}
	if strings.Contains(text, AssistantBase) {
		t.Error("custom base still carries the assistant base")
	}
	if !strings.Contains(text, guide.Text) {
		t.Error("custom base drops the operator guide")
	}
}

// keepProvider keeps the request of its last call.
type keepProvider struct {
	scriptProvider
	last provider.Request
}

func (p *keepProvider) Stream(ctx context.Context, k provider.Key, req provider.Request) (<-chan provider.Delta, error) {
	p.last = req
	return p.scriptProvider.Stream(ctx, k, req)
}

// keyProvider keeps the key of each call as the bytes of a header.
type keyProvider struct {
	scriptProvider
	keys []string
}

func (p *keyProvider) Stream(ctx context.Context, k provider.Key, req provider.Request) (<-chan provider.Delta, error) {
	h := http.Header{}
	k.SetHeader(h, "X", "")
	p.keys = append(p.keys, h.Get("X"))
	return p.scriptProvider.Stream(ctx, k, req)
}

// TestRun_KeyForEachCall proves that each provider call asks for its key, and that a
// refusal ends the session with the text of the refusal alone.
func TestRun_KeyForEachCall(t *testing.T) {
	for name, tt := range map[string]struct {
		err  error
		want string
	}{
		"a refusal":     {&provider.KeyRefusal{Provider: "p", Text: "The cause."}, "Varroa cannot read the key of the provider p. The cause."},
		"another error": {io.ErrUnexpectedEOF, "the provider key is not available"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			kp := &keyProvider{scriptProvider: scriptProvider{turns: [][]provider.Delta{toolTurn("c1", "get_run", `{"run":"r1"}`), textTurn("done")}}}
			f.cfg.Provider, f.cfg.Key = kp, provider.NewKey([]byte("unused"))
			calls := 0
			f.cfg.KeyFor = func(context.Context) (provider.Key, error) {
				calls++
				if calls == 2 {
					return provider.Key{}, tt.err
				}
				return provider.NewKey([]byte("stub-one")), nil
			}
			if err := Run(t.Context(), f.cfg, TriggerStart); err != nil {
				t.Fatal(err)
			}
			if s := f.session(t); s.State != agent.StateFailed || calls != 2 || !slices.Equal(kp.keys, []string{"stub-one"}) {
				t.Fatalf("state %s after %d reads and %d provider calls", s.State, calls, len(kp.keys))
			}
			evs, err := f.st.Events(t.Context(), f.id, 0, 1000)
			if err != nil {
				t.Fatal(err)
			}
			var got agent.ErrorPayload
			for _, e := range evs {
				if e.Type == agent.EventError {
					if err := json.Unmarshal(e.Payload, &got); err != nil {
						t.Fatal(err)
					}
				}
			}
			if got.Code != agent.CodeSessionKeyMissing || got.Message != tt.want {
				t.Errorf("error event %+v, want %q", got, tt.want)
			}
		})
	}
}

func TestRun_SystemBaseReachesProvider(t *testing.T) {
	f := newFixture(t, textTurn("done"))
	kp := &keepProvider{scriptProvider: scriptProvider{turns: [][]provider.Delta{textTurn("done")}}}
	f.cfg.Provider = kp
	f.cfg.SystemBase = "X."
	if err := Run(context.Background(), f.cfg, TriggerStart); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(kp.last.System, "X.\n") {
		t.Errorf("provider system = %.40q, want the set base first", kp.last.System)
	}
}

// linkedHost answers get_run with one linked task run.
type linkedHost struct{ stubHost }

func (*linkedHost) Call(context.Context, string, json.RawMessage) (agent.ToolResult, error) {
	return agent.ToolResult{Content: `{"agentTasks":[{"result":{"summary":"SECRET"},"state":"completed","task":"review"}]}`}, nil
}

// TestRun_FiltersTheLinkedResult proves that a session below the level logs neither
// stores the result of a linked task run nor sends it to the model.
func TestRun_FiltersTheLinkedResult(t *testing.T) {
	for level, want := range map[agent.DataSharing]string{
		agent.DataMetadata: `{"agentTasks":[{"state":"completed","task":"review"}]}`,
		agent.DataLogs:     `{"agentTasks":[{"result":{"summary":"SECRET"},"state":"completed","task":"review"}]}`,
	} {
		f := newFixture(t)
		kp := &keepProvider{scriptProvider: scriptProvider{turns: [][]provider.Delta{toolTurn("c1", "get_run", `{"run":"r1"}`), textTurn("done")}}}
		f.cfg.Provider, f.cfg.Host, f.cfg.Tenants = kp, &linkedHost{}, runTenants{tenant: "payments"}
		f.cfg.TenantLevels = func(context.Context) (map[string]agent.DataSharing, error) {
			return map[string]agent.DataSharing{"payments": level}, nil
		}
		if err := Run(t.Context(), f.cfg, TriggerStart); err != nil {
			t.Fatal(err)
		}
		if n := len(kp.last.Messages); n == 0 || kp.last.Messages[n-1].Text != want {
			t.Errorf("%s: messages of the model = %+v, want %s in the last one", level, kp.last.Messages, want)
		}
		evs, err := f.st.Events(t.Context(), f.id, 0, 1000)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(evs, func(e agent.Event) bool { return e.Type == agent.EventToolResult })
		if i < 0 {
			t.Fatalf("%s: no stored tool result", level)
		}
		var stored agent.ToolResultPayload
		if err := json.Unmarshal(evs[i].Payload, &stored); err != nil || stored.Content != want {
			t.Errorf("%s: stored result = %s, %v; want %s", level, stored.Content, err, want)
		}
	}
}

func TestAlwaysApprove(t *testing.T) {
	if AlwaysApprove(agent.ToolDef{}, nil) != WriteApprove {
		t.Error("AlwaysApprove must park every write")
	}
}

func equalTypes(a, b []agent.EventType) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// runTenants resolves every run to one tenant.
type runTenants struct{ tenant string }

func (r runTenants) RunTenant(context.Context, string) (string, error) { return r.tenant, nil }

func (runTenants) TenantTenant(_ context.Context, name string) (string, error) { return name, nil }

// TestRun_ReadsTenantLevelsOnEachReadCall pins that the loop reads the tenant
// levels for each read call. A level write publishes no bus message, so a
// level that changes between two calls must apply to the second call.
func TestRun_ReadsTenantLevelsOnEachReadCall(t *testing.T) {
	f := newFixture(t,
		toolTurn("c1", "get_run", `{"run":"r1"}`),
		toolTurn("c2", "get_run", `{"run":"r1"}`),
		textTurn("ok"),
	)
	f.cfg.Tenants = runTenants{tenant: "payments"}
	reads := 0
	f.cfg.TenantLevels = func(context.Context) (map[string]agent.DataSharing, error) {
		reads++
		if reads == 1 {
			return map[string]agent.DataSharing{}, nil
		}
		return map[string]agent.DataSharing{"payments": agent.DataNone}, nil
	}
	ctx := context.Background()
	if err := Run(ctx, f.cfg, TriggerStart); err != nil {
		t.Fatal(err)
	}
	if reads != 2 {
		t.Errorf("tenant level reads = %d, want 2", reads)
	}
	if len(f.host.calls) != 1 || f.host.calls[0] != "get_run" {
		t.Errorf("host calls = %v, want one get_run", f.host.calls)
	}
	evs, err := f.st.Events(ctx, f.id, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range evs {
		if e.Type != agent.EventToolResult {
			continue
		}
		var res agent.ToolResultPayload
		if err := json.Unmarshal(e.Payload, &res); err != nil {
			t.Fatal(err)
		}
		if res.CallID != "c2" {
			continue
		}
		found = true
		if !res.IsError || res.DataLevel != agent.DataNone {
			t.Errorf("c2 tool_result = %+v, want a refusal at level none", res)
		}
	}
	if !found {
		t.Fatal("no tool_result for call c2")
	}
}
