package mcp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

const (
	taskTenant    = "proposal-team"
	taskPrincipal = "agent:ns-a/proposal-team/tasks/review"
	taskIssueRepo = "https://git.example.org/task/repo"
)

// taskClaims is the principal of the task review.
var taskClaims = &auth.Claims{Subject: taskPrincipal, Groups: []string{"admins"}}

// outputSnapshot is the snapshot of a run that declares every output with a tool.
func outputSnapshot() snapshot.Snapshot {
	return snapshot.Snapshot{
		Task: snapshot.Task{Namespace: "ns-a", Name: "review", UID: "task-uid"}, Tenant: taskTenant, TenantUID: "tenant-uid",
		Cluster: "core", DataSharing: "metadata",
		Outputs: v1alpha1.AgentTaskOutputs{
			Notes: true, Webhook: true, Review: true,
			Issues: &v1alpha1.AgentTaskIssues{Repo: taskIssueRepo, Forge: "github", Labels: []string{"triage", "bot"}},
		},
	}
}

// reviewSnapshot is the snapshot of a run that a pull request event started.
func reviewSnapshot() snapshot.Snapshot {
	s := outputSnapshot()
	s.Trigger.Type = "forge"
	s.Forge = &snapshot.ForgeContext{Forge: "gitea", Repository: prRepo, Event: "pull_request.opened", Number: 7, HeadSHA: taskBaseCommit}
	return s
}

// taskRunHandler stores one running run with snap and serves the MCP endpoint to
// its session token. The task and the Tenant of the snapshot exist.
func taskRunHandler(t *testing.T, deps *api.Dependencies, snap snapshot.Snapshot) http.Handler {
	t.Helper()
	values, err := snap.Context()
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.Must(uuid.NewV7())
	mem := store.NewMemory(store.Options{})
	if _, _, err := mem.CreateSession(context.Background(), agent.Session{
		ID: id, Kind: agent.KindAgentTask, Principal: taskPrincipal, Tenant: taskTenant, Cluster: "core", Trigger: "manual",
		KeySource: agent.KeySourceTenant, DataSharing: agent.DataMetadata, State: agent.StateRunning, Context: values,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.DiscardHandler)
	}
	deps.Assistant = &api.AssistantRuntime{Store: mem, Cluster: "core"}
	deps.TaskRun = func(ctx context.Context, sid string) (agent.Session, snapshot.Snapshot, error) {
		run, err := uuid.Parse(sid)
		if err != nil {
			return agent.Session{}, snapshot.Snapshot{}, err
		}
		sess, err := mem.GetSession(ctx, run)
		if err != nil {
			return agent.Session{}, snapshot.Snapshot{}, err
		}
		got, err := snapshot.Read(sess)
		return sess, got, err
	}
	tenant := v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: taskTenant, UID: "tenant-uid"},
		Spec: v1alpha1.TenantSpec{Namespaces: []string{"ns-a"}, Pipelines: &v1alpha1.TenantPipelinesSpec{
			AgentNamespace: "ns-a",
			Notifications:  &v1alpha1.TenantNotificationsSpec{Webhook: &v1alpha1.TenantWebhookSpec{URL: "https://hooks.example.org/x"}},
		}},
	}
	task := v1alpha1.AgentTask{ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "review", UID: "task-uid"}}
	task.Spec.TenantRef.Name = taskTenant
	deps.AgentTaskSource = fakeTaskSource{in: taskaccept.Input{MaxPerTenant: 5, Tenants: []v1alpha1.Tenant{tenant}, Tasks: []v1alpha1.AgentTask{task}}}
	return asTask(NewServer(deps), taskClaims, id.String())
}

// taskFakes returns the fakes with an accepted TenantAgent in the Tenant of the
// task. Each of its outputs differs from the outputs of outputSnapshot.
func taskFakes() *tenantAgentFakes {
	f := newTenantAgentFakes()
	f.ta.Spec.TenantRef.Name = taskTenant
	f.ta.Spec.Outputs.Issues = &v1alpha1.TenantAgentIssueOutput{Repo: "https://git.example.org/agent/repo", Forge: "gitea", Labels: []string{"agent"}}
	return f
}

