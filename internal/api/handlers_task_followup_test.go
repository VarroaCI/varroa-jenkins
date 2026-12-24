package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
)

// followUpTask returns a task of acme/app with automatic causes and with no forge trigger.
func followUpTask(name string, age int, causes ...string) v1alpha1.AgentTask {
	task := agentTaskObject("ns1", name, "payments", age)
	task.Spec.Workspace = &v1alpha1.AgentTaskWorkspace{Repository: "https://git.example.com/acme/app"}
	task.Spec.Outputs.PullRequest = &v1alpha1.AgentTaskPullRequest{FollowUps: &v1alpha1.AgentTaskFollowUps{Causes: causes}}
	return task
}

func reviewBody(t *testing.T, action, state, text string) []byte {
	t.Helper()
	return rerunJSON(t, map[string]any{
		"action": action, "repository": repoJSON("acme/app"), "sender": map[string]any{"login": "bob"},
		"review":       map[string]any{"id": 11, "state": state, "body": text},
		"pull_request": map[string]any{"number": 58, "head": map[string]any{"ref": "topic", "sha": "head1"}, "base": map[string]any{"ref": "main"}},
	})
}

func TestForgeReview(t *testing.T) {
	const asked = agent.CauseChangesRequested
	other := followUpTask("other-repo", 3, asked)
	other.Spec.Workspace.Repository = "https://git.example.com/acme/web"
	off := followUpTask("off", 4, asked)
	off.Spec.Enabled = new(bool)
	d := newForgeDoor(t,
		followUpTask("fix", 0, asked), followUpTask("lint", 1, asked, agent.CauseBuildFailed), followUpTask("builds", 2, agent.CauseBuildFailed),
		other, off, forgeTask("review", 5, "https://git.example.com/acme/app", startreq.EventPullRequestOpened))
	d.source.in.MaxPerTenant = 10

	d.deliver(t, "pull_request_review", "d-1", reviewBody(t, "submitted", "changes_requested", strings.Repeat("é", 4000)), "fix", "lint")
	if len(d.sent) != 2 {
		t.Fatalf("starts = %+v", d.sent)
	}
	r := d.sent[0]
	if r.TriggerType != "follow_up" || r.PullRequest != 58 || r.Cause != asked || r.TenantUID != "tenant-uid" || r.Inputs != nil ||
		r.TriggerKey != "follow-up:uid-ns1-fix:58:head1:changes_requested:d-1" {
		t.Errorf("request = %+v", r)
	}
	if r.Review == nil || r.Review.ID != 11 || r.Review.Reviewer != "bob" || len(r.Review.Body) != 4096 || !utf8.ValidString(r.Review.Body) {
		t.Errorf("review = %+v", r.Review)
	}
	// A second review at one head has another delivery, so it can start a second round.
	d.deliver(t, "pull_request_review", "d-2", reviewBody(t, "submitted", "CHANGES_REQUESTED", "again"), "fix", "lint")
	if d.sent[0].TriggerKey == r.TriggerKey {
		t.Errorf("two reviews have the key %q", r.TriggerKey)
	}
	d.deliver(t, "pull_request_review", "d-3", reviewBody(t, "submitted", "commented", "text"))
	d.deliver(t, "pull_request_review", "d-4", reviewBody(t, "submitted", "approved", "text"))
	d.deliver(t, "pull_request_review", "d-5", reviewBody(t, "dismissed", "changes_requested", "text"))
}

func TestForgeReviewOfGitea(t *testing.T) {
	body := rerunJSON(t, map[string]any{
		"action": "reviewed", "number": 58, "repository": repoJSON("acme/app"), "sender": map[string]any{"login": "bob"},
		"review":       map[string]any{"type": "pull_request_review_rejected", "content": "text"},
		"pull_request": map[string]any{"head": map[string]any{"ref": "topic", "sha": "head1"}},
	})
	for event, want := range map[string]bool{"pull_request_rejected": true, "pull_request_approved": false, "pull_request_comment": false} {
		t.Run(event, func(t *testing.T) {
			h := http.Header{}
			h.Set("X-Gitea-Event", event)
			e, ok := forgeEvent("gitea", h, body)
			if ok != want {
				t.Errorf("accepted = %t, want %t", ok, want)
			}
			if want && (e.Event != "" || e.Number != 58 || e.HeadSHA != "head1" || e.Review == nil || *e.Review != startreq.Review{Reviewer: "bob", Body: "text"}) {
				t.Errorf("%+v, review %+v", e, e.Review)
			}
		})
	}
}

// pullRequestsFailStore answers an error for each read of the records of a branch.
type pullRequestsFailStore struct {
	store.Store
}

func (pullRequestsFailStore) PullRequestsOfBase(context.Context, string, string, string, string) ([]agent.PullRequest, error) {
	return nil, errors.New("the store is down")
}

