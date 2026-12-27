package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

const (
	forgeTestRepo = "https://git.example.com/acme/app"
	zeroCommit    = "0000000000000000000000000000000000000000"
)

var allForgeEvents = []string{
	startreq.EventPullRequestOpened, startreq.EventPullRequestSynchronize, startreq.EventPullRequestReopened,
	startreq.EventIssueCommentCreated, startreq.EventPush,
}

func forgeTask(name string, age int, repository string, events ...string) v1alpha1.AgentTask {
	task := agentTaskObject("ns1", name, "payments", age)
	task.Spec.Triggers = append(task.Spec.Triggers, v1alpha1.AgentTaskTrigger{Type: "forge", Events: events, Repository: repository})
	return task
}

// newForgeDoor returns a tenant door whose cache holds tasks. The queue flow
// publishes on a live bus.
func newForgeDoor(t *testing.T, tasks ...v1alpha1.AgentTask) *taskDoor {
	t.Helper()
	d := newTaskDoor(t)
	d.source.in.Tasks = tasks
	d.srv.deps.BusConn = tenantQueueTestBus(t)
	d.srv.deps.CoreCluster = "core"
	return d
}

// deliver sends one signed GitHub delivery, and wants the answer of the queue
// flow and the starts of the named tasks.
func (d *taskDoor) deliver(t *testing.T, event, delivery string, body []byte, want ...string) {
	t.Helper()
	d.sent = nil
	req := httptest.NewRequest(http.MethodPost, "/hibernation/tok/tenants/payments/queue/github-webhook/", strings.NewReader(string(body)))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", delivery)
	req.Header.Set("X-Hub-Signature-256", githubSignature("secret", body))
	rec := httptest.NewRecorder()
	d.srv.HandleHibernationDispatch(rec, req)
	if rec.Code != http.StatusAccepted || rec.Body.String() != `{"status":"accepted"}` {
		t.Errorf("%s: the door answered %d %s", event, rec.Code, rec.Body)
	}
	got := make([]string, 0, len(d.sent))
	for _, r := range d.sent {
		got = append(got, r.Name)
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("%s: starts = %v, want %v", event, got, want)
	}
}

func repoJSON(name string) map[string]any {
	return map[string]any{"full_name": name, "html_url": "https://git.example.com/" + name}
}

func pullBody(t *testing.T, action, headRepo, headRef string) []byte {
	t.Helper()
	head := map[string]any{"ref": headRef, "sha": "head1"}
	if headRepo != "" {
		head["repo"] = repoJSON(headRepo)
	}
	return rerunJSON(t, map[string]any{
		"action": action, "number": 7, "repository": repoJSON("acme/app"), "sender": map[string]any{"login": "ada"},
		"pull_request": map[string]any{"title": "canary-title", "head": head, "base": map[string]any{"ref": "main", "sha": "base1", "repo": repoJSON("acme/app")}},
	})
}

func commentBody(t *testing.T, action, text string, onPull bool) []byte {
	t.Helper()
	issue := map[string]any{"number": 7}
	if onPull {
		issue["pull_request"] = map[string]any{"html_url": forgeTestRepo + "/pull/7"}
	}
	return rerunJSON(t, map[string]any{
		"action": action, "issue": issue, "repository": repoJSON("acme/app"), "sender": map[string]any{"login": "sender"},
		"comment": map[string]any{"body": text, "user": map[string]any{"login": "author"}},
	})
}

func pushBody(t *testing.T, ref, after string) []byte {
	t.Helper()
	return rerunJSON(t, map[string]any{"ref": ref, "before": "before1", "after": after, "deleted": after == zeroCommit,
		"repository": repoJSON("acme/app"), "sender": map[string]any{"login": "ada"}})
}