// outputCalls are valid arguments of the three output tools for the Tenant of the
// task.
var outputCalls = map[string]map[string]any{
	"post_note":    {"tenant": taskTenant, "job": taskTenant + "/build", "body": "the build failed"},
	"open_issue":   {"tenant": taskTenant, "title": "deploy failed", "body": "see the run"},
	"send_webhook": {"tenant": taskTenant, "body": map[string]any{"status": "canary-body"}},
}

func (f *tenantAgentFakes) writes() int {
	return len(f.notes) + len(f.issueReqs) + len(f.hooks) + len(f.reviewReqs)
}

// TestTaskNote_UsesTheSnapshot proves that a run writes its note although the
// Tenant agent of the same Tenant has no notes output.
func TestTaskNote_UsesTheSnapshot(t *testing.T) {
	f, sink := taskFakes(), &recordingSink{}
	f.ta.Spec.Outputs.Notes = false
	h := taskRunHandler(t, tenantAgentDeps(t, f, sink), outputSnapshot())
	text, failed := taskCall(t, h, "post_note", outputCalls["post_note"])
	if failed || len(f.notes) != 1 {
		t.Fatalf("post_note: %s; %d notes", text, len(f.notes))
	}
	if n := f.notes[0]; n.Principal != taskPrincipal || n.SessionID == "" || n.Tenant != taskTenant || n.Cluster != "core" {
		t.Errorf("note = %+v", n)
	}
	if len(sink.events) != 1 {
		t.Fatalf("events = %+v, want one", sink.events)
	}
	if e := sink.events[0]; e.Type != "agent_task.note_posted" || e.Tenant != taskTenant || e.ItemPath != taskTenant || e.Actor != taskPrincipal || e.Source != "tenant_agent" {
		t.Errorf("event = %+v", e)
	}
}

// TestTaskIssue_UsesTheSnapshot proves that a run opens its issue in its declared
// repository with its labels, and names no TenantAgent.
func TestTaskIssue_UsesTheSnapshot(t *testing.T) {
	f, sink := taskFakes(), &recordingSink{}
	h := taskRunHandler(t, tenantAgentDeps(t, f, sink), outputSnapshot())
	text, failed := taskCall(t, h, "open_issue", outputCalls["open_issue"])
	if failed || len(f.issueReqs) != 1 {
		t.Fatalf("open_issue: %s; %d requests", text, len(f.issueReqs))
	}
	r := f.issueReqs[0]
	if r.Source != forgeapi.SourceAgentTask || r.Repo != taskIssueRepo || r.Forge != "github" || strings.Join(r.Labels, ",") != "triage,bot" ||
		r.TenantAgent != (forgeapi.TenantAgentRef{}) || r.Tenant != taskTenant || r.Actor != taskPrincipal {
		t.Errorf("request = %+v", r)
	}
	if len(sink.events) != 1 || sink.events[0].Type != "agent_task.issue_opened" || sink.events[0].Tenant != taskTenant || sink.events[0].ItemPath != taskTenant {
		t.Errorf("events = %+v", sink.events)
	}
	args := map[string]any{"tenant": taskTenant, "title": "x", "labels": []any{"agent"}}
	if text, failed := taskCall(t, h, "open_issue", args); !failed || len(f.issueReqs) != 1 {
		t.Errorf("a label of the Tenant agent passed: %s", text)
	}
}

