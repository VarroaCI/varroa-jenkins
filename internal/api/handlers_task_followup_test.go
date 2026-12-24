package api

import (
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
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