// TestForgeTriggerStartsTheReviewer covers the scenarios "A pull request starts
// the reviewer task", "A redelivery starts no second run", and "A forge delivery
// reaches the task door and still buffers". The queue answer proves the buffer.
func TestForgeTriggerStartsTheReviewer(t *testing.T) {
	d := newForgeDoor(t, forgeTask("review", 0, "https://git.example.com/Acme/App.git", startreq.EventPullRequestOpened))
	body := pullBody(t, "opened", "acme/app", "topic")
	d.deliver(t, "pull_request", "d-1", body, "review")
	r := d.sent[0]
	if r.TriggerKey != startreq.ForgeKey("uid-ns1-review", "d-1") || r.TriggerType != "forge" || r.TriggerIndex != 1 || r.TenantUID != "tenant-uid" || r.Tenant != "payments" {
		t.Errorf("request = %+v", r)
	}
	in, err := startreq.ReadForgeInputs(r.Inputs)
	want := startreq.ForgeInputs{Forge: "github", Repository: forgeTestRepo, Event: "pull_request.opened", Number: 7, HeadSHA: "head1", HeadRef: "topic",
		BaseSHA: "base1", BaseRef: "main", Sender: "ada", Delivery: "d-1"}
	if err != nil || in != want {
		t.Errorf("inputs = %+v, %v; want %+v", in, err, want)
	}
	// The start check drops the second request, because its key is the same.
	d.deliver(t, "pull_request", "d-1", body, "review")
	if d.sent[0].TriggerKey != r.TriggerKey {
		t.Errorf("the key of a redelivery = %s, want %s", d.sent[0].TriggerKey, r.TriggerKey)
	}
	for _, other := range []string{"synchronize", "closed", "edited"} {
		d.deliver(t, "pull_request", "d-2", pullBody(t, other, "acme/app", "topic"))
	}
}

// TestForgeTriggerMatchesTheDoorOnly checks the Tenant, the repository, the
// state of the task, and the Tenant object.
func TestForgeTriggerMatchesTheDoorOnly(t *testing.T) {
	other := forgeTask("other-tenant", 0, forgeTestRepo, allForgeEvents...)
	other.Spec.TenantRef.Name = "pending"
	off := forgeTask("disabled", 1, forgeTestRepo, allForgeEvents...)
	off.Spec.Enabled = new(bool)
	d := newForgeDoor(t, other, off,
		forgeTask("other-repo", 2, "https://git.example.com/acme/other", allForgeEvents...),
		forgeTask("other-host", 3, "https://example.com/acme/app", allForgeEvents...),
		forgeTask("first", 4, forgeTestRepo, allForgeEvents...), forgeTask("second", 5, forgeTestRepo, allForgeEvents...))
	body := pullBody(t, "opened", "acme/app", "topic")
	d.deliver(t, "pull_request", "d-1", body, "first", "second")
	d.source.in.Tenants[0].UID = "older-uid"
	d.deliver(t, "pull_request", "d-1", body)
	d.source.in.Tenants[0].UID = "tenant-uid"
	d.source.unsynced = true
	d.deliver(t, "pull_request", "d-1", body)
}

// TestForgeTriggerComment covers the scenarios of a comment on a pull request.
func TestForgeTriggerComment(t *testing.T) {
	d := newForgeDoor(t, forgeTask("review", 0, forgeTestRepo, allForgeEvents...), forgeTask("fix", 1, forgeTestRepo, allForgeEvents...))
	d.deliver(t, "issue_comment", "d-1", commentBody(t, "created", "/varroa review\r\nthe rest", true), "review")
	in, err := startreq.ReadForgeInputs(d.sent[0].Inputs)
	if err != nil || in.Sender != "author" || in.Number != 7 || in.HeadSHA != "" || in.Prompt != "the rest" {
		t.Errorf("inputs = %+v, %v", in, err)
	}
	for _, text := range []string{"/varroa", "/varroa none", "/varroa review now", "text\n/varroa review", " /varroa review", "/varroareview", "thanks"} {
		d.deliver(t, "issue_comment", "d-2", commentBody(t, "created", text, true))
	}
	d.deliver(t, "issue_comment", "d-3", commentBody(t, "created", "/varroa review", false))
	d.deliver(t, "issue_comment", "d-4", commentBody(t, "edited", "/varroa review", true))
	d.deliver(t, "issue_comment", "d-5", commentBody(t, "created", "/varroa review\n"+strings.Repeat("x", 9000), true), "review")
	if in, _ := startreq.ReadForgeInputs(d.sent[0].Inputs); len(in.Prompt) != 4096 {
		t.Errorf("the prompt has %d bytes, want 4096", len(in.Prompt))
	}

	// With the feature off, a comment with a command starts nothing.
	off := newForgeDoor(t, forgeTask("review", 0, forgeTestRepo, allForgeEvents...))
	off.srv.deps.AgentTasks = false
	off.deliver(t, "issue_comment", "d-6", commentBody(t, "created", "/varroa review", true))
	if len(off.sent) != 0 {
		t.Errorf("the feature off sent %d requests", len(off.sent))
	}
}