// TestTaskWebhook_UsesTheSnapshot proves that a run sends its own event although
// the Tenant agent of the same Tenant has no webhook output.
func TestTaskWebhook_UsesTheSnapshot(t *testing.T) {
	f, sink := taskFakes(), &recordingSink{}
	f.ta.Spec.Outputs.Webhook = false
	h := taskRunHandler(t, tenantAgentDeps(t, f, sink), outputSnapshot())
	text, failed := taskCall(t, h, "send_webhook", outputCalls["send_webhook"])
	if failed || len(f.hooks) != 1 {
		t.Fatalf("send_webhook: %s; %d requests", text, len(f.hooks))
	}
	if r := f.hooks[0]; r.Event != recordstore.WebhookEventAgentTask || r.Tenant != taskTenant || r.Cluster != "core" || r.SessionID == "" ||
		r.RunID != "" || r.CallID == "" || r.Principal != taskPrincipal {
		t.Errorf("request = %+v", r)
	}
	if len(sink.events) != 1 || sink.events[0].Type != "agent_task.webhook_sent" || strings.Contains(fmt.Sprint(sink.events), "canary-body") {
		t.Errorf("events = %+v", sink.events)
	}
}

// TestTaskOutputs_Refused proves that no output of a run falls through to the
// TenantAgent of the same Tenant, which allows each of the three outputs.
func TestTaskOutputs_Refused(t *testing.T) {
	for name, edit := range map[string]func(*snapshot.Snapshot){
		"no output":             func(s *snapshot.Snapshot) { s.Outputs = v1alpha1.AgentTaskOutputs{} },
		"another task object":   func(s *snapshot.Snapshot) { s.Task.UID = "older-uid" },
		"another Tenant object": func(s *snapshot.Snapshot) { s.TenantUID = "older-uid" },
		"a probe":               func(s *snapshot.Snapshot) { s.Probe = true },
	} {
		f, sink := taskFakes(), &recordingSink{}
		snap := outputSnapshot()
		edit(&snap)
		h := taskRunHandler(t, tenantAgentDeps(t, f, sink), snap)
		for tool, args := range outputCalls {
			if text, failed := taskCall(t, h, tool, args); !failed {
				t.Errorf("%s: %s = %s", name, tool, text)
			}
		}
		if f.writes() != 0 || len(sink.events) != 0 {
			t.Errorf("%s: %d writes and %d events", name, f.writes(), len(sink.events))
		}
	}
	// The TenantAgent of the Tenant obj also has each output.
	f := newTenantAgentFakes()
	h := taskRunHandler(t, tenantAgentDeps(t, f, &recordingSink{}), outputSnapshot())
	for tool, args := range map[string]map[string]any{
		"post_note":    {"tenant": "obj", "job": "build", "body": "x"},
		"open_issue":   {"tenant": "obj", "title": "x"},
		"send_webhook": {"tenant": "obj", "body": map[string]any{"x": 1}},
	} {
		if text, failed := taskCall(t, h, tool, args); !failed || !strings.Contains(text, "its own tenant only") {
			t.Errorf("another tenant: %s = %s", tool, text)
		}
	}
	if f.writes() != 0 {
		t.Errorf("another tenant: %d writes", f.writes())
	}
}

// TestTenantAgentOutputsUnchanged proves that the calls of a Tenant agent keep
// their event types and their request, with agent tasks off and on.
func TestTenantAgentOutputsUnchanged(t *testing.T) {
	for _, on := range []bool{false, true} {
		f, sink := newTenantAgentFakes(), &recordingSink{}
		deps := tenantAgentDeps(t, f, sink)
		deps.AgentTasks = on
		for _, call := range []struct {
			tool string
			args map[string]any
		}{
			{"post_note", map[string]any{"tenant": "obj", "job": "build", "body": "x"}},
			{"open_issue", map[string]any{"tenant": "obj", "title": "x"}},
			{"send_webhook", map[string]any{"tenant": "obj", "body": map[string]any{"x": 1}}},
		} {
			if text, failed := callTenantTool(t, deps, agentClaims(), call.tool, call.args); failed {
				t.Fatalf("%s: %s", call.tool, text)
			}
		}
		if r := f.issueReqs[0]; r.Source != "" || r.Repo != "" || r.TenantAgent.Name != "triage" {
			t.Errorf("issue request = %+v", r)
		}
		if r := f.hooks[0]; r.Event != recordstore.WebhookEventTenantAgent || r.RunID != "" {
			t.Errorf("webhook request = %+v", r)
		}
		for i, want := range []string{"tenant_agent.note_posted", "tenant_agent.issue_opened", "tenant_agent.webhook_sent"} {
			if sink.events[i].Type != want {
				t.Errorf("event %d = %s, want %s", i, sink.events[i].Type, want)
			}
		}
	}
}

