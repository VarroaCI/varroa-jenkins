package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"testing"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// heldNotice is the message that the operator sends to a new mite while it
// holds a content change back.
func heldNotice() *mitev1.OperatorMessage {
	return &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_ContentHeld{
		ContentHeld: &mitev1.ContentHeld{DrainTimeoutSec: 77},
	}}
}

// receiveMessages runs the receive loop of agent over next until done closes.
func receiveMessages(t *testing.T, agent *Agent, done <-chan struct{}, next <-chan *mitev1.OperatorMessage) {
	t.Helper()
	stream, ok := agent.sess.stream.(*concurrentSendStream)
	if !ok {
		t.Fatal("the agent has no test stream")
	}
	ctx, cancel := context.WithCancel(context.Background())
	stop := make(chan struct{})
	stream.recvFn = func() (*mitev1.OperatorMessage, error) {
		select {
		case m := <-next:
			return m, nil
		case <-stop:
			return nil, context.Canceled
		}
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		agent.processCommands(ctx)
	}()
	select {
	case <-done:
	case <-t.Context().Done():
	}
	cancel()
	close(stop)
	<-finished
}

// TestTriggerStartsOnTheHomeItemsWhileAChangeWaits verifies the wake of a
// controller by a trigger while a content change waits. The home holds the
// marker of an earlier boot, so the marker alone does not open the gate. The
// notice opens it after the mite asks for a token and gets the grant. It
// applies nothing and answers no result.
func TestTriggerStartsOnTheHomeItemsWhileAChangeWaits(t *testing.T) {
	f := newItemsGateJenkins(t)
	f.itemsReady.Store(true)
	agent, _ := itemsGateAgent(t, f)
	agent.writeMarker(appliedMarker{composite: "approved", session: "boot-0"})
	markerBefore := agent.readMarker()

	agent.openItemsGateFromMarker(context.Background())
	if agent.itemsApplied() {
		t.Fatal("the marker of an earlier boot opened the items gate")
	}

	agent.jenkinsTokenMu.Lock()
	agent.jenkinsToken = ""
	agent.jenkinsTokenMu.Unlock()
	// The trigger arrives first, as it does after a wake.
	next := make(chan *mitev1.OperatorMessage, 8)
	next <- &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_Imperative{Imperative: triggerCommand()}}
	next <- heldNotice()

	var results []*mitev1.CommandResult
	done := make(chan struct{})
	stream := agent.sess.stream.(*concurrentSendStream)
	stream.sendFn = func(m *mitev1.MiteMessage) error {
		if m.GetTokenRefreshRequest() != nil {
			if agent.itemsApplied() {
				t.Error("the items gate opened before the mite had a token")
			}
			next <- &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_TokenGrant{
				TokenGrant: &mitev1.TokenGrant{MiteJenkinsToken: "granted", MiteJenkinsTokenExp: 100},
			}}
		}
		if cr := m.GetCommandResult(); cr != nil {
			results = append(results, cr)
			if cr.GetDesiredState() == nil {
				close(done)
			}
		}
		return nil
	}
	receiveMessages(t, agent, done, next)

	if len(results) != 1 || !results[0].Success {
		t.Fatalf("results = %+v, want the trigger success alone", results)
	}
	if got := f.triggerCalls.Load(); got != 1 {
		t.Fatalf("trigger calls = %d, want 1", got)
	}
	if got := agent.readMarker(); got.composite != markerBefore.composite || got.session != markerBefore.session {
		t.Errorf("marker = %+v, want %+v: a notice records no apply", got, markerBefore)
	}
}

// TestReplayPostsOnTheHomeItemsWhileAChangeWaits verifies the same rule for
// a webhook replay.
func TestReplayPostsOnTheHomeItemsWhileAChangeWaits(t *testing.T) {
	posts, jenkinsURL := startReplayUpstream(t, func(int32) int { return http.StatusOK })
	agent, result := newReplayGateAgent(t, jenkinsURL)
	agent.miteDir = t.TempDir()
	agent.writeMarker(appliedMarker{composite: "approved", session: "boot-0"})
	agent.handleContentHeld(context.Background(), heldNotice().GetContentHeld())

	agent.runCommand(context.Background(), commandWork{
		imperativeCmd: genericReplayCmd("replay-held-1", "token=secret"),
		ctx:           context.Background(),
	})
	if r := result(); r == nil || !r.Success || r.HttpStatus != http.StatusOK {
		t.Fatalf("want success with status 200 while the change waits, got %+v", r)
	}
	if got := posts.Load(); got != 1 {
		t.Errorf("upstream POSTs = %d, want 1", got)
	}
}

// TestHeldContentNeedsAnAppliedHome verifies which homes open the items gate
// on a notice, and that each notice delivers the drain timeout.
func TestHeldContentNeedsAnAppliedHome(t *testing.T) {
	for name, tt := range map[string]struct {
		prepare func(t *testing.T, a *Agent)
		want    bool
	}{
		"empty home": {prepare: func(*testing.T, *Agent) {}, want: false},
		"marker of an earlier boot": {prepare: func(_ *testing.T, a *Agent) {
			a.writeMarker(appliedMarker{composite: "approved", session: "boot-0"})
		}, want: true},
		"items walk with a refused item": {prepare: func(t *testing.T, a *Agent) {
			if err := os.WriteFile(a.managedItemsPath(), []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
		}, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			agent := mustNewAgent(t, Config{ControllerName: "test", Namespace: "ns", JenkinsURL: "http://localhost:1"})
			agent.Logger = slog.Default()
			agent.miteDir = t.TempDir()
			tt.prepare(t, agent)
			agent.jenkinsTokenMu.Lock()
			agent.jenkinsToken = "test-token"
			agent.jenkinsTokenMu.Unlock()
			agent.handleContentHeld(context.Background(), heldNotice().GetContentHeld())
			if got := agent.itemsApplied(); got != tt.want {
				t.Errorf("items gate open = %v, want %v", got, tt.want)
			}
			if got := agent.getAppliedDrainTimeoutSec(); got != 77 {
				t.Errorf("drain = %d, want the value of the notice", got)
			}
		})
	}
}