// TestCommand covers the first line of a comment. A line of two words, the command
// and the task, or of three words with the word update, starts a task. The prompt is the
// text below the first line.
func TestCommand(t *testing.T) {
	for _, c := range []struct {
		name, comment, task, cause, prompt string
	}{
		{"the command alone", "/varroa fix-tests", "fix-tests", "", ""},
		{"a carriage return", "/varroa fix-tests\r", "fix-tests", "", ""},
		{"two lines below it", "/varroa fix-tests\nfirst\nsecond", "fix-tests", "", "first\nsecond"},
		{"four words", "/varroa fix-tests rebase", "", "", ""},
		{"a space first", " /varroa fix", "", "", ""},
		{"no space after the command", "/varroafix", "", "", ""},
		{"no command", "thanks", "", "", ""},
		{"an update line", "/varroa fix-tests update", "fix-tests", "update", ""},
		{"update as a task name", "/varroa update", "update", "", ""},
		{"update as a task and a word", "/varroa update update", "update", "update", ""},
		{"a third word in capitals", "/varroa fix-tests UPDATE", "", "", ""},
		{"text below an update line", "/varroa fix-tests update\nmore", "fix-tests", "update", "more"},
	} {
		t.Run(c.name, func(t *testing.T) {
			task, cause, prompt := command(c.comment)
			if task != c.task || cause != c.cause || prompt != c.prompt {
				t.Errorf("command = %q, %q, %q; want %q, %q, %q", task, cause, prompt, c.task, c.cause, c.prompt)
			}
		})
	}
}

// TestForgeTriggerUpdate checks that a comment with the word update sends a request with the
// cause update. With the feature off, the door accepts the delivery and sends nothing.
func TestForgeTriggerUpdate(t *testing.T) {
	d := newForgeDoor(t, forgeTask("review", 0, forgeTestRepo, allForgeEvents...))
	d.deliver(t, "issue_comment", "d-1", commentBody(t, "created", "/varroa review update", true), "review")
	if r := d.sent[0]; r.Cause != agent.CauseUpdate || r.TriggerType != "forge" {
		t.Errorf("request = cause %q, trigger %q; want update and forge", r.Cause, r.TriggerType)
	}

	off := newForgeDoor(t, forgeTask("review", 0, forgeTestRepo, allForgeEvents...))
	off.srv.deps.AgentTasks = false
	off.deliver(t, "issue_comment", "d-2", commentBody(t, "created", "/varroa review update", true))
	if len(off.sent) != 0 {
		t.Errorf("the feature off sent %d requests", len(off.sent))
	}
}

// TestForgeTriggerLoopGuard covers the scenario "A task does not start itself"
// and the rule of a varroa/ pull request.
func TestForgeTriggerLoopGuard(t *testing.T) {
	writer := forgeTask("fix", 1, forgeTestRepo, allForgeEvents...)
	writer.Spec.Workspace = &v1alpha1.AgentTaskWorkspace{Repository: forgeTestRepo}
	writer.Spec.Outputs.PullRequest = &v1alpha1.AgentTaskPullRequest{}
	d := newForgeDoor(t, forgeTask("review", 0, forgeTestRepo, allForgeEvents...), writer)
	d.deliver(t, "push", "d-1", pushBody(t, "refs/heads/main", "after1"), "review", "fix")
	in, err := startreq.ReadForgeInputs(d.sent[0].Inputs)
	if err != nil || in.HeadSHA != "after1" || in.HeadRef != "refs/heads/main" || in.BaseSHA != "before1" || in.Number != 0 {
		t.Errorf("inputs = %+v, %v", in, err)
	}
	d.deliver(t, "push", "d-2", pushBody(t, "refs/heads/varroa/fix/4d2a6c8e0f17", "after1"))
	d.deliver(t, "push", "d-3", pushBody(t, "refs/heads/topic", zeroCommit))
	d.deliver(t, "pull_request", "d-4", pullBody(t, "opened", "acme/app", "varroa/fix/4d2a6c8e0f17"), "review")
}

