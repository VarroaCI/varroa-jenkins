//nolint:nilerr // NewToolResultError encodes errors in the result, not the Go error return
package mcp

import (
	"context"
	"errors"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// =============================================================================
// Activity, Search, Me/Meta tools (4)
// =============================================================================

func registerActivitySearchMetaTools(mcpServer *server.MCPServer, deps *api.Dependencies) {
	activityTool := mcp.NewTool("list_activity",
		mcp.WithDescription("List recent Varroa activity events, capped at limit "+
			"(default 50, max 200). The activity stream is unbounded by design, "+
			"so only the most recent limit events are returned — narrow with "+
			"the cluster and controller filters instead of raising the cap. Events are already "+
			"flat; every field is returned."),
		mcp.WithString("controller", mcp.Description("Optional controller filter: a name or namespace/name. It matches on every cluster unless cluster is set.")),
		mcp.WithString("cluster", mcp.Description("Optional cluster filter. Default: every cluster.")),
		mcp.WithNumber("limit", mcp.Description("Maximum number of events to return (default 50, max 200)")),
		mcp.WithBoolean("excludeRoutineSignIns", mcp.Description("Set true to leave out routine local sign-ins: auth.local.login events below warning severity. Break-glass and failed sign-ins stay.")),
		withListOutput(activityListOutputSchema),
	)
	addTool(mcpServer, kindRead, activityTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		controller, _ := args["controller"].(string)
		cluster, _ := args["cluster"].(string)
		limit := 50
		if n, ok := args["limit"].(float64); ok {
			limit = int(n)
			if limit < 1 {
				limit = 1
			}
			if limit > 200 {
				limit = 200
			}
		}
		// Read through deps.Backfill — the same source the REST /activity
		// handler uses. Backfill is nil when the record store is absent, and
		// this tool returns an empty list rather than reading any other
		// dependency directly.
		if deps.Backfill == nil {
			return resultJSON([]activity.Event{})
		}
		if deps.Authorizer == nil {
			return mcp.NewToolResultError("authorizer not configured"), nil
		}
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		exclude, _ := boolArg(args, "excludeRoutineSignIns")
		query := activity.Query{Cluster: cluster, Controller: controller, Limit: limit, ExcludeRoutineSignIns: exclude}
		query.Scope = deps.Authorizer.ActivityScope(claims)
		query.Authorize = func(e activity.Event) bool {
			return deps.Authorizer.CanReadActivityEvent(claims, e, deps.ActivityLocalCluster())
		}
		page, qerr := deps.Backfill.Query(ctx, query)
		if qerr != nil {
			if errors.Is(qerr, recordstore.ErrUnavailable) {
				return mcp.NewToolResultError("record store unreachable: activity is not available"), nil
			}
			return mcp.NewToolResultError("failed to load activity: " + qerr.Error()), nil
		}
		return resultJSON(page.Items)
	})

	searchTool := mcp.NewTool("search",
		mcp.WithDescription("Search every resource kind the caller may read: controller, "+
			"namespace, group, catalogitem, job, run, and activity. The four live kinds match "+
			"by case-insensitive substring; job, run, and activity match by Postgres full text "+
			"when the record store is wired. Capped at five results per kind, seven kinds total. "+
			"The result also carries clusters, one read status for each cluster the search read. "+
			"A cluster with ok false returned incomplete results."),
		mcp.WithString("query", mcp.Required(), mcp.Description("Search query string")),
		mcp.WithString("namespace", mcp.Description("Optional namespace filter, applied to every kind that carries a namespace")),
		withListOutput(searchListOutputSchema),
	)
	addTool(mcpServer, kindRead, searchTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		query, _ := args["query"].(string)
		if query == "" {
			return mcp.NewToolResultError("query parameter is required"), nil
		}
		namespace, _ := args["namespace"].(string)

		// When an Authorizer is wired, claims are mandatory — treating a
		// missing identity as "no filter" would let an unauthenticated
		// caller enumerate every kind across the brood. Without an
		// Authorizer, api.Server.Search itself denies by default (an empty
		// result, not an error), so there is nothing left to gate here.
		var claims *auth.Claims
		if deps.Authorizer != nil {
			var err error
			claims, err = requireClaims(ctx)
			if err != nil {
				return mcp.NewToolResultError("authentication required"), nil
			}
		}

		// api.Server.Search applies namespace before its per-kind response
		// cap, so a match in the requested namespace cannot be pushed out
		// by higher-ranked rows from another namespace.
		resp, err := api.NewServer(deps).Search(ctx, claims, query, namespace)
		if err != nil {
			return mcp.NewToolResultError("search failed: " + err.Error()), nil
		}
		return resultJSON(map[string]any{"items": resp.Items, "count": len(resp.Items), "clusters": resp.Clusters})
	})

	meTool := mcp.NewTool("get_me",
		mcp.WithDescription("Get the current authenticated user's profile"),
	)
	addTool(mcpServer, kindRead, meTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		return resultJSON(map[string]interface{}{
			"subject":            claims.Subject,
			"preferred_username": claims.PreferredUsername,
			"name":               claims.Name,
			"email":              claims.Email,
			"groups":             claims.Groups,
		})
	})

	permsTool := mcp.NewTool("get_my_permissions",
		mcp.WithDescription("Get the current user's effective RBAC permissions"),
		mcp.WithString("namespace", mcp.Description("Optional namespace scope")),
		mcp.WithString("controllerName", mcp.Description("Optional controller name scope")),
	)
	addTool(mcpServer, kindRead, permsTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		if deps.Authorizer != nil {
			caps := deps.Authorizer.EffectivePermissions(claims)
			return resultJSON(caps)
		}
		return resultJSON(map[string]interface{}{})
	})
}

