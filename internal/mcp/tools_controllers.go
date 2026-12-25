//nolint:nilerr // NewToolResultError encodes errors in the result, not the Go error return
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/api/logbuffer"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/rbac"
)

// =============================================================================
// Controller tools
// =============================================================================

func registerControllerTools(mcpServer *server.MCPServer, deps *api.Dependencies) {
	listC := mcp.NewTool("list_controllers",
		mcp.WithDescription("List Jenkins controllers managed by Varroa. Returns a compact "+
			"summary per controller (name, namespace, cluster, phase, version, "+
			"powerState, createdAt, lastReconcileError, pendingApprovals) — enough to survey a fleet "+
			"and spot what is broken or waits for an approval. Use get_controller for the full resource."+
			" The result also carries clusters, one read status for each cluster the list read. "+
			"A cluster with ok false did not answer, and its controllers are absent."),
		mcp.WithString("namespace", mcp.Description("Optional namespace to filter by")),
		mcp.WithString("cluster", mcp.Description("Optional cluster to filter by (default: local cluster)")),
		mcp.WithBoolean("verbose", mcp.Description("Return full Controller resources instead of "+
			"summaries. Expensive: a full resource is roughly 100x the size of a summary, so a "+
			"fleet-sized listing can exhaust the context window. Prefer get_controller for detail "+
			"on specific controllers.")),
		withListOutput(controllerListOutputSchema),
	)
	addTool(mcpServer, kindRead, listC, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		ns := strArg(args, "namespace")
		clusterFilter := strArg(args, "cluster")
		verbose, _ := args["verbose"].(bool)
		// An empty filter lists every cluster. A set filter must name a known cluster.
		if _, err := api.ResolveCluster(ctx, deps.Brood, clusterFilter); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		// Collect (cluster, CR) pairs first: cluster identity lives on the brood
		// wrapper, not the CR, so it has to be carried alongside rather than read
		// back out at projection time.
		type entry struct {
			cluster string
			cr      *v1alpha1.Controller
		}
		var entries []entry
		clusters := []api.ClusterFanoutStatus{}

		cc, statuses, err := deps.Brood.ListAll(ctx, ns, clusterFilter)
		// A filtered call to a member that does not answer returns its
		// status row with the error. That row is the answer, not a tool error.
		// A failed read of the local cluster is a tool error, even with a row.
		if err != nil && (len(statuses) == 0 || clusterFilter == deps.Brood.LocalCluster()) {
			return mcp.NewToolResultError(fmt.Sprintf("failed to list controllers: %v", err)), nil
		}
		if statuses != nil {
			clusters = statuses
		}
		claims, _ := requireClaims(ctx)
		for _, c := range cc {
			if deps.Authorizer != nil && claims != nil &&
				!deps.Authorizer.CanReadController(claims, rbac.ObjectTarget(c.CR)) {
				continue
			}
			entries = append(entries, entry{cluster: c.Cluster, cr: c.CR})
		}

		var items any
		if verbose {
			full := make([]*v1alpha1.Controller, 0, len(entries))
			for _, e := range entries {
				full = append(full, e.cr)
			}
			items = full
		} else {
			summaries := make([]controllerSummary, 0, len(entries))
			for _, e := range entries {
				summaries = append(summaries, summarizeController(e.cluster, e.cr))
			}
			items = summaries
		}
		return resultJSON(map[string]any{
			"items":    items,
			"count":    len(entries),
			"clusters": clusters,
		})
	})

	getC := mcp.NewTool("get_controller",
		mcp.WithDescription("Get a specific Jenkins controller by namespace and name"),
		mcp.WithString("namespace", mcp.Required(), mcp.Description("Controller namespace")),
		mcp.WithString("name", mcp.Required(), mcp.Description("Controller name")),
		mcp.WithString("cluster", mcp.Description("Cluster (default: local cluster)")),
		withUIView("get_controller"),
	)
	addTool(mcpServer, kindRead, getC, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		ns, name := strArg(args, "namespace"), strArg(args, "name")
		var claims *auth.Claims
		if deps.Authorizer != nil {
			c, err := requireClaims(ctx)
			if err != nil {
				return mcp.NewToolResultError("authentication required"), nil
			}
			claims = c
		}
		cluster, refusal := resolveControllerCluster(ctx, deps, args)
		if refusal != nil {
			return refusal, nil
		}
		if deps.Authorizer != nil && !deps.Authorizer.CanReadController(claims, deps.ControllerTarget(ctx, cluster, ns, name)) {
			return mcp.NewToolResultError("access denied: missing controllers:read permission"), nil
		}
		cr, err := deps.Brood.Get(ctx, cluster, ns, name)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("controller not found: %v", err)), nil
		}
		res, rerr := resultJSON(cr)
		return withViewMeta(res, rerr, map[string]any{
			"dashboardLink": dashboardLink(deps, api.DashboardControllerPath(cluster, ns, name)),
			"attention":     api.ControllerAttention(cr),
			"kind":          api.ControllerKind(cr),
		})
	})

	createC := mcp.NewTool("create_controller",
		mcp.WithDescription("Create a new Jenkins controller. Omitting version pins the "+
			"embedded plugin-lock baseline rather than the newest Jenkins — pass an explicit "+
			"version to select an LTS line. Omitting composedBundleRef uses the built-in "+
			"varroa-starter bundle; create a ComposedBundle first only if the controller needs "+
			"custom JCasC, plugins, or catalog items. hibernation and spec set the same fields "+
			"update_controller accepts, so a controller can be created already configured. "+
			"A create for a name that already exists fails unless the spec is identical; an identical "+
			"repeat returns the existing controller. Use update_controller to change it."),
		mcp.WithString("namespace", mcp.Required(), mcp.Description("Controller namespace")),
		mcp.WithString("name", mcp.Required(), mcp.Description("Controller name")),
		mcp.WithString("cluster", mcp.Description("Cluster (default: local cluster)")),
		mcp.WithString("version", mcp.Description("Jenkins version")),
		mcp.WithString("composedBundleRef", mcp.Description("ComposedBundle name to attach")),
		mcp.WithString("powerState", mcp.Description("Power state: Running or Stopped")),
		mcp.WithObject("hibernation", mcp.Description("Auto-hibernation settings: enabled (bool), "+
			"gracePeriodMinutes (int, minimum 5), activityIgnoreRegex (string)")),
		mcp.WithObject("spec", mcp.Description("Any other Controller spec fields as a merge "+
			"patch, e.g. {\"resources\":{...},\"ingressSpec\":{...},\"probes\":{...}}. The "+
			"shorthand arguments above win over the same key here.")),
	)
	addTool(mcpServer, kindCreateStrict, createC, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		if deps.Authorizer == nil {
			return mcp.NewToolResultError("authorizer not configured"), nil
		}
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		ns, name := strArg(args, "namespace"), strArg(args, "name")
		if !deps.Authorizer.CanCreateController(claims, ns, name) {
			return mcp.NewToolResultError("access denied: missing controllers:create permission"), nil
		}
		cluster, refusal := resolveControllerCluster(ctx, deps, args)
		if refusal != nil {
			return refusal, nil
		}
		cr := &v1alpha1.Controller{ObjectMeta: objMeta(args)}
		// Same patch shape as update_controller, so a field settable on an
		// existing controller is settable at creation too.
		if spec, err := controllerSpecPatch(args); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		} else if len(spec) > 0 {
			merged, err := mergeControllerSpec(cr, spec)
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("failed to apply spec patch: %v", err)), nil
			}
			cr = merged
		}
		// Same checks, in the same order, as handleCreateController runs before
		// its own brood branch: ingress rules first (path mode is local-cluster
		// only), then the bundle reference — and that one only for a local
		// target, since ComposedBundles are cluster-local and the target
		// cluster's operator validates remote refs authoritatively. spec can
		// carry both of those fields now, so skipping this would let MCP create
		// a controller REST rejects.
		svc := controllerSvc(deps)
		if serr := svc.ValidateIngress(cr.Spec.IngressSpec, true, cluster, name, v1alpha1.IsHeadless(cr)); serr != nil {
			return mcp.NewToolResultError(serr.Message), nil
		}
		if cluster == deps.Brood.LocalCluster() {
			if serr := svc.ValidateBundleRef(ctx, cr.Spec.ComposedBundleRef, ns); serr != nil {
				return mcp.NewToolResultError(serr.Message), nil
			}
		}
		crJSON, _ := json.Marshal(cr)
		// Namespace is not carried on the marshalled CR: the operator sets
		// cr.Namespace from req.Namespace, so omitting it here creates the
		// object in the empty namespace and the API server 404s.
		created, checks, err := deps.Brood.Create(ctx, cluster, api.ControllersCreateArgs{Namespace: ns, Controller: crJSON})
		if err != nil {
			return broodFailureToolError("create controller", err, checks), nil
		}
		emitActivityForCluster(ctx, deps, claims, cluster, activity.Event{
			Type:       "controller.created",
			Message:    "Controller " + name + " created in " + ns,
			Namespace:  ns,
			Controller: name,
		})
		return resultJSON(created)
	})

	updateC := mcp.NewTool("update_controller",
		mcp.WithDescription("Update an existing Jenkins controller. Only the fields you supply "+
			"are patched; omitted ones keep their current values. version, composedBundleRef, "+
			"powerState and hibernation are shorthands for the matching spec fields, and spec "+
			"carries any other mutable Controller spec field."),
		mcp.WithString("namespace", mcp.Required(), mcp.Description("Controller namespace")),
		mcp.WithString("name", mcp.Required(), mcp.Description("Controller name")),
		mcp.WithString("cluster", mcp.Description("Cluster (default: local cluster)")),
		mcp.WithString("version", mcp.Description("Jenkins version")),
		mcp.WithString("composedBundleRef", mcp.Description("ComposedBundle name to attach")),
		mcp.WithString("powerState", mcp.Description("Power state: Running or Stopped")),
		mcp.WithObject("hibernation", mcp.Description("Auto-hibernation settings: enabled (bool), "+
			"gracePeriodMinutes (int, minimum 5), activityIgnoreRegex (string)")),
		mcp.WithObject("spec", mcp.Description("Any other mutable Controller spec fields as a "+
			"merge patch, e.g. {\"resources\":{...},\"ingressSpec\":{...},\"probes\":{...}}. The "+
			"shorthand arguments above win over the same key here.")),
		mcp.WithBoolean("force", mcp.Description("Take ownership of fields currently owned by "+
			"another field manager (e.g. one created by kubectl patch/apply), which otherwise "+
			"fail the update with a field conflict. Leave unset first: the conflict error names "+
			"the fields and their owner, so you can decide whether overriding them is safe.")),
	)
	addTool(mcpServer, kindUpdate, updateC, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		if deps.Authorizer == nil {
			return mcp.NewToolResultError("authorizer not configured"), nil
		}
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		ns, name := strArg(args, "namespace"), strArg(args, "name")
		cluster, refusal := resolveControllerCluster(ctx, deps, args)
		if refusal != nil {
			return refusal, nil
		}
		if !deps.Authorizer.CanUpdateController(claims, deps.ControllerTarget(ctx, cluster, ns, name)) {
			return mcp.NewToolResultError("access denied: missing controllers:update permission"), nil
		}
		spec, err := controllerSpecPatch(args)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if len(spec) == 0 {
			return mcp.NewToolResultError(noSpecFields), nil
		}
		// force rides the brood path exactly as REST's ?force=true. It is an
		// SSA concept: the operator's ApplyControllerSpecSSA owns the fields it
		// submits under varroa-ui, and a conflicting foreign manager is the
		// only thing force overrides.
		force, _ := args["force"].(bool)
		patch, _ := json.Marshal(map[string]interface{}{"spec": spec})
		// Field manager stays "varroa-ui": ApplyControllerSpecSSA completes
		// the patch with the leaves THIS manager already owns (read from
		// metadata.managedFields). A different name would match no Apply
		// entry, own nothing, and the re-apply would release every field
		// the UI's manager previously owned. Every field reachable through
		// the spec patch therefore becomes varroa-ui-owned on first write,
		// exactly as it does through the REST endpoint.
		updated, checks, _, err := deps.Brood.Update(ctx, cluster, ns, name, patch, "varroa-ui", force)
		if err != nil {
			return broodFailureToolError("update controller", err, checks), nil
		}
		emitActivityForCluster(ctx, deps, claims, cluster, activity.Event{
			Type:       "controller.updated",
			Message:    "Controller " + name + " updated in " + ns,
			Namespace:  ns,
			Controller: name,
		})
		return resultJSON(updated)
	})

	deleteC := mcp.NewTool("delete_controller",
		mcp.WithDescription("Delete a Jenkins controller and the resources that the operator made for it. "+
			"Its ComposedBundle is deleted only when the bundle has the mark of this controller "+
			"(annotation varroa.dev/inline-bundle-controller-uid) and no other controller or tenant uses it. "+
			"A bundle with no mark stays."),
		mcp.WithString("namespace", mcp.Required(), mcp.Description("Controller namespace")),
		mcp.WithString("name", mcp.Required(), mcp.Description("Controller name")),
		mcp.WithString("cluster", mcp.Description("Cluster (default: local cluster)")),
	)
	addTool(mcpServer, kindDelete, deleteC, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if deps.Authorizer == nil {
			return mcp.NewToolResultError("authorizer not configured"), nil
		}
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		args := getArgs(req)
		ns, name := strArg(args, "namespace"), strArg(args, "name")
		cluster, refusal := resolveControllerCluster(ctx, deps, args)
		if refusal != nil {
			return refusal, nil
		}
		if !deps.Authorizer.CanDeleteController(claims, deps.ControllerTarget(ctx, cluster, ns, name)) {
			return mcp.NewToolResultError("access denied: missing controllers:delete permission"), nil
		}
		if err := deps.Brood.Delete(ctx, cluster, ns, name); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("failed to delete controller: %v", err)), nil
		}
		emitActivityForCluster(ctx, deps, claims, cluster, activity.Event{
			Type:       "controller.deleted",
			Message:    "Controller " + name + " deleted in " + ns,
			Namespace:  ns,
			Controller: name,
		})
		return mcp.NewToolResultText("controller " + ns + "/" + name + " deleted"), nil
	})

	reconcileC := mcp.NewTool("reconcile_controller",
		mcp.WithDescription("Trigger an on-demand reconciliation: re-applies desired state "+
			"(JCasC, RBAC, plugins) to a running controller without restarting Jenkins. Use this "+
			"when configuration has changed but the controller has not picked it up. Use "+
			"restart_controller instead when the Jenkins process itself needs to come back."),
		mcp.WithString("namespace", mcp.Required(), mcp.Description("Controller namespace")),
		mcp.WithString("name", mcp.Required(), mcp.Description("Controller name")),
		mcp.WithString("cluster", mcp.Description("Cluster (default: local cluster)")),
	)
	addTool(mcpServer, kindAction, reconcileC, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if deps.Authorizer == nil {
			return mcp.NewToolResultError("authorizer not configured"), nil
		}
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		args := getArgs(req)
		ns, name := strArg(args, "namespace"), strArg(args, "name")
		cluster, refusal := resolveControllerCluster(ctx, deps, args)
		if refusal != nil {
			return refusal, nil
		}
		if !deps.Authorizer.CanApproveRestart(claims, deps.ControllerTarget(ctx, cluster, ns, name)) {
			return mcp.NewToolResultError("access denied: missing controllers:approve-restart permission"), nil
		}
		if deps.Reconciler == nil {
			return mcp.NewToolResultError("reconciler not available"), nil
		}
		if err := deps.Reconciler.TriggerReconcile(ctx, cluster, name, ns); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("failed to reconcile controller: %v", api.ActionRequestError(cluster, err))), nil
		}
		emitActivityForCluster(ctx, deps, claims, cluster, activity.Event{
			Type:       "reconcile.triggered",
			Message:    "Controller " + name + " reconcile triggered in " + ns,
			Namespace:  ns,
			Controller: name,
		})
		return mcp.NewToolResultText("reconciliation triggered for " + ns + "/" + name), nil
	})

	restartC := mcp.NewTool("restart_controller",
		mcp.WithDescription("Restart the Jenkins pod of a controller, as the Restart action of the "+
			"controller page does. Jenkins starts no new builds and waits for running builds, up to "+
			"the drain timeout of the controller. Then the pod starts again. A Stopped or Hibernated "+
			"controller has no pod, so the restart changes nothing. The restart needs "+
			"controllers:manage. When status.pendingRestart is set, the tool approves that pending "+
			"change with a restart instead, as the Safe restart action does. The approval applies "+
			"the held configuration and needs controllers:approve-restart. It approves no plugin roll: "+
			"use approve_plugin_roll for status.pendingPluginRoll. Use reconcile_controller "+
			"to re-apply configuration without a restart."),
		mcp.WithString("namespace", mcp.Required(), mcp.Description("Controller namespace")),
		mcp.WithString("name", mcp.Required(), mcp.Description("Controller name")),
		mcp.WithString("cluster", mcp.Description("Cluster (default: local cluster)")),
	)
	addTool(mcpServer, kindAction, restartC, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if deps.Authorizer == nil {
			return mcp.NewToolResultError("authorizer not configured"), nil
		}
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		args := getArgs(req)
		ns, name := strArg(args, "namespace"), strArg(args, "name")
		cluster, refusal := resolveControllerCluster(ctx, deps, args)
		if refusal != nil {
			return refusal, nil
		}
		target := deps.ControllerTarget(ctx, cluster, ns, name)
		canManage := deps.Authorizer.CanManageController(claims, target)
		canApprove := deps.Authorizer.CanApproveRestart(claims, target)
		// The read below tells whether a restart is pending. A caller
		// that can take neither path learns nothing from it.
		if !canManage && !canApprove {
			return mcp.NewToolResultError("access denied: missing controllers:manage permission"), nil
		}
		cr, err := deps.Brood.Get(ctx, cluster, ns, name)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("failed to restart controller: %v", err)), nil
		}
		if cr.Status.PendingRestart != nil {
			return approvePendingRestart(ctx, deps, claims, cluster, ns, name, cr.Status.PendingRestart, canApprove), nil
		}
		// Each path keeps the gate of its REST route: POST .../restart
		// checks controllers:manage.
		if !canManage {
			return mcp.NewToolResultError("access denied: missing controllers:manage permission"), nil
		}
		if err := deps.Brood.DeletePod(ctx, cluster, ns, name); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("failed to restart controller: %v", err)), nil
		}
		emitActivityForCluster(ctx, deps, claims, cluster, activity.Event{
			Type:       "controller.restarted",
			Message:    "Controller " + name + " restarted in " + ns,
			Namespace:  ns,
			Controller: name,
		})
		return mcp.NewToolResultText("restart triggered for " + ns + "/" + name), nil
	})

	approveRollC := mcp.NewTool("approve_plugin_roll",
		mcp.WithDescription("Approve the plugin roll that status.pendingPluginRoll of a controller "+
			"names, as the Approve plugin roll action of the controller page does. The pod restarts "+
			"and installs the changed plugins. On a cell, the new pod also gets a waiting configuration "+
			"change without an approval. A rollout pause, an earlier wave, or a fault can still "+
			"hold the roll; the approval then stays and the roll starts later. Read the controller "+
			"with get_controller first, and pass the targetChecksum of the roll that you reviewed. "+
			"The tool refuses a roll that changed since then. Use restart_controller to approve a "+
			"pending configuration change. It needs controllers:approve-restart."),
		mcp.WithString("namespace", mcp.Required(), mcp.Description("Controller namespace")),
		mcp.WithString("name", mcp.Required(), mcp.Description("Controller name")),
		mcp.WithString("targetChecksum", mcp.Required(), mcp.Description("The status.pendingPluginRoll.targetChecksum of the reviewed roll")),
		mcp.WithString("cluster", mcp.Description("Cluster (default: local cluster)")),
	)
	addTool(mcpServer, kindAction, approveRollC, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if deps.Authorizer == nil {
			return mcp.NewToolResultError("authorizer not configured"), nil
		}
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		args := getArgs(req)
		ns, name := strArg(args, "namespace"), strArg(args, "name")
		cluster, refusal := resolveControllerCluster(ctx, deps, args)
		if refusal != nil {
			return refusal, nil
		}
		if !deps.Authorizer.CanApproveRestart(claims, deps.ControllerTarget(ctx, cluster, ns, name)) {
			return mcp.NewToolResultError("access denied: missing controllers:approve-restart permission"), nil
		}
		if deps.Reconciler == nil {
			return mcp.NewToolResultError("reconciler not available"), nil
		}
		cr, err := deps.Brood.Get(ctx, cluster, ns, name)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("failed to approve the plugin roll: %v", err)), nil
		}
		// The operator compares the checksum again under its lock. It accepts
		// an empty checksum, so this compare is also the check for one.
		pending := cr.Status.PendingPluginRoll
		if pending == nil {
			return mcp.NewToolResultError(fmt.Sprintf("failed to approve the plugin roll: %v", controller.ErrNoPendingPluginRoll)), nil
		}
		if pending.TargetChecksum != strArg(args, "targetChecksum") {
			return mcp.NewToolResultError(fmt.Sprintf("failed to approve the plugin roll: %v", controller.ErrPluginRollChanged)), nil
		}
		if err := deps.Reconciler.ApproveRestart(ctx, cluster, ns, name, "plugin-roll", pending.TargetChecksum); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("failed to approve the plugin roll: %v", api.ActionRequestError(cluster, err))), nil
		}
		emitActivityForCluster(ctx, deps, claims, cluster, activity.Event{
			Type:       "restart.approved",
			Message:    "Controller " + name + " plugin roll approved in " + ns,
			Namespace:  ns,
			Controller: name,
		})
		text := "plugin roll approved for " + ns + "/" + name + " (" + strings.Join(pending.Changes, ", ") + "): " + pluginRollOutcome(cr)
		return mcp.NewToolResultText(text), nil
	})

	hibernateC := mcp.NewTool("hibernate_controller",
		mcp.WithDescription("Hibernate a Jenkins controller: scale it down and park it until "+
			"it is woken. Independent of the controller's automatic hibernation setting. Refused "+
			"when the controller's powerState is Stopped."),
		mcp.WithString("namespace", mcp.Required(), mcp.Description("Controller namespace")),
		mcp.WithString("name", mcp.Required(), mcp.Description("Controller name")),
		mcp.WithString("cluster", mcp.Description("Cluster (default: local cluster)")),
	)
	addTool(mcpServer, kindAction, hibernateC, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if deps.Authorizer == nil {
			return mcp.NewToolResultError("authorizer not configured"), nil
		}
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		args := getArgs(req)
		ns, name := strArg(args, "namespace"), strArg(args, "name")
		cluster, refusal := resolveControllerCluster(ctx, deps, args)
		if refusal != nil {
			return refusal, nil
		}
		if !deps.Authorizer.CanManageController(claims, deps.ControllerTarget(ctx, cluster, ns, name)) {
			return mcp.NewToolResultError("access denied: missing controllers:manage permission"), nil
		}
		if deps.Reconciler == nil {
			return mcp.NewToolResultError("reconciler not available"), nil
		}
		if err := deps.Reconciler.Hibernate(ctx, cluster, ns, name); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("failed to hibernate controller: %v", api.ActionRequestError(cluster, err))), nil
		}
		emitActivityForCluster(ctx, deps, claims, cluster, activity.Event{
			Type:       "controller.hibernated",
			Message:    "Controller " + name + " hibernated in " + ns,
			Namespace:  ns,
			Controller: name,
		})
		return mcp.NewToolResultText("hibernation triggered for " + ns + "/" + name), nil
	})

	wakeC := mcp.NewTool("wake_controller",
		mcp.WithDescription("Wake a hibernated Jenkins controller: clear its hibernation and "+
			"re-provision it. Refused when the controller's powerState is Stopped."),
		mcp.WithString("namespace", mcp.Required(), mcp.Description("Controller namespace")),
		mcp.WithString("name", mcp.Required(), mcp.Description("Controller name")),
		mcp.WithString("cluster", mcp.Description("Cluster (default: local cluster)")),
	)
	addTool(mcpServer, kindAction, wakeC, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if deps.Authorizer == nil {
			return mcp.NewToolResultError("authorizer not configured"), nil
		}
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		args := getArgs(req)
		ns, name := strArg(args, "namespace"), strArg(args, "name")
		cluster, refusal := resolveControllerCluster(ctx, deps, args)
		if refusal != nil {
			return refusal, nil
		}
		if !deps.Authorizer.CanManageController(claims, deps.ControllerTarget(ctx, cluster, ns, name)) {
			return mcp.NewToolResultError("access denied: missing controllers:manage permission"), nil
		}
		if deps.Reconciler == nil {
			return mcp.NewToolResultError("reconciler not available"), nil
		}
		if err := deps.Reconciler.Wake(ctx, cluster, ns, name); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("failed to wake controller: %v", api.ActionRequestError(cluster, err))), nil
		}
		emitActivityForCluster(ctx, deps, claims, cluster, activity.Event{
			Type:       "controller.woken",
			Message:    "Controller " + name + " woken in " + ns,
			Namespace:  ns,
			Controller: name,
		})
		return mcp.NewToolResultText("wake triggered for " + ns + "/" + name), nil
	})

	logsC := mcp.NewTool("get_controller_logs",
		mcp.WithDescription("Get recent logs from the jenkins container of a Jenkins controller pod"),
		mcp.WithString("namespace", mcp.Required(), mcp.Description("Controller namespace")),
		mcp.WithString("name", mcp.Required(), mcp.Description("Controller name")),
		mcp.WithString("cluster", mcp.Description("Cluster (default: local cluster)")),
		mcp.WithNumber("tailLines", mcp.Description("Number of log lines (default 100, max 500)")),
		mcp.WithBoolean("previous", mcp.Description("Read the previous jenkins container instance, the one that exited last (default false)")),
	)
	addTool(mcpServer, kindRead, logsC, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		ns, name := strArg(args, "namespace"), strArg(args, "name")
		cluster, refusal := resolveControllerCluster(ctx, deps, args)
		if refusal != nil {
			return refusal, nil
		}
		if deps.Authorizer != nil {
			claims, err := requireClaims(ctx)
			if err != nil {
				return mcp.NewToolResultError("authentication required"), nil
			}
			if !deps.Authorizer.CanReadController(claims, deps.ControllerTarget(ctx, cluster, ns, name)) {
				return mcp.NewToolResultError("access denied: missing controllers:read permission"), nil
			}
		}
		tailLines := int64(100)
		if n, ok := args["tailLines"].(float64); ok {
			tailLines = int64(n)
			if tailLines < 1 {
				tailLines = 1
			}
			if tailLines > 500 {
				tailLines = 500
			}
		}
		srv := api.NewServer(deps)
		var (
			entries []logbuffer.LogEntry
			err     error
		)
		if previous, _ := args["previous"].(bool); previous {
			entries, err = srv.ControllerPreviousJenkinsLog(ctx, cluster, ns, name, tailLines)
		} else {
			entries, err = srv.ControllerJenkinsLog(ctx, cluster, ns, name, tailLines)
		}
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		var buf strings.Builder
		for _, e := range entries {
			buf.WriteString(e.Message)
			buf.WriteByte('\n')
		}
		return mcp.NewToolResultText(buf.String()), nil
	})
}

