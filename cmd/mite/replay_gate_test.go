package main

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// TestGenericReplayTenant verifies which tenant a replayed generic trigger
// names, from the token of its query.
func TestGenericReplayTenant(t *testing.T) {
	tests := []struct {
		name      string
		path      string
		query     string
		wantName  string
		wantGener bool
	}{
		{name: "tenant token", path: "generic-webhook-trigger/invoke", query: "token=payments:abc", wantName: "payments", wantGener: true},
		{name: "leading slash", path: "/generic-webhook-trigger/invoke/", query: "token=payments:abc", wantName: "payments", wantGener: true},
		{name: "token without colon", path: "generic-webhook-trigger/invoke", query: "token=abc", wantGener: true},
		{name: "empty tenant", path: "generic-webhook-trigger/invoke", query: "token=:abc", wantGener: true},
		{name: "empty secret", path: "generic-webhook-trigger/invoke", query: "token=payments:", wantGener: true},
		{name: "no query", path: "generic-webhook-trigger/invoke", wantGener: true},
		{name: "malformed query", path: "generic-webhook-trigger/invoke", query: "%zz", wantGener: true},
		{name: "github path", path: "github-webhook/", query: "token=payments:abc", wantGener: false},
		{name: "other suffix", path: "generic-webhook-trigger/invoker", query: "token=payments:abc", wantGener: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotName, gotGeneric := genericReplayTenant(tt.path, tt.query)
			if gotName != tt.wantName || gotGeneric != tt.wantGener {
				t.Errorf("genericReplayTenant(%q, %q) = (%q, %v), want (%q, %v)",
					tt.path, tt.query, gotName, gotGeneric, tt.wantName, tt.wantGener)
			}
		})
	}
}

// genericReplayCmd returns one generic trigger replay with the given query.
// Each call gets its own command and delivery identifiers.
func genericReplayCmd(id, query string) *mitev1.ImperativeCommand {
	return &mitev1.ImperativeCommand{
		CommandId: id,
		Type:      mitev1.CommandTypeReplayWebhook,
		ReplayWebhook: &mitev1.ReplayWebhookPayload{
			Path:       "generic-webhook-trigger/invoke",
			Query:      query,
			Body:       []byte("payload-body"),
			DeliveryId: "delivery-" + id,
		},
	}
}

// githubReplayCmd returns one GitHub replay with the given identifiers.
func githubReplayCmd(id string) *mitev1.ImperativeCommand {
	return &mitev1.ImperativeCommand{
		CommandId: id,
		Type:      mitev1.CommandTypeReplayWebhook,
		ReplayWebhook: &mitev1.ReplayWebhookPayload{
			Path:       "github-webhook/",
			Body:       []byte("payload-body"),
			DeliveryId: "delivery-" + id,
		},
	}
}

// newReplayGateAgent returns a replay agent with a short readiness budget.
// Its items gate starts closed.
func newReplayGateAgent(t *testing.T, jenkinsURL string) (*Agent, func() *mitev1.CommandResult) {
	t.Helper()
	agent, result := newClosedGateReplayAgent(t, jenkinsURL)
	agent.Logger = slog.Default()
	agent.triggerReadyWait = 200 * time.Millisecond
	return agent, result
}

// TestReplayGenericWaitsForTheTenantGate verifies that a cell holds a generic
// replay until the tenant named by its token has its items applied.
func TestReplayGenericWaitsForTheTenantGate(t *testing.T) {
	posts, jenkinsURL := startReplayUpstream(t, func(int32) int { return http.StatusOK })
	agent, result := newReplayGateAgent(t, jenkinsURL)
	agent.markItemsApplied()
	agent.setAppliedTenants(true, []string{"other"})

	agent.runCommand(context.Background(), commandWork{
		imperativeCmd: genericReplayCmd("replay-gate-1", "token=payments:secret"),
		ctx:           context.Background(),
	})
	r := result()
	if r == nil || r.Success || r.HttpStatus != 0 {
		t.Fatalf("want a held replay with status 0, got %+v", r)
	}
	if !strings.Contains(r.Error, "tenant payments items not applied") {
		t.Errorf("error = %q, want it to name the tenant gate", r.Error)
	}
	if got := posts.Load(); got != 0 {
		t.Fatalf("upstream POSTs while the tenant gate is closed = %d, want 0", got)
	}

	agent.setAppliedTenants(true, []string{"payments"})
	agent.runCommand(context.Background(), commandWork{
		imperativeCmd: genericReplayCmd("replay-gate-2", "token=payments:secret"),
		ctx:           context.Background(),
	})
	if r := result(); r == nil || !r.Success || r.HttpStatus != http.StatusOK {
		t.Fatalf("want success with status 200 once the gate opens, got %+v", r)
	}
	if got := posts.Load(); got != 1 {
		t.Errorf("upstream POSTs = %d, want 1", got)
	}
}