// activityListOutputSchema describes the result of list_activity.
//
// The event shape is already flat (activity.Event serializes directly), so
// there is no summary struct: every field is operationally useful and the
// unbounded item count is what needed a cap, not a projection. buildNumber is
// an int64, hence "integer"; everything else is a string.
var activityListOutputSchema = listOutputSchema("Activity event.", []schemaField{
	{Name: "timestamp", Type: "string", Desc: "Event timestamp, RFC3339."},
	{Name: "type", Type: "string", Desc: "Event type."},
	{Name: "source", Type: "string", Desc: "Producer: mite, operator, user, api, jenkins, or mcp."},
	{Name: "actor", Type: "string", Desc: "Acting user email, operator, or empty."},
	{Name: "controller", Type: "string", Desc: "Controller the event concerns."},
	{Name: "namespace", Type: "string", Desc: "Controller namespace."},
	{Name: "cluster", Type: "string", Desc: "Cluster the controller lives on."},
	{Name: "message", Type: "string", Desc: "Human-readable event message."},
	{Name: "phase", Type: "string", Desc: "Lifecycle phase at the time of the event."},
	{Name: "reason", Type: "string", Desc: "Machine-readable reason."},
	{Name: "severity", Type: "string", Desc: "info, warning, or error."},
	{Name: "itemPath", Type: "string", Desc: "Catalog item path, if any."},
	{Name: "buildNumber", Type: "integer", Desc: "Jenkins build number, if any."},
	{Name: "result", Type: "string", Desc: "Build result, if any."},
	{Name: "url", Type: "string", Desc: "Link to the build, if any."},
	{Name: "instance", Type: "string", Desc: "UID of the pod that an operator pod delete removed, if any."},
	{Name: "tenant", Type: "string", Desc: "Pipelines tenant the event is about, if any. A reader of the tenant job in itemPath reads the event."},
})

// searchListOutputSchema describes the result of search: api.SearchResult
// serializes directly, so there is no separate summary struct.
var searchListOutputSchema = withClustersProperty(listOutputSchema("Search result.", []schemaField{
	{Name: "type", Type: "string", Desc: "Kind: controller, namespace, group, catalogitem, job, run, or activity."},
	{Name: "cluster", Type: "string", Desc: "Cluster the result belongs to, if any."},
	{Name: "namespace", Type: "string", Desc: "Namespace the result belongs to, if any."},
	{Name: "name", Type: "string", Desc: "Display name."},
	{Name: "description", Type: "string", Desc: "Short supporting detail, if any."},
	{Name: "link", Type: "string", Desc: "Frontend route for this result."},
}))