func reviewArgs() map[string]any {
	return map[string]any{"body": "canary-review", "comments": []any{
		map[string]any{"path": "main.go", "line": 3, "body": "first"},
		map[string]any{"path": "main.go", "line": 9, "body": "second"},
	}}
}

// TestPostReview_PostsOneReview covers the two scenarios of a review on the pull
// request of the trigger and of a second call.
func TestPostReview_PostsOneReview(t *testing.T) {
	f, sink := taskFakes(), &recordingSink{}
	h := taskRunHandler(t, tenantAgentDeps(t, f, sink), reviewSnapshot())
	text, failed := taskCall(t, h, "post_review", reviewArgs())
	if failed || len(f.reviewReqs) != 1 || !strings.Contains(text, "pulls/7#review") {
		t.Fatalf("post_review: %s; %d requests", text, len(f.reviewReqs))
	}
	r := f.reviewReqs[0]
	if r.Tenant != taskTenant || r.Repo != prRepo || r.Number != 7 || r.Commit != taskBaseCommit || r.Body != "canary-review" ||
		len(r.Comments) != 2 || r.Comments[1] != (forgeapi.ReviewComment{Path: "main.go", Line: 9, Body: "second"}) ||
		r.Footer != "Posted by the Varroa task review, run "+r.SessionID+"." {
		t.Errorf("request = %+v", r)
	}
	if len(sink.events) != 1 || sink.events[0].Type != "agent_task.review_posted" || sink.events[0].Tenant != taskTenant || sink.events[0].ItemPath != taskTenant ||
		strings.Contains(fmt.Sprint(sink.events), "canary-review") {
		t.Errorf("events = %+v", sink.events)
	}
	if text, failed := taskCall(t, h, "post_review", reviewArgs()); !failed || !strings.Contains(text, "this run already posted its review") || len(f.reviewReqs) != 1 {
		t.Errorf("second call: %s", text)
	}
}

// TestPostReview_ArgumentsCannotSelectAnotherPullRequest checks that an unknown
// argument is refused by its name.
func TestPostReview_ArgumentsCannotSelectAnotherPullRequest(t *testing.T) {
	f := taskFakes()
	h := taskRunHandler(t, tenantAgentDeps(t, f, &recordingSink{}), reviewSnapshot())
	args := reviewArgs()
	args["repository"] = "https://git.example.org/other/repo"
	if text, failed := taskCall(t, h, "post_review", args); !failed || !strings.Contains(text, "repository") || len(f.reviewReqs) != 0 {
		t.Errorf("post_review = %s, %d requests", text, len(f.reviewReqs))
	}
}

