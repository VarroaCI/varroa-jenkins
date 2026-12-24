package mcp

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/skill"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
)

// TestSkillResourceListsAndReads covers a server with agent tasks off, because
// the skill also teaches the work with pipeline runs.
func TestSkillResourceListsAndReads(t *testing.T) {
	handler := NewHandler(newTestDeps())
	list := mcpRequest(t, handler, "resources/list", nil, nil)
	var listed struct {
		Resources []struct {
			URI, Name, Description, MIMEType string
		}
	}
	if err := json.Unmarshal(list.Result, &listed); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range listed.Resources {
		if r.URI == skill.URI {
			found = r.Name == skill.Name && r.MIMEType == "text/markdown" && r.Description != "" && r.Description == skill.Description()
		}
	}
	if !found {
		t.Fatalf("resources/list lacks %s with its name, its description, and text/markdown: %s", skill.URI, list.Result)
	}
	read := mcpRequest(t, handler, "resources/read", map[string]any{"uri": skill.URI}, nil)
	var got struct {
		Contents []struct{ Text string }
	}
	if err := json.Unmarshal(read.Result, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Contents) != 1 || got.Contents[0].Text != skill.Text {
		t.Error("resources/read did not return the skill")
	}
}

// TestSkillNamesAreCurrent checks each word of the form `a_b` in the skill. It
// must be a tool, a state, a skip reason, or an error code of this version.
func TestSkillNamesAreCurrent(t *testing.T) {
	deps := newTestDeps()
	deps.AgentTasks = true
	tools := listedTools(t, deps)
	reasons := []agent.SkipReason{
		agent.SkipKillSwitch, agent.SkipSandboxUnavailable, agent.SkipConcurrency, agent.SkipRunsDay,
		agent.SkipFork, agent.SkipNotPermitted, agent.SkipNotOwnPullRequest, agent.SkipPullRequestClosed, agent.SkipPullRequestBusy,
		agent.SkipFollowUpLimit,
	}
	codes := []agent.ErrorCode{
		agent.CodeDeadline, agent.CodeExitNonzero, agent.CodeSandboxLost, agent.CodeStartFailed, agent.CodeLeaseLost,
		agent.CodeBundleRefused, agent.CodeForgeFailed, agent.CodeFinishFailed,
		agent.CodeBranchMoved, agent.CodeBaseChanged, agent.CodeBranchGone, agent.CodePullRequestClosed,
	}
	states := []agent.SessionState{
		agent.StateRunning, agent.StateWaitingApproval, agent.StateCompleted, agent.StateFailed, agent.StateCancelled,
		agent.StateSkipped, agent.StateExpired,
	}
	words := make([]string, 0, len(reasons)+len(codes)+len(states))
	for _, v := range reasons {
		words = append(words, string(v))
	}
	for _, v := range codes {
		words = append(words, string(v))
	}
	for _, v := range states {
		words = append(words, string(v))
	}
	for _, word := range words {
		if !strings.Contains(skill.Text, "`"+word+"`") {
			t.Errorf("the skill does not explain %s", word)
		}
	}
	checked := 0
	for _, m := range regexp.MustCompile("`([a-z]+(?:_[a-z]+)+)`").FindAllStringSubmatch(skill.Text, -1) {
		if tools[m[1]] != nil {
			checked++
		} else if !slices.Contains(words, m[1]) {
			t.Errorf("the skill names %q, which is not a tool, a state, or a code", m[1])
		}
	}
	if checked == 0 {
		t.Fatal("the skill names no tool; the check would pass for nothing")
	}
}

// TestSkillExamplesPass sends each JSON example of the skill through its tool. The
// API server rules of each spec have their own test in api/v1alpha1.
func TestSkillExamplesPass(t *testing.T) {
	deps, relay, _ := agentTaskWriteDeps()
	var runs []startreq.StartRequest
	deps.AgentTaskStart = func(_ context.Context, r startreq.StartRequest) error {
		runs = append(runs, r)
		return nil
	}
	for _, m := range regexp.MustCompile("(?s)```json\n(.*?)```").FindAllStringSubmatch(skill.Text, -1) {
		var args map[string]any
		if err := json.Unmarshal([]byte(m[1]), &args); err != nil {
			t.Fatalf("an example is not valid JSON: %v\n%s", err, m[1])
		}
		// The fixture holds the Tenant team-a with the task triage.
		args["tenant"] = "team-a"
		tool := "create_agent_task"
		if _, ok := args["spec"]; ok {
			args["namespace"] = "ns-a"
		} else {
			tool, args["task"] = "run_agent_task", "triage"
		}
		if tr := callPipelineTool(t, deps, tool, args); tr.IsError {
			t.Errorf("%s refuses an example: %s\n%s", tool, toolText(tr), m[1])
		}
	}
	if len(relay.applies) != 2 || len(runs) != 1 || runs[0].Inputs["prompt"] == nil {
		t.Errorf("the examples made %d tasks and the runs %+v; want 2 tasks and 1 run with a prompt", len(relay.applies), runs)
	}
}