// seedConflictRecords stores three pull requests of the task fix: two with the target
// branch main and one with release. It returns the store.
func seedConflictRecords(t *testing.T, fix v1alpha1.AgentTask) *store.Memory {
	t.Helper()
	ctx := context.Background()
	mem := store.NewMemory(store.Options{Now: time.Now})
	for i, base := range []string{"main", "main", "release"} {
		run, _, err := mem.CreateSession(ctx, agent.Session{
			Kind: agent.KindAgentTask, Principal: taskaccept.Principal(&fix), Tenant: "payments", Cluster: "core", Trigger: "manual",
			KeySource: agent.KeySourceTenant, DataSharing: agent.DataMetadata, State: agent.StateCompleted, StartedAt: time.Now(),
			Context: map[string]any{"task": map[string]any{"uid": string(fix.UID)}, "tenantUID": "tenant-uid"},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := mem.SetPullRequest(ctx, run.ID, agent.PullRequest{Number: 58 + i, Base: base}); err != nil {
			t.Fatal(err)
		}
	}
	return mem
}

// TestForgePushChecksConflicts covers the scenarios "A push to the target makes a
// conflict" and "One push arrives two times", and the failure of the record read.
func TestForgePushChecksConflicts(t *testing.T) {
	fix, builds := followUpTask("fix", 0, agent.CauseConflict), followUpTask("builds", 1, agent.CauseBuildFailed)
	starter := forgeTask("on-push", 2, "https://git.example.com/acme/app", startreq.EventPush)
	d := newForgeDoor(t, fix, builds, starter)
	var log strings.Builder
	d.srv.deps.Logger = slog.New(slog.NewTextHandler(&log, nil))
	mem := seedConflictRecords(t, fix)
	d.srv.deps.Assistant = &AssistantRuntime{Store: mem}
	var checks []startreq.ConflictCheck
	var fail error
	d.srv.deps.AgentTaskConflict = func(_ context.Context, c startreq.ConflictCheck) error {
		if len(d.sent) != 1 {
			t.Errorf("%d starts before a check, want the start of the forge trigger first", len(d.sent))
		}
		checks = append(checks, c)
		return fail
	}
	d.deliver(t, "push", "d-1", pushBody(t, "refs/heads/main", "main-2"), "on-push")
	want := startreq.ConflictCheck{Namespace: "ns1", Name: "fix", Tenant: "payments", TenantUID: "tenant-uid", TaskUID: fix.UID, PullRequest: 59, Target: "main-2"}
	if len(checks) != 2 || checks[0] != want || checks[1].PullRequest != 58 {
		t.Fatalf("checks = %+v", checks)
	}
	// Another delivery of one push gives equal checks, and the stream drops them.
	first := checks
	checks = nil
	d.deliver(t, "push", "d-2", pushBody(t, "refs/heads/main", "main-2"), "on-push")
	if !slices.Equal(checks, first) {
		t.Errorf("a redelivery = %+v, want %+v", checks, first)
	}
	checks = nil
	d.deliver(t, "push", "d-3", pushBody(t, "refs/heads/topic", "topic-2"), "on-push")
	d.deliver(t, "push", "d-4", pushBody(t, "refs/tags/main", "main-2"), "on-push")
	d.deliver(t, "push", "d-5", pushBody(t, "refs/heads/main", zeroCommit))
	// A push of Varroa to the branch of a pull request is not a push to its target.
	d.deliver(t, "push", "d-9", pushBody(t, "refs/heads/varroa/fix/abc123", "varroa-2"))
	if len(checks) != 0 {
		t.Errorf("checks = %+v, want none for another branch, a tag, a deleted branch, and the pull request branch", checks)
	}
	fail = errors.New("the stream is down")
	d.deliver(t, "push", "d-6", pushBody(t, "refs/heads/main", "main-3"), "on-push")
	if len(checks) != 2 {
		t.Errorf("%d checks with a fault, want an attempt for each pull request", len(checks))
	}

	// A store that answers an error gives one Error line, no check, and the same answer.
	checks, fail = nil, nil
	d.srv.deps.Assistant = &AssistantRuntime{Store: pullRequestsFailStore{mem}}
	log.Reset()
	d.deliver(t, "push", "d-7", pushBody(t, "refs/heads/main", "main-4"), "on-push")
	if len(checks) != 0 || strings.Count(log.String(), "level=ERROR") != 1 {
		t.Errorf("a failed record read: checks %+v, log %q", checks, log.String())
	}

	// With the feature off, a push reads no record and makes no check.
	checks = nil
	d.srv.deps.AgentTasks = false
	d.srv.deps.Assistant = &AssistantRuntime{Store: pullRequestsFailStore{mem}}
	d.deliver(t, "push", "d-8", pushBody(t, "refs/heads/main", "main-5"))
	if len(checks) != 0 {
		t.Errorf("a push with the feature off made checks %+v", checks)
	}
}