func TestPostReview_Refusals(t *testing.T) {
	long := strings.Repeat("x", forgeapi.MaxReviewCommentBody+1)
	comment := func(path string, line int, body string) map[string]any {
		return map[string]any{"comments": []any{map[string]any{"path": path, "line": line, "body": body}}}
	}
	many := make([]any, forgeapi.MaxReviewComments+1)
	for i := range many {
		many[i] = map[string]any{"path": "a", "line": 1, "body": "x"}
	}
	for name, tc := range map[string]struct {
		edit func(*snapshot.Snapshot)
		args map[string]any
		want string
	}{
		"a cron run":        {edit: func(s *snapshot.Snapshot) { s.Trigger.Type, s.Forge = "cron", nil }, want: "no pull request"},
		"a push run":        {edit: func(s *snapshot.Snapshot) { s.Forge.Number = 0 }, want: "no pull request"},
		"no review output":  {edit: func(s *snapshot.Snapshot) { s.Outputs.Review = false }, want: taskToolRefused},
		"no text":           {args: map[string]any{}, want: "needs a body or a comment"},
		"a long body":       {args: map[string]any{"body": strings.Repeat("x", forgeapi.MaxReviewBody+1)}, want: "at most 16384 bytes"},
		"a long comment":    {args: comment("a", 1, long), want: "comment 1"},
		"line zero":         {args: comment("a", 0, "x"), want: "comment 1"},
		"a path above root": {args: comment("../a", 1, "x"), want: "comment 1"},
		"many comments":     {args: map[string]any{"comments": many}, want: "at most 30"},
	} {
		f := taskFakes()
		snap := reviewSnapshot()
		if tc.edit != nil {
			tc.edit(&snap)
		}
		if tc.args == nil {
			tc.args = reviewArgs()
		}
		h := taskRunHandler(t, tenantAgentDeps(t, f, &recordingSink{}), snap)
		if text, failed := taskCall(t, h, "post_review", tc.args); !failed || !strings.Contains(text, tc.want) || len(f.reviewReqs) != 0 {
			t.Errorf("%s: %s, %d requests", name, text, len(f.reviewReqs))
		}
	}
	// A person is no run.
	f := taskFakes()
	if text, failed := callTenantTool(t, tenantAgentDeps(t, f, &recordingSink{}), guardClaims, "post_review", reviewArgs()); !failed || len(f.reviewReqs) != 0 {
		t.Errorf("a person: %s", text)
	}
}

// TestPostReview_MarkAfterAFailedCall checks that a run can try again only when
// no review can exist.
func TestPostReview_MarkAfterAFailedCall(t *testing.T) {
	refused := forgeapi.ReviewReply{Status: forgeapi.Status{Code: forgeapi.CodeForgeWriteDenied, Error: "credential \"a\" is forbidden"}}
	for name, tc := range map[string]struct {
		reply forgeapi.ReviewReply
		err   error
		again bool
	}{
		"a refusal of the forge": {reply: refused, again: true},
		"no operator":            {err: fmt.Errorf("forge review request: %w", nats.ErrNoResponders), again: true},
		"a refused 422":          {reply: forgeapi.ReviewReply{Status: forgeapi.Status{Code: forgeapi.CodeInvalidRequest}}, again: true},
		"not sent":               {reply: forgeapi.ReviewReply{Status: forgeapi.Status{Code: forgeapi.CodeForgeUnreachable}}, again: true},
		"a lost forge answer":    {reply: forgeapi.ReviewReply{Status: forgeapi.Status{Code: forgeapi.CodeOutcomeUnknown}}},
		"a timeout":              {err: fmt.Errorf("forge review request: %w", nats.ErrTimeout)},
		"a lost connection":      {err: errors.New("connection closed")},
	} {
		f, sink := taskFakes(), &recordingSink{}
		h := taskRunHandler(t, tenantAgentDeps(t, f, sink), reviewSnapshot())
		good := f.review
		f.review, f.reviewErr = tc.reply, tc.err
		if text, failed := taskCall(t, h, "post_review", reviewArgs()); !failed || len(sink.events) != 0 {
			t.Fatalf("%s: %s, events %+v", name, text, sink.events)
		}
		f.review, f.reviewErr = good, nil
		text, failed := taskCall(t, h, "post_review", reviewArgs())
		if failed == tc.again {
			t.Errorf("%s: second call = %s, want a second try %v", name, text, tc.again)
		}
	}
}

