package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// changeByHand models a person who changes the configuration, the rights, and
// the job app in Jenkins.
func (j *liveJenkins) changeByHand() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.docs["config.yaml"], j.docs["rbac.yaml"] = "by-hand", "by-hand"
	j.items["app"] = "by-hand"
}

const (
	request1 = "2026-12-25T10:00:00.1Z"
	request2 = "2026-12-25T10:00:00.2Z"
)

func requestCommand(request, items string) *mitev1.DesiredStateCommand {
	cmd := partialCommand("hash-a", configA, rbacA, items, true)
	cmd.ReprovisionRequest = request
	return cmd
}

// TestReprovisionRequestWritesUnchangedContentOnce proves that a new request
// puts back each section with no changed hash, and that a push with the same
// request, with none, or with a text that is no time stamp, writes nothing. The request holds for both values of
// the reload flag.
func TestReprovisionRequestWritesUnchangedContentOnce(t *testing.T) {
	items := pipelineItems("app", "script-a")
	for _, reload := range []bool{true, false} {
		j := newLiveJenkins(t)
		agent := newTestAgentWithJenkins(t, j.URL)
		push := func(request string) {
			t.Helper()
			cmd := requestCommand(request, items)
			cmd.Reload = reload
			if res := agent.handleDesiredState(context.Background(), cmd); !agent.allComponentsSucceeded(res, cmd) {
				t.Fatalf("push with request %q failed: %+v", request, res)
			}
		}
		push("")

		for _, request := range []string{request1, request2} {
			j.changeByHand()
			before := j.reloadCount()
			push("")
			push("not a time")
			j.check(t, "by-hand", "by-hand", "by-hand")

			push(request)
			j.check(t, configA, rbacA, "script-a")
			if got := j.reloadCount(); got != before+1 {
				t.Errorf("reloads = %d after request %s, want %d", got, request, before+1)
			}

			// A restart of the mite keeps the record of the request.
			restarted := newTestAgentWithJenkins(t, j.URL)
			restarted.miteDir = agent.miteDir
			agent = restarted
			j.changeByHand()
			push(request)
			j.check(t, "by-hand", "by-hand", "by-hand")
		}
	}
}

// TestReprovisionRequestThatFailsInPartDoesNotRepeat proves that a refused item
// is tried again on each push, and that the accepted items are not. The home
// with no full apply has no marker, so the request needs its own record.
func TestReprovisionRequestThatFailsInPartDoesNotRepeat(t *testing.T) {
	items := pipelineItems("app", "script-a", "bad", "REFUSED-ITEM")
	for _, earlier := range []string{"", pipelineItems("app", "script-a")} {
		j := newLiveJenkins(t)
		agent := newTestAgentWithJenkins(t, j.URL)
		if earlier != "" {
			agent.handleDesiredState(context.Background(), requestCommand("", earlier))
		}
		agent.handleDesiredState(context.Background(), requestCommand("", items))
		j.changeByHand()

		cmd := requestCommand(request1, items)
		if res := agent.handleDesiredState(context.Background(), cmd); res.ItemsSuccess || !res.ConfigSuccess {
			t.Fatalf("result = %+v, want a refused item alone", res)
		}
		j.check(t, configA, rbacA, "script-a")

		j.changeByHand()
		agent.handleDesiredState(context.Background(), cmd)
		if got := j.items["app"]; got != "by-hand" {
			t.Errorf("the second push of one request wrote the accepted item again: %q", got)
		}
	}
}