// resolveControllerCluster maps the cluster argument of a Controller tool onto
// one cluster through api.ResolveCluster, the rule that the REST handlers also
// use. Its error text is the tool error.
func resolveControllerCluster(ctx context.Context, deps *api.Dependencies, args map[string]any) (string, *mcp.CallToolResult) {
	cluster, err := api.ResolveCluster(ctx, deps.Brood, strArg(args, "cluster"))
	if err != nil {
		return "", mcp.NewToolResultError(err.Error())
	}
	return cluster, nil
}

// approvePendingRestart approves the pending restart of a controller with the
// restart action. It keeps the gate of POST .../approve, which checks
// controllers:approve-restart. It sends the content hash of the pending change
// that the tool read, so the operator refuses a pending change that differs.
func approvePendingRestart(ctx context.Context, deps *api.Dependencies, claims *auth.Claims, cluster, ns, name string,
	pending *v1alpha1.PendingRestart, canApprove bool) *mcp.CallToolResult {
	if !canApprove {
		return mcp.NewToolResultError("access denied: missing controllers:approve-restart permission to approve the pending restart")
	}
	if deps.Reconciler == nil {
		return mcp.NewToolResultError("reconciler not available")
	}
	if err := deps.Reconciler.ApproveRestart(ctx, cluster, ns, name, "restart", pending.ContentHash); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to restart controller: %v", api.ActionRequestError(cluster, err)))
	}
	emitActivityForCluster(ctx, deps, claims, cluster, activity.Event{
		Type:       "restart.approved",
		Message:    "Controller " + name + " pending restart approved in " + ns,
		Namespace:  ns,
		Controller: name,
	})
	return mcp.NewToolResultText("pending restart approved for " + ns + "/" + name + ": the held change applies, and the pod restarts")
}