// TestTaskOutputLimit checks the limit of one run for each counted output. A call
// that created nothing for sure gives its slot back.
func TestTaskOutputLimit(t *testing.T) {
	unknown := forgeapi.Status{Code: forgeapi.CodeOutcomeUnknown, Error: "no answer"}
	for name, tc := range map[string]struct {
		tool  string
		limit int
		fail  func(f *tenantAgentFakes)
		// used is true when the failed call keeps its slot.
		used bool
	}{
		"issues": {tool: "open_issue", limit: 10},
		"a refused issue": {tool: "open_issue", limit: 10, fail: func(f *tenantAgentFakes) {
			f.issueReply = forgeapi.IssueReply{Status: forgeapi.Status{Code: forgeapi.CodeForgeWriteDenied}}
		}},
		"an issue with no operator":  {tool: "open_issue", limit: 10, fail: func(f *tenantAgentFakes) { f.issueErr = nats.ErrNoResponders }},
		"an issue with a timeout":    {tool: "open_issue", limit: 10, used: true, fail: func(f *tenantAgentFakes) { f.issueErr = nats.ErrTimeout }},
		"an issue with a lost reply": {tool: "open_issue", limit: 10, used: true, fail: func(f *tenantAgentFakes) { f.issueReply = forgeapi.IssueReply{Status: unknown} }},
		"webhooks":                   {tool: "send_webhook", limit: 50},
		"a refused webhook": {tool: "send_webhook", limit: 50, fail: func(f *tenantAgentFakes) {
			f.hookReply = recordstore.TenantAgentWebhookResponse{Error: recordstore.TenantAgentWebhookErrNoPlacement}
		}},
		"a webhook with a store fault": {tool: "send_webhook", limit: 50, used: true, fail: func(f *tenantAgentFakes) {
			f.hookReply = recordstore.TenantAgentWebhookResponse{Error: recordstore.TenantAgentWebhookErrInternal}
		}},
	} {
		f := taskFakes()
		h := taskRunHandler(t, tenantAgentDeps(t, f, &recordingSink{}), outputSnapshot())
		want := tc.limit
		if tc.fail != nil {
			issue, hook := f.issueReply, f.hookReply
			tc.fail(f)
			if text, failed := taskCall(t, h, tc.tool, outputCalls[tc.tool]); !failed {
				t.Fatalf("%s: %s", name, text)
			}
			f.issueReply, f.issueErr, f.hookReply = issue, nil, hook
			f.issueReqs, f.hooks = nil, nil
			if tc.used {
				want--
			}
		}
		for i := range want {
			if text, failed := taskCall(t, h, tc.tool, outputCalls[tc.tool]); failed {
				t.Fatalf("%s: call %d = %s", name, i+1, text)
			}
		}
		text, failed := taskCall(t, h, tc.tool, outputCalls[tc.tool])
		if !failed || !strings.Contains(text, "output_limit") || f.writes() != want {
			t.Errorf("%s: the call above the limit = %s; %d requests, want %d", name, text, f.writes(), want)
		}
	}
}

// TestTaskOutputLimit_CallsAtOneTime checks that calls at one time cannot share
// the last slot.
func TestTaskOutputLimit_CallsAtOneTime(t *testing.T) {
	f := taskFakes()
	h := taskRunHandler(t, tenantAgentDeps(t, f, &recordingSink{}), outputSnapshot())
	for range 9 {
		if text, failed := taskCall(t, h, "open_issue", outputCalls["open_issue"]); failed {
			t.Fatal(text)
		}
	}
	var passed atomic.Int32
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, failed := taskCall(t, h, "open_issue", outputCalls["open_issue"]); !failed {
				passed.Add(1)
			}
		})
	}
	wg.Wait()
	if passed.Load() != 1 || len(f.issueReqs) != 10 {
		t.Errorf("%d calls took the last slot, %d requests; want 1 and 10", passed.Load(), len(f.issueReqs))
	}
}

// TestTenantAgentHasNoOutputLimit checks that the limit of a run does not apply
// to a Tenant agent.
func TestTenantAgentHasNoOutputLimit(t *testing.T) {
	f := newTenantAgentFakes()
	deps := tenantAgentDeps(t, f, &recordingSink{})
	for i := range 12 {
		if text, failed := callTenantTool(t, deps, agentClaims(), "open_issue", map[string]any{"tenant": "obj", "title": "x"}); failed {
			t.Fatalf("call %d: %s", i+1, text)
		}
	}
}