// TestReplayGenericPostsOnceTheTenantGateOpens verifies that a replay which
// waits for its tenant posts once the gate opens within the budget.
func TestReplayGenericPostsOnceTheTenantGateOpens(t *testing.T) {
	posts, jenkinsURL := startReplayUpstream(t, func(int32) int { return http.StatusOK })
	agent, result := newReplayGateAgent(t, jenkinsURL)
	agent.triggerReadyWait = 5 * time.Second
	agent.markItemsApplied()
	agent.setAppliedTenants(true, []string{"other"})

	go agent.setAppliedTenants(true, []string{"payments"})
	agent.runCommand(context.Background(), commandWork{
		imperativeCmd: genericReplayCmd("replay-open-1", "token=payments:secret"),
		ctx:           context.Background(),
	})
	if r := result(); r == nil || !r.Success || r.HttpStatus != http.StatusOK {
		t.Fatalf("want success with status 200, got %+v", r)
	}
	if got := posts.Load(); got != 1 {
		t.Errorf("upstream POSTs = %d, want 1", got)
	}
}

// TestReplayGenericWaitsForTheItemsGateWithoutATenant verifies that a generic
// replay without a tenant in its token waits for every item to apply.
func TestReplayGenericWaitsForTheItemsGateWithoutATenant(t *testing.T) {
	posts, jenkinsURL := startReplayUpstream(t, func(int32) int { return http.StatusOK })
	agent, result := newReplayGateAgent(t, jenkinsURL)

	agent.runCommand(context.Background(), commandWork{
		imperativeCmd: genericReplayCmd("replay-items-1", "token=secret"),
		ctx:           context.Background(),
	})
	r := result()
	if r == nil || r.Success || r.HttpStatus != 0 {
		t.Fatalf("want a held replay with status 0, got %+v", r)
	}
	if !strings.Contains(r.Error, "items not applied") {
		t.Errorf("error = %q, want it to name the items gate", r.Error)
	}
	if got := posts.Load(); got != 0 {
		t.Fatalf("upstream POSTs while the items gate is closed = %d, want 0", got)
	}

	agent.markItemsApplied()
	agent.runCommand(context.Background(), commandWork{
		imperativeCmd: genericReplayCmd("replay-items-2", "token=secret"),
		ctx:           context.Background(),
	})
	if r := result(); r == nil || !r.Success || r.HttpStatus != http.StatusOK {
		t.Fatalf("want success with status 200 once the items apply, got %+v", r)
	}
}

// pushReplayCmd returns one replay on path with the given identifiers.
func pushReplayCmd(id, path string) *mitev1.ImperativeCommand {
	cmd := githubReplayCmd(id)
	cmd.ReplayWebhook.Path = path
	return cmd
}

// TestReplayPushWaitsForTheItemsGate verifies that a GitHub or Gitea replay
// waits until all items apply. Jenkins accepts a push that no job matches, so
// a push posted before the items apply can start no build.
func TestReplayPushWaitsForTheItemsGate(t *testing.T) {
	for _, path := range []string{"github-webhook/", "gitea-webhook/post"} {
		t.Run(path, func(t *testing.T) {
			posts, jenkinsURL := startReplayUpstream(t, func(int32) int { return http.StatusOK })
			agent, result := newReplayGateAgent(t, jenkinsURL)

			agent.runCommand(context.Background(), commandWork{
				imperativeCmd: pushReplayCmd("replay-push-1", path),
				ctx:           context.Background(),
			})
			r := result()
			if r == nil || r.Success || r.HttpStatus != 0 {
				t.Fatalf("want a held replay with status 0, got %+v", r)
			}
			if !strings.Contains(r.Error, "items not applied") {
				t.Errorf("error = %q, want it to name the items gate", r.Error)
			}
			if got := posts.Load(); got != 0 {
				t.Fatalf("upstream POSTs while the items gate is closed = %d, want 0", got)
			}

			agent.markItemsApplied()
			agent.runCommand(context.Background(), commandWork{
				imperativeCmd: pushReplayCmd("replay-push-2", path),
				ctx:           context.Background(),
			})
			if r := result(); r == nil || !r.Success || r.HttpStatus != http.StatusOK {
				t.Fatalf("want success with status 200 once the items apply, got %+v", r)
			}
			if got := posts.Load(); got != 1 {
				t.Errorf("upstream POSTs = %d, want 1", got)
			}
		})
	}
}