// controllerSvc mirrors api.Server.controllerSvc so the MCP tools validate a
// controller through the same service the REST handlers use. Sharing it rather
// than re-deriving the rules is the point: spec now carries ingressSpec and
// composedBundleRef, and a second copy of those checks would drift.
func controllerSvc(deps *api.Dependencies) *api.ControllerService {
	// Invariant (5): the BFF wires optional Dependencies conditionally, and the
	// service logs on both validation failure paths — a nil Logger would panic
	// the request instead of returning the validation error.
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &api.ControllerService{
		Store:             deps.Store,
		Client:            deps.Client,
		LocalCluster:      deps.Brood.LocalCluster(),
		DashboardHost:     deps.DashboardHost,
		OperatorNamespace: deps.OperatorNamespace,
		ManagedNamespaces: deps.ManagedNamespaces,
		Logger:            logger,
	}
}

// validControllerPowerStates are the spec.powerState values the contract
// accepts. Hibernated is deliberately absent: hibernation is reported in
// status, not requested in spec, and is driven by the hibernate/wake actions.
var validControllerPowerStates = map[string]bool{
	"":        true,
	"Running": true,
	"Stopped": true,
}

// validatePowerStateShorthand rejects a powerState argument the CRD enum would
// refuse, with a Hibernated-specific message pointing at the action tools.
func validatePowerStateShorthand(ps string) error {
	if validControllerPowerStates[ps] {
		return nil
	}
	if ps == "Hibernated" {
		return fmt.Errorf("powerState \"Hibernated\" is not a power state — hibernation is reported in status; use hibernate_controller to hibernate and wake_controller to wake")
	}
	return fmt.Errorf("invalid powerState %q: must be Running or Stopped", ps)
}

