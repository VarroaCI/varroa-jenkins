package mcp

import (
	"context"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/api"
)

// agentTaskSummary is one row of list_agent_tasks. It holds no spec, because the
// goal of one task can have 16 KiB.
type agentTaskSummary struct {
	Namespace  string                     `json:"namespace"`
	Name       string                     `json:"name"`
	Enabled    bool                       `json:"enabled"`
	Accepted   bool                       `json:"accepted"`
	Reason     string                     `json:"reason,omitempty"`
	Triggers   []string                   `json:"triggers"`
	Unattended string                     `json:"unattended"`
	Conditions []metav1.Condition         `json:"conditions,omitempty"`
	LastRun    *v1alpha1.AgentTaskLastRun `json:"lastRun,omitempty"`
	NextFire   *metav1.Time               `json:"nextFire,omitempty"`
}

func summarizeAgentTask(v api.AgentTaskView) agentTaskSummary {
	out := agentTaskSummary{
		Namespace: v.Namespace, Name: v.Name,
		Enabled:  taskaccept.Enabled(&v1alpha1.AgentTask{Spec: v.Spec}),
		Accepted: v.Acceptance.Accepted, Reason: v.Acceptance.Reason,
		Triggers: []string{}, Unattended: v.Unattended.Reason,
		Conditions: v.Status.Conditions, LastRun: v.Status.LastRun, NextFire: v.Status.NextFire,
	}
	for _, t := range v.Spec.Triggers {
		out.Triggers = append(out.Triggers, t.Type)
	}
	return out
}

var agentTaskListOutputSchema = listOutputSchema("Agent task summary.", []schemaField{
	{Name: "namespace", Type: "string", Desc: "Namespace of the AgentTask."},
	{Name: "name", Type: "string", Desc: "AgentTask name."},
	{Name: "enabled", Type: "boolean", Desc: "False when the task is switched off."},
	{Name: "accepted", Type: "boolean", Desc: "True when the task may start runs."},
	{Name: "reason", Type: "string", Desc: "Why the task is not accepted: NamespaceNotOwned, NameConflict, or OverLimit. Absent for an accepted task."},
	{Name: "triggers", Type: "array", Desc: "Types of the triggers, such as cron or forge."},
	{Name: "unattended", Type: "string", Desc: "Grant state of the unattended writes: NotRequested, NotGranted, SpecChanged, PartiallyGranted, or Granted."},
	{Name: "conditions", Type: "array", Desc: "Status conditions. Absent before the first status pass."},
	{Name: "lastRun", Type: "object", Desc: "Newest run: id, trigger, state, at. Absent before the first run."},
	{Name: "nextFire", Type: "string", Desc: "Next fire time of the cron triggers, RFC3339. Absent without a cron trigger."},
})

// registerAgentTaskTools registers the read tools of agent tasks. Each tool calls
// the service of its route, so both surfaces share one authorization check.
func registerAgentTaskTools(mcpServer *server.MCPServer, deps *api.Dependencies) {
	const namespaceDesc = "A namespace of the Tenant. Empty selects each namespace"

	list := mcp.NewTool("list_agent_tasks",
		mcp.WithDescription("List the agent tasks of a tenant: acceptance, triggers, conditions, last run, and next cron time. "+
			"A task that is not accepted is in the list with its reason. Use get_agent_task for the spec of one task."),
		mcp.WithString("tenant", mcp.Required(), mcp.Description("The tenant name")),
		mcp.WithString("namespace", mcp.Description(namespaceDesc)),
		withListOutput(agentTaskListOutputSchema),
	)
	addTool(mcpServer, kindRead, list, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		claims, toolErr := requirePipelineCaller(ctx, deps)
		if toolErr != nil {
			return toolErr, nil
		}
		args := getArgs(req)
		tenant := strArg(args, "tenant")
		if tenant == "" {
			return mcp.NewToolResultError("tenant is required"), nil
		}
		views, serr := api.NewServer(deps).ListAgentTasks(ctx, claims, tenant, strArg(args, "namespace"))
		if serr != nil {
			return mcp.NewToolResultError(serr.Error()), nil
		}
		items := make([]agentTaskSummary, 0, len(views))
		for _, v := range views {
			items = append(items, summarizeAgentTask(v))
		}
		return resultJSON(items)
	})

	get := mcp.NewTool("get_agent_task",
		mcp.WithDescription("Get one agent task of a tenant, accepted or not: spec, status, acceptance, principal, specHash, "+
			"and the grant state of its unattended writes."),
		mcp.WithString("tenant", mcp.Required(), mcp.Description("The tenant name")),
		mcp.WithString("task", mcp.Required(), mcp.Description("The AgentTask name")),
		mcp.WithString("namespace", mcp.Description(namespaceDesc+". Set it when two namespaces hold the name")),
	)
	addTool(mcpServer, kindRead, get, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		claims, toolErr := requirePipelineCaller(ctx, deps)
		if toolErr != nil {
			return toolErr, nil
		}
		args := getArgs(req)
		tenant, task := strArg(args, "tenant"), strArg(args, "task")
		if tenant == "" || task == "" {
			return mcp.NewToolResultError("tenant and task are required"), nil
		}
		view, serr := api.NewServer(deps).GetAgentTask(ctx, claims, tenant, task, strArg(args, "namespace"))
		if serr != nil {
			return mcp.NewToolResultError(serr.Error()), nil
		}
		return resultJSON(view)
	})
}