// TestReprovisionRequestSurvivesACrash stops the mite during the reload and
// proves that the next push with the same request finishes each section.
func TestReprovisionRequestSurvivesACrash(t *testing.T) {
	j := newLiveJenkins(t)
	agent := newTestAgentWithJenkins(t, j.URL)
	items := pipelineItems("app", "script-a")
	agent.handleDesiredState(context.Background(), requestCommand("", items))
	j.changeByHand()

	// The files at the moment of the reload are what a crash leaves.
	atCrash := map[string][]byte{}
	j.onReload = func() {
		for _, name := range []string{lastAppliedHashName, "managed-items.json", reprovisionRequestName} {
			atCrash[name], _ = os.ReadFile(filepath.Join(agent.miteDir, name))
		}
	}
	agent.handleDesiredState(context.Background(), requestCommand(request1, items))
	j.onReload = nil
	j.changeByHand()
	for name, data := range atCrash {
		if err := os.WriteFile(filepath.Join(agent.miteDir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}

	agent.handleDesiredState(context.Background(), requestCommand(request1, items))
	j.check(t, configA, rbacA, "script-a")
}

// TestReprovisionRequestWithNoRecordAppliesNothing proves that the mite does
// not start a write that it cannot record, or whose item hashes it cannot
// drop, and that it reports the cause.
func TestReprovisionRequestWithNoRecordAppliesNothing(t *testing.T) {
	j := newLiveJenkins(t)
	agent := newTestAgentWithJenkins(t, j.URL)
	items := pipelineItems("app", "script-a")
	agent.handleDesiredState(context.Background(), requestCommand("", items))
	j.changeByHand()

	path := filepath.Join(agent.miteDir, reprovisionRequestName)
	cache := filepath.Join(agent.miteDir, "managed-items.json")
	hashes, err := os.ReadFile(cache)
	if err != nil {
		t.Fatal(err)
	}
	for _, blocker := range []string{path, path + ".tmp", cache} {
		if blocker == cache {
			if err := os.Remove(cache); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Mkdir(blocker, 0755); err != nil {
			t.Fatal(err)
		}
		res := agent.handleDesiredState(context.Background(), requestCommand(request1, items))
		if res.ConfigSuccess || res.ItemsSuccess || !strings.Contains(res.ItemsError, "nothing was applied") {
			t.Errorf("result = %+v, want a failure that says nothing was applied", res)
		}
		j.check(t, "by-hand", "by-hand", "by-hand")
		if err := os.Remove(blocker); err != nil {
			t.Fatal(err)
		}
	}

	// The cache comes back with its old hashes.
	if err := os.WriteFile(cache, hashes, 0600); err != nil {
		t.Fatal(err)
	}
	agent.handleDesiredState(context.Background(), requestCommand(request1, items))
	j.check(t, configA, rbacA, "script-a")
}

// TestReprovisionRequestGetsItsOwnIdleWait proves that a request in idle mode
// waits for the builds, also when the wait for the same content ended before. A
// text that is no time stamp starts no wait.
func TestReprovisionRequestGetsItsOwnIdleWait(t *testing.T) {
	agent := newTestAgent(t)
	cmd := requestCommand(request1, "")
	cmd.ApplyWhen = "idle"
	agent.shouldApplyNow(cmd)
	agent.deferDeadline = time.Now().Add(-time.Hour)
	agent.shouldApplyNow(cmd)
	if time.Now().Before(agent.deferDeadline) {
		t.Fatal("a repeat of one request started a new wait")
	}
	cmd.ReprovisionRequest = request2
	agent.shouldApplyNow(cmd)
	if time.Now().After(agent.deferDeadline) {
		t.Error("a new request got no wait of its own")
	}

	cmd.ReprovisionRequest = ""
	agent.shouldApplyNow(cmd)
	agent.deferDeadline = time.Now().Add(-time.Hour)
	cmd.ReprovisionRequest = "not a time"
	agent.shouldApplyNow(cmd)
	if time.Now().Before(agent.deferDeadline) {
		t.Error("a text that is no time stamp started a new wait")
	}
}

// TestReprovisionRequestWithABadManifestWritesTheOtherSections proves that an
// items manifest that does not parse holds back no JCasC and no RBAC, and that
// the next manifest writes each item.
func TestReprovisionRequestWithABadManifestWritesTheOtherSections(t *testing.T) {
	j := newLiveJenkins(t)
	agent := newTestAgentWithJenkins(t, j.URL)
	items := pipelineItems("app", "script-a")
	agent.handleDesiredState(context.Background(), requestCommand("", items))
	j.changeByHand()

	res := agent.handleDesiredState(context.Background(), requestCommand(request1, "items:\n  - name: no-kind\n"))
	if !res.ConfigSuccess || !res.RbacSuccess || res.ItemsSuccess {
		t.Fatalf("result = %+v, want a failed items section alone", res)
	}
	agent.handleDesiredState(context.Background(), requestCommand(request1, items))
	j.check(t, configA, rbacA, "script-a")
}