// controllerSpecPatch builds the spec merge patch from the arguments the caller
// actually supplied. Absent arguments are omitted rather than zeroed: a merge
// patch carrying "version": "" would blank a live controller's pinned Jenkins
// version, and every field reachable through spec carries the same trap.
func controllerSpecPatch(args map[string]any) (map[string]interface{}, error) {
	spec := map[string]interface{}{}
	// The generic passthrough goes first so a named shorthand wins when both
	// carry the same key.
	if raw, ok := mapArg(args, "spec"); ok {
		for k, v := range raw {
			spec[k] = v
		}
	}
	if v := strArg(args, "version"); v != "" {
		spec["version"] = v
	}
	if ref := strArg(args, "composedBundleRef"); ref != "" {
		spec["composedBundleRef"] = map[string]interface{}{"name": ref}
	}
	if ps := strArg(args, "powerState"); ps != "" {
		if err := validatePowerStateShorthand(ps); err != nil {
			return nil, err
		}
		spec["powerState"] = ps
	}
	if hib, ok := mapArg(args, "hibernation"); ok {
		spec["hibernation"] = hib
	}
	return spec, nil
}

// noSpecFields is the error for an update that would patch nothing.
const noSpecFields = "nothing to update: supply version, composedBundleRef, " +
	"powerState, hibernation, or a spec merge patch"