// TestReplayPushIgnoresTheTenantGate verifies that a push replay waits for
// the items gate alone. Its path names no tenant.
func TestReplayPushIgnoresTheTenantGate(t *testing.T) {
	posts, jenkinsURL := startReplayUpstream(t, func(int32) int { return http.StatusOK })
	agent, result := newReplayGateAgent(t, jenkinsURL)
	agent.markItemsApplied()
	agent.setAppliedTenants(true, []string{"other"})

	agent.runCommand(context.Background(), commandWork{
		imperativeCmd: githubReplayCmd("replay-github-1"),
		ctx:           context.Background(),
	})
	if r := result(); r == nil || !r.Success || r.HttpStatus != http.StatusOK {
		t.Fatalf("want success with status 200 with the items gate open, got %+v", r)
	}
	if got := posts.Load(); got != 1 {
		t.Errorf("upstream POSTs = %d, want 1", got)
	}
}

// TestReplayRefusedWhileTheCellStops verifies that a stopping cell refuses a
// fresh replay with 503 and posts nothing.
func TestReplayRefusedWhileTheCellStops(t *testing.T) {
	posts, jenkinsURL := startReplayUpstream(t, func(int32) int { return http.StatusOK })
	agent, result := newReplayGateAgent(t, jenkinsURL)
	agent.markItemsApplied()
	agent.setAppliedTenants(true, nil)
	agent.stopping.Store(true)

	agent.runCommand(context.Background(), commandWork{
		imperativeCmd: githubReplayCmd("replay-stop-1"),
		ctx:           context.Background(),
	})
	r := result()
	if r == nil || r.Success || r.HttpStatus != http.StatusServiceUnavailable {
		t.Fatalf("want a refusal with status 503, got %+v", r)
	}
	if !strings.Contains(r.Error, "stopping") {
		t.Errorf("error = %q, want it to name the stopping cell", r.Error)
	}
	if got := posts.Load(); got != 0 {
		t.Errorf("upstream POSTs while the cell stops = %d, want 0", got)
	}
}

// TestReplayPostsWhileADedicatedControllerStops verifies that a dedicated
// controller keeps posting while its termination drain runs.
func TestReplayPostsWhileADedicatedControllerStops(t *testing.T) {
	posts, jenkinsURL := startReplayUpstream(t, func(int32) int { return http.StatusOK })
	agent, result := newReplayGateAgent(t, jenkinsURL)
	agent.markItemsApplied()
	agent.setAppliedTenants(false, nil)
	agent.stopping.Store(true)

	agent.runCommand(context.Background(), commandWork{
		imperativeCmd: githubReplayCmd("replay-dedicated-1"),
		ctx:           context.Background(),
	})
	if r := result(); r == nil || !r.Success || r.HttpStatus != http.StatusOK {
		t.Fatalf("want success with status 200 on a dedicated controller, got %+v", r)
	}
	if got := posts.Load(); got != 1 {
		t.Errorf("upstream POSTs = %d, want 1", got)
	}
}

// TestReplayRepeatAnswersWhileTheCellStops verifies that a resend of an
// accepted replay still answers its earlier 2xx on a stopping cell.
func TestReplayRepeatAnswersWhileTheCellStops(t *testing.T) {
	posts, jenkinsURL := startReplayUpstream(t, func(int32) int { return http.StatusOK })
	agent, result := newReplayGateAgent(t, jenkinsURL)
	agent.markItemsApplied()
	agent.setAppliedTenants(true, nil)

	agent.runCommand(context.Background(), commandWork{imperativeCmd: replayRepeatCmd(), ctx: context.Background()})
	if r := result(); r == nil || !r.Success || r.HttpStatus != http.StatusOK {
		t.Fatalf("first attempt: want success with status 200, got %+v", r)
	}

	agent.stopping.Store(true)
	agent.runCommand(context.Background(), commandWork{imperativeCmd: replayRepeatCmd(), ctx: context.Background()})
	if r := result(); r == nil || !r.Success || r.HttpStatus != http.StatusOK {
		t.Fatalf("resend on a stopping cell: want the earlier 200, got %+v", r)
	}
	if got := posts.Load(); got != 1 {
		t.Errorf("upstream POSTs = %d, want 1", got)
	}
}