// TestForgeTriggerFork checks the fork flag that the start check reads.
func TestForgeTriggerFork(t *testing.T) {
	d := newForgeDoor(t, forgeTask("review", 0, forgeTestRepo, allForgeEvents...))
	for _, tc := range []struct {
		name, repo, ref string
		fork            bool
	}{
		{"a branch", "Acme/App", "topic", false},
		{"a fork", "mallory/app", "topic", true},
		{"a deleted fork", "", "topic", true},
		{"no head branch", "acme/app", "refs/pull/7/head", true},
	} {
		d.deliver(t, "pull_request", "d-1", pullBody(t, "opened", tc.repo, tc.ref), "review")
		if in, err := startreq.ReadForgeInputs(d.sent[0].Inputs); err != nil || in.Fork != tc.fork {
			t.Errorf("%s: fork = %v, %v; want %v", tc.name, in.Fork, err, tc.fork)
		}
	}
}

// TestForgeTriggerKeepsTheQueueAnswer covers the scenarios "A failed start request
// does not change the queue answer" and "the feature is off".
func TestForgeTriggerKeepsTheQueueAnswer(t *testing.T) {
	d := newForgeDoor(t, forgeTask("review", 0, forgeTestRepo, allForgeEvents...))
	var log strings.Builder
	d.srv.deps.Logger = slog.New(slog.NewTextHandler(&log, nil))
	d.fail = errors.New("no stream")
	body := pullBody(t, "opened", "acme/app", "topic")
	d.deliver(t, "pull_request", "d-1", body)
	if log.Len() == 0 || strings.Contains(log.String(), "canary-title") {
		t.Errorf("log = %q, want the fault and no content", log.String())
	}
	d.fail = nil
	d.srv.deps.AgentTasks = false
	d.deliver(t, "pull_request", "d-1", body)
	// The re-run handling still gets its event after the task step.
	d.srv.deps.AgentTasks = true
	d.deliver(t, "check_run", "d-2", []byte(`{"action":"rerequested"}`))
}

// TestForgeTriggerNeedsTheSignature checks that a delivery without a valid
// signature of this Tenant starts nothing.
func TestForgeTriggerNeedsTheSignature(t *testing.T) {
	d := newForgeDoor(t, forgeTask("review", 0, forgeTestRepo, allForgeEvents...))
	for event, body := range map[string][]byte{
		"pull_request":        pullBody(t, "opened", "acme/app", "topic"),
		"issue_comment":       commentBody(t, "created", "/varroa review", true),
		"push":                pushBody(t, "refs/heads/main", "after1"),
		"pull_request_review": reviewBody(t, "submitted", "changes_requested", "text"),
	} {
		for name, signature := range map[string]string{
			"no signature":                     "",
			"a wrong signature":                "sha256=" + strings.Repeat("0", 64),
			"a signature of another body":      githubSignature("secret", []byte("{}")),
			"the signature of another Tenant":  githubSignature("other-tenant", body),
			"a signature with an empty secret": githubSignature("", body),
		} {
			req := httptest.NewRequest(http.MethodPost, "/hibernation/tok/tenants/payments/queue/github-webhook/", strings.NewReader(string(body)))
			req.Header.Set("X-GitHub-Event", event)
			req.Header.Set("X-GitHub-Delivery", "d-1")
			if signature != "" {
				req.Header.Set("X-Hub-Signature-256", signature)
			}
			rec := httptest.NewRecorder()
			d.srv.HandleHibernationDispatch(rec, req)
			if rec.Code != http.StatusBadRequest || len(d.sent) != 0 {
				t.Errorf("%s, %s: status %d, %d starts; want 400 and none", event, name, rec.Code, len(d.sent))
			}
		}
		var want []string
		if event != "pull_request_review" {
			want = []string{"review"}
		}
		d.deliver(t, event, "d-1", body, want...)
		d.sent = nil
	}
}

