package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/datashare"
	"github.com/varroaci/varroa-jenkins/internal/agent/policy"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// The tool errors of the task gate.
const (
	taskToolRefused = "not allowed: the agent task of this run does not declare or grant this tool"
	taskForkRefused = "not allowed: the run is for a pull request from a fork, so it holds no granted write tool"
	taskRunUnread   = "the run of this session cannot be read now; call the tool again"
)

// taskCaller reports whether the caller holds the session token of an agent
// task run.
func taskCaller(ctx context.Context) bool {
	c, ok := auth.CredentialFrom(ctx)
	return ok && c.Kind == auth.CredentialAgentTask
}

// taskRun reads the run of a task caller. A BFF with no reader refuses.
func taskRun(ctx context.Context, deps *api.Dependencies) (agent.Session, snapshot.Snapshot, error) {
	sid, ok := auth.AgentSessionFrom(ctx)
	if !ok || deps.TaskRun == nil {
		return agent.Session{}, snapshot.Snapshot{}, errors.New("no agent task run")
	}
	return deps.TaskRun(ctx, sid)
}

// taskToolAllowed reports whether a run may call a tool. The snapshot of the
// start decides, so a later edit of the task changes no running session. No
// person approves a call of a task session: a tool that no rule names is
// refused.
func taskToolAllowed(snap snapshot.Snapshot, t mcp.Tool) bool {
	if slices.Contains(policy.NeverUnattended, t.Name) || policy.IsDirectCallerOnly(t.Name) {
		return false
	}
	if readTool(t) {
		// The transcript of a run can hold data that another task may not read.
		if t.Name == "get_agent_task_run" || t.Name == "read_repo_file" && snap.Workspace == nil {
			return false
		}
		def := agent.ToolDef{Name: t.Name, Class: agent.ClassRead}
		return len(datashare.Visible(agent.DataSharing(snap.DataSharing), []agent.ToolDef{def})) == 1
	}
	if snap.Probe {
		return false
	}
	switch t.Name {
	case "post_note":
		return snap.Outputs.Notes
	case "open_issue":
		return snap.Outputs.Issues != nil
	case "send_webhook":
		return snap.Outputs.Webhook
	case "post_review":
		return snap.Outputs.Review
	}
	return !snap.Fork && taskToolGranted(snap, t.Name)
}

// taskToolGranted reports whether the grant of the task holds a write tool. A
// run for a fork gets none of them, because the text and the code of a fork
// steer the run. Fork comes from the start check, and no route of a run writes it.
func taskToolGranted(snap snapshot.Snapshot, name string) bool {
	return slices.Contains(policy.UnattendedEligible, name) && slices.Contains(snap.Grants, name)
}

// dropTaskTools returns the tools/list hook of the task gate. A task caller
// sees only the tools that its run may call, and none when the run cannot be
// read. The result keeps a non-nil list.
func dropTaskTools(deps *api.Dependencies) server.OnAfterListToolsFunc {
	return func(ctx context.Context, _ any, _ *mcp.ListToolsRequest, result *mcp.ListToolsResult) {
		if result == nil || !taskCaller(ctx) {
			return
		}
		kept := make([]mcp.Tool, 0, len(result.Tools))
		if _, snap, err := taskRun(ctx, deps); err == nil {
			for _, t := range result.Tools {
				if taskToolAllowed(snap, t) {
					kept = append(kept, t)
				}
			}
		}
		result.Tools = kept
	}
}

// taskMiddleware is the call check of the task gate on both protocols. An
// allowed call gets the session context of the run, and its result loses the
// fields above the data level of the run.
func taskMiddleware(s *server.MCPServer, deps *api.Dependencies) server.ToolHandlerMiddleware {
	return func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if !taskCaller(ctx) {
				return next(ctx, req)
			}
			sess, snap, err := taskRun(ctx, deps)
			if err != nil {
				return mcp.NewToolResultError(taskRunUnread), nil //nolint:nilerr // the tool error reports the failed read
			}
			name := req.Params.Name
			if t := s.GetTool(name); t == nil || !taskToolAllowed(snap, t.Tool) {
				if t != nil && snap.Fork && !snap.Probe && taskToolGranted(snap, name) {
					return mcp.NewToolResultError(taskForkRefused), nil
				}
				return mcp.NewToolResultError(taskToolRefused), nil
			}
			values := map[string]any{}
			if snap.Workspace != nil {
				values["repo"], values["revision"] = snap.Workspace.Repository, snap.BaseCommit
			}
			res, err := next(agent.WithSessionContext(ctx, agent.SessionContext{SessionID: sess.ID, Values: values}), req)
			filterResult(name, agent.DataSharing(snap.DataSharing), presentLevels(ctx, deps), res)
			if name == "get_run" {
				cutLinkedTasks(res)
			}
			return res, err
		}
	}
}

// filterResult removes the fields above the level from both forms of a result:
// the text and the structured content hold the same object. levelOf gives the level of
// each tenant that the result links to. An error text holds no linked content.
func filterResult(tool string, level agent.DataSharing, levelOf func(string) agent.DataSharing, res *mcp.CallToolResult) {
	rewriteResult(res, func(content string) string {
		content = datashare.Filter(tool, level, content)
		if res.IsError {
			return content
		}
		return datashare.FilterLinked(tool, level, levelOf, content)
	})
}

// presentLevels gives the present level of each tenant for one result. The first use
// reads the settings, so a result with no linked tenant costs no read. After a failed
// read, each tenant is at none. A tenant with no Tenant object is at none too.
func presentLevels(ctx context.Context, deps *api.Dependencies) func(string) agent.DataSharing {
	read := sync.OnceValue(func() func(string) agent.DataSharing {
		none := func(string) agent.DataSharing { return agent.DataNone }
		if deps.Assistant == nil || deps.Assistant.Store == nil {
			return none
		}
		settings, err := deps.Assistant.Store.GetSettings(ctx, agent.ScopeGlobal)
		if err != nil {
			return none
		}
		return datashare.PresentLevels(settings.TenantDataSharing, func(tenant string) bool { return api.TaskTenantExists(deps, tenant) })
	})
	return func(tenant string) agent.DataSharing { return read()(tenant) }
}

// cutLinkedTasks cuts each task run of a get_run answer to its task and its state, in
// both forms. A task run can hold data of another task, and a task session has no right
// on it.
func cutLinkedTasks(res *mcp.CallToolResult) {
	rewriteResult(res, func(content string) string {
		var obj map[string]json.RawMessage
		if json.Unmarshal([]byte(content), &obj) != nil {
			return content
		}
		raw, ok := obj["agentTasks"]
		if !ok {
			return content
		}
		// A list that does not decode goes away, because the cut cannot read it.
		delete(obj, "agentTasks")
		var entries []struct {
			Task  string `json:"task"`
			State string `json:"state"`
		}
		if json.Unmarshal(raw, &entries) == nil {
			obj["agentTasks"], _ = json.Marshal(entries)
		}
		// Each value of obj comes from valid JSON, so the marshal cannot fail.
		out, _ := json.Marshal(obj)
		return string(out)
	})
}

// rewriteResult applies edit to both forms of a result.
func rewriteResult(res *mcp.CallToolResult, edit func(string) string) {
	if res == nil {
		return
	}
	for i, c := range res.Content {
		if text, ok := c.(mcp.TextContent); ok {
			text.Text = edit(text.Text)
			res.Content[i] = text
		}
	}
	if res.StructuredContent == nil {
		return
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		res.StructuredContent = nil
		return
	}
	res.StructuredContent = json.RawMessage(edit(string(raw)))
}