// mergeControllerSpec applies a spec merge patch to a new Controller before
// create_controller sends it to the brood. It round-trips through JSON so
// nested objects merge key by key, rather than replacing whole structs the way
// a typed assignment would.
//
// An explicit null clears the key it names, whatever its shape. That does not
// follow from encoding/json — a null unmarshals into a non-pointer field as a
// no-op — but works here because the merge happens in map space and the
// Controller is rebuilt from the merged map, so a nulled key has nothing left
// to carry over.
func mergeControllerSpec(cr *v1alpha1.Controller, spec map[string]interface{}) (*v1alpha1.Controller, error) {
	crJSON, err := json.Marshal(cr)
	if err != nil {
		return nil, err
	}
	var merged map[string]interface{}
	if err := json.Unmarshal(crJSON, &merged); err != nil {
		return nil, err
	}
	controller.MergeMap(merged, map[string]interface{}{"spec": spec})
	mergedJSON, err := json.Marshal(merged)
	if err != nil {
		return nil, err
	}
	var out v1alpha1.Controller
	if err := json.Unmarshal(mergedJSON, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// pluginRollHolds names the hold of each plugin roll state that an approval
// does not end.
var pluginRollHolds = map[string]string{
	api.PluginRollWaitPause:        "the rollout pause",
	api.PluginRollWaitWave:         "the wait for the earlier rollout waves",
	api.PluginRollWaitGate:         "the failed read of the rollout gates",
	api.PluginRollWaitVersion:      "the refusal of the Jenkins version",
	api.PluginRollWaitConflict:     "the plugin lock conflict",
	api.PluginRollWaitBundle:       "the bundle failure",
	api.PluginRollWaitUpdateCenter: "the wait for the update center",
	api.PluginRollWaitBlocked:      "the reconcile block",
	api.PluginRollWaitConnect:      "the wait for the mite",
}

// pluginRollOutcome says what an accepted approval of the pending plugin roll
// of cr does. cr is the controller before the approval.
func pluginRollOutcome(cr *v1alpha1.Controller) string {
	if slices.Contains(api.PendingApprovals(cr), api.ApprovalPlugins) {
		return "the pod restarts"
	}
	roll := api.PluginRoll(cr)
	switch {
	case roll == nil || roll.Wait == api.PluginRollWaitNone:
		return "no hold is left, and the roll starts or runs already"
	case roll.Wait == api.PluginRollWaitApproval:
		return "the controller is stopped or hibernated, and the roll waits for its start"
	default:
		return "the approval stays, and the roll starts after " + pluginRollHolds[roll.Wait] + " ends"
	}
}