// TestForgeEvent checks the header and the action names of each forge.
func TestForgeEvent(t *testing.T) {
	header := func(kv ...string) http.Header {
		h := http.Header{}
		for i := 0; i < len(kv); i += 2 {
			h.Set(kv[i], kv[i+1])
		}
		return h
	}
	gitea := func(event string) http.Header { return header("X-Gitea-Event", event, "X-GitHub-Event", event) }
	var plain map[string]any
	if err := json.Unmarshal(commentBody(t, "created", "/varroa review", false), &plain); err != nil {
		t.Fatal(err)
	}
	plain["is_pull"] = true
	giteaComment := rerunJSON(t, plain)
	for name, tc := range map[string]struct {
		forge string
		h     http.Header
		body  []byte
		want  string
	}{
		"GitHub opened":        {"github", header("X-GitHub-Event", "pull_request"), pullBody(t, "opened", "acme/app", "a"), "pull_request.opened"},
		"GitHub synchronize":   {"github", header("X-GitHub-Event", "pull_request"), pullBody(t, "synchronize", "acme/app", "a"), "pull_request.synchronize"},
		"Gitea synchronized":   {"gitea", gitea("pull_request"), pullBody(t, "synchronized", "acme/app", "a"), "pull_request.synchronize"},
		"Forgejo reopened":     {"gitea", header("X-Forgejo-Event", "pull_request"), pullBody(t, "reopened", "acme/app", "a"), "pull_request.reopened"},
		"Gitea comment":        {"gitea", gitea("issue_comment"), giteaComment, "issue_comment.created"},
		"Gitea push":           {"gitea", gitea("push"), pushBody(t, "refs/heads/main", "a1"), "push"},
		"Gitea review comment": {"gitea", gitea("pull_request_comment"), giteaComment, ""},
		"a check run":          {"github", header("X-GitHub-Event", "check_run"), []byte(`{"action":"rerequested"}`), ""},
		"a form body":          {"github", header("X-GitHub-Event", "push"), []byte("payload=%7B%7D"), ""},
		"no repository":        {"github", header("X-GitHub-Event", "push"), []byte(`{"ref":"refs/heads/main","after":"a1"}`), ""},
	} {
		e, ok := forgeEvent(tc.forge, tc.h, tc.body)
		if e.Event != tc.want || ok != (tc.want != "") {
			t.Errorf("%s = %q %v, want %q", name, e.Event, ok, tc.want)
		}
	}
}

// TestForgeTriggerNotAccepted checks that a task without acceptance starts
// nothing.
func TestForgeTriggerNotAccepted(t *testing.T) {
	d := newForgeDoor(t, forgeTask("review", 0, forgeTestRepo, allForgeEvents...))
	e, ok := forgeEvent("github", http.Header{"X-Github-Event": {"pull_request"}}, pullBody(t, "opened", "acme/app", "a"))
	if !ok || len(matchForgeTasks(d.source.in, "payments", e)) != 1 {
		t.Fatal("the accepted task does not match")
	}
	if got := matchForgeTasks(taskaccept.Input{MaxPerTenant: 0, Tenants: d.source.in.Tenants, Tasks: d.source.in.Tasks}, "payments", e); len(got) != 0 {
		t.Errorf("a task above the limit matches: %+v", got)
	}
}

// TestTaskFileFetchRef checks that the task file of a pull request run names the
// ref that serves the head commit.
func TestTaskFileFetchRef(t *testing.T) {
	f, _ := newAgentTaskFixture(t, nil)
	values, err := snapshot.Snapshot{
		Trigger:   snapshot.Trigger{Type: "forge"},
		Workspace: &v1alpha1.AgentTaskWorkspace{Repository: forgeTestRepo},
		Forge:     &snapshot.ForgeContext{Repository: forgeTestRepo, Number: 7, HeadSHA: "abc123"},
	}.Context()
	if err != nil {
		t.Fatal(err)
	}
	id := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), func(s *agent.Session) { s.Context = values })
	var got TaskFile
	decodeBody(t, reportCall(f, auth.CredentialAgentTask, id, http.MethodGet, id+"/task", ""), &got)
	if got.Workspace == nil || got.Workspace.FetchRef != "refs/pull/7/head" {
		t.Errorf("workspace = %+v, want the head ref of the pull request", got.Workspace)
	}
}

// TestTaskFileFetchRefOfABuild checks the ref of a run that starts at the commit of a
// build. The commit of a pull request is on no branch of a clone.
func TestTaskFileFetchRefOfABuild(t *testing.T) {
	f, _ := newAgentTaskFixture(t, nil)
	values, err := snapshot.Snapshot{
		Trigger:   snapshot.Trigger{Type: "pipeline"},
		Workspace: &v1alpha1.AgentTaskWorkspace{Repository: forgeTestRepo},
		Build:     &snapshot.BuildRevision{Ref: "refs/pull/7/head", Commit: "abc123"},
	}.Context()
	if err != nil {
		t.Fatal(err)
	}
	id := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), func(s *agent.Session) { s.Context = values })
	var got TaskFile
	decodeBody(t, reportCall(f, auth.CredentialAgentTask, id, http.MethodGet, id+"/task", ""), &got)
	if got.Workspace == nil || got.Workspace.FetchRef != "refs/pull/7/head" {
		t.Errorf("workspace = %+v, want the ref of the build", got.Workspace)
	}
}
