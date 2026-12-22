//nolint:nilerr // NewToolResultError encodes errors in the result, not the Go error return
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// =============================================================================
// VarroaRoleBinding tools (5)
// =============================================================================

func registerVarroaRoleBindingTools(mcpServer *server.MCPServer, deps *api.Dependencies) {
	listRB := mcp.NewTool("list_varroa_role_bindings",
		mcp.WithDescription("List Varroa RBAC role bindings managed by Varroa. Returns a compact "+
			"summary per binding (name, roleRef, subjectCount, scopeNamespaces, owner, and per-state hive "+
			"federation counts) \u2014 enough to "+
			"survey a fleet and see who is bound to which role and how broadly. A row with owner comes "+
			"from the operator: the reconciler of that TenantAgent, AgentTask, or BroodSchedule writes it. Use "+
			"get_varroa_role_binding for the full resource."),
		mcp.WithBoolean("verbose", mcp.Description("Return full VarroaRoleBinding resources instead "+
			"of summaries. Expensive: full resources carry spec.subjects and the scope "+
			"namespaces list, so a fleet-sized listing can exhaust the context window. Prefer "+
			"get_varroa_role_binding for detail on specific bindings.")),
		withListOutput(varroaRoleBindingListOutputSchema),
	)
	addTool(mcpServer, kindRead, listRB, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if deps.Authorizer == nil {
			return mcp.NewToolResultError("authorizer not configured"), nil
		}
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		if !deps.Authorizer.CanReadRoleBindings(claims) {
			return mcp.NewToolResultError("access denied: missing rolebindings:read permission"), nil
		}
		args := getArgs(req)
		bindings, err := crdstore.List[v1alpha1.VarroaRoleBinding](ctx, deps.Store, "", "")
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("failed to list role bindings: %v", err)), nil
		}
		if verbose, _ := args["verbose"].(bool); verbose {
			return resultJSON(bindings)
		}
		summaries := make([]varroaRoleBindingSummary, 0, len(bindings))
		for _, b := range bindings {
			summaries = append(summaries, summarizeVarroaRoleBinding(b))
		}
		return resultJSON(summaries)
	})

	getRB := mcp.NewTool("get_varroa_role_binding",
		mcp.WithDescription("Get a specific Varroa RBAC role binding by name. status.federation holds one "+
			"entry per hive cluster: state (federated, skipped, or failed), reason, message, and lastTransitionTime."),
		mcp.WithString("name", mcp.Required(), mcp.Description("Binding name")),
	)
	addTool(mcpServer, kindRead, getRB, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if deps.Authorizer == nil {
			return mcp.NewToolResultError("authorizer not configured"), nil
		}
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		if !deps.Authorizer.CanReadRoleBindings(claims) {
			return mcp.NewToolResultError("access denied: missing rolebindings:read permission"), nil
		}
		name := strArg(getArgs(req), "name")
		binding, err := crdstore.Get[v1alpha1.VarroaRoleBinding](ctx, deps.Store, name, "")
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("role binding not found: %v", err)), nil
		}
		return resultJSON(binding)
	})

	createRB := mcp.NewTool("create_varroa_role_binding",
		mcp.WithDescription("Create a new Varroa RBAC role binding"),
		mcp.WithString("name", mcp.Required(), mcp.Description("Binding name (DNS-1123)")),
		mcp.WithString("roleRef", mcp.Required(), mcp.Description("VarroaRole name to bind")),
		mcp.WithArray("subjects", mcp.Required(), mcp.Description("Subject references, e.g. [{\"kind\":\"User\",\"name\":\"alice\"}]")),
		mcp.WithObject("scope", mcp.Description("Scope restrictions: namespaces, controllerSelector, or tenants "+
			"(e.g. [{\"name\":\"tenant-a\",\"jobs\":[\"release/*\"]}]). A scope names one dimension: tenants "+
			"never combines with namespaces or controllerSelector. controllerSelector is a Kubernetes label "+
			"selector with matchLabels and matchExpressions, e.g. {\"matchExpressions\":[{\"key\":\"env\","+
			"\"operator\":\"In\",\"values\":[\"prod\"]}]}.")),
	)
	addTool(mcpServer, kindCreateStrict, createRB, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if deps.Authorizer == nil {
			return mcp.NewToolResultError("authorizer not configured"), nil
		}
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		if !deps.Authorizer.CanCreateRoleBinding(claims) {
			return mcp.NewToolResultError("access denied: missing rolebindings:create permission"), nil
		}
		args := getArgs(req)
		scope, err := buildBindingScope(args["scope"])
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		binding := &v1alpha1.VarroaRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: strArg(args, "name")},
			Spec: v1alpha1.VarroaRoleBindingSpec{
				RoleRef:  strArg(args, "roleRef"),
				Subjects: buildSubjectRefs(args["subjects"]),
				Scope:    scope,
			},
		}
		if err := crdstore.Create[v1alpha1.VarroaRoleBinding](ctx, deps.Store, binding); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return mcp.NewToolResultError(fmt.Sprintf("role binding %s already exists; use update_varroa_role_binding to change it", strArg(args, "name"))), nil
			}
			return mcp.NewToolResultError(fmt.Sprintf("failed to create role binding: %v", err)), nil
		}
		emitActivity(ctx, deps, claims, api.AccessActivityEvent(api.AccessVarroaRoleBinding, api.AccessCreated, strArg(args, "name")))
		return resultJSON(binding)
	})

	updateRB := mcp.NewTool("update_varroa_role_binding",
		mcp.WithDescription("Update an existing Varroa RBAC role binding. When another writer changes the object during the call, the tool reads it again and merges again, up to three times."),
		mcp.WithString("name", mcp.Required(), mcp.Description("Binding name")),
		mcp.WithString("roleRef", mcp.Description("VarroaRole name to bind")),
		mcp.WithArray("subjects", mcp.Description("Subject references")),
		mcp.WithObject("scope", mcp.Description("Scope restrictions: namespaces, controllerSelector, or tenants. "+
			"controllerSelector is a Kubernetes label selector with matchLabels and matchExpressions. "+
			"This argument replaces the stored scope as a whole. To change one scope field, send the "+
			"spec.scope of get_varroa_role_binding with that field changed. Omit the argument to keep the stored scope. "+
			"This tool never removes a stored scope; to make a binding cluster-wide, use the Kubernetes API or kubectl.")),
	)
	addTool(mcpServer, kindUpdate, updateRB, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if deps.Authorizer == nil {
			return mcp.NewToolResultError("authorizer not configured"), nil
		}
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		args := getArgs(req)
		name := strArg(args, "name")
		if !deps.Authorizer.CanUpdateRoleBinding(claims) {
			return mcp.NewToolResultError("access denied: missing rolebindings:update permission"), nil
		}
		existing, res := updateLocal[v1alpha1.VarroaRoleBinding](ctx, deps.Store, name, "", func(obj *v1alpha1.VarroaRoleBinding) error {
			if v := strArg(args, "roleRef"); v != "" {
				obj.Spec.RoleRef = v
			}
			if subs := buildSubjectRefs(args["subjects"]); subs != nil {
				obj.Spec.Subjects = subs
			}
			scope, err := buildBindingScope(args["scope"])
			if err != nil {
				return err
			}
			if scope != nil {
				obj.Spec.Scope = scope
			}
			return nil
		}, updateTexts{
			tool:     "update_varroa_role_binding",
			object:   "role binding " + name,
			notFound: "role binding not found",
			failed:   "failed to update role binding",
		})
		if res != nil {
			return res, nil
		}
		emitActivity(ctx, deps, claims, api.AccessActivityEvent(api.AccessVarroaRoleBinding, api.AccessUpdated, name))
		return resultJSON(existing)
	})

	deleteRB := mcp.NewTool("delete_varroa_role_binding",
		mcp.WithDescription("Delete a Varroa RBAC role binding"),
		mcp.WithString("name", mcp.Required(), mcp.Description("Binding name")),
	)
	addTool(mcpServer, kindDelete, deleteRB, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if deps.Authorizer == nil {
			return mcp.NewToolResultError("authorizer not configured"), nil
		}
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		name := strArg(getArgs(req), "name")
		if !deps.Authorizer.CanDeleteRoleBinding(claims) {
			return mcp.NewToolResultError("access denied: missing rolebindings:delete permission"), nil
		}
		if err := crdstore.DeleteExisting[v1alpha1.VarroaRoleBinding](ctx, deps.Store, name, ""); err != nil {
			if apierrors.IsNotFound(err) {
				return mcp.NewToolResultError("role binding " + name + " not found"), nil
			}
			return mcp.NewToolResultError(fmt.Sprintf("failed to delete role binding: %v", err)), nil
		}
		emitActivity(ctx, deps, claims, api.AccessActivityEvent(api.AccessVarroaRoleBinding, api.AccessDeleted, name))
		return mcp.NewToolResultText("role binding " + name + " deleted"), nil
	})
}

// buildBindingScope parses a "scope" argument into a VarroaRoleBindingScope.
//
// The CRD's tenants and jobs fields carry "omitempty", and the crdstore
// conversion to unstructured drops an empty-but-present slice the same way
// encoding/json does. A present-and-empty "tenants" or "jobs" list would
// therefore reach the apiserver as an absent field instead of the
// unrestricted-or-rejected shape the caller wrote, so this function rejects
// those shapes locally before the request is built. The CEL rules on
// api/v1alpha1.VarroaRoleBindingScope remain the server-side guard for the
// direct Kubernetes path.
//
// controllerSelector goes through buildLabelSelector, which keeps every
// matchLabels and matchExpressions term. A selector that loses its terms
// matches every controller, so a lossy parse widens the binding. An unknown
// top-level scope key is refused for the same reason: a dropped key can
// widen the binding.
func buildBindingScope(raw interface{}) (*v1alpha1.VarroaRoleBindingScope, error) {
	return parseBindingScope(raw, varroaScopeArg)
}

// scopeArg names a binding scope argument and the dimensions that it takes.
type scopeArg struct {
	name    string // the argument name in error texts, for example "scope"
	tenants bool   // the argument takes a tenants dimension
}

var (
	varroaScopeArg            = scopeArg{name: "scope", tenants: true}
	jenkinsControllerScopeArg = scopeArg{name: "controllerScope"}
)

func (a scopeArg) dims() string {
	if a.tenants {
		return "namespaces, controllerSelector, or tenants"
	}
	return "namespaces or controllerSelector"
}

func (a scopeArg) keys() string {
	if a.tenants {
		return "namespaces, controllerSelector, tenants"
	}
	return "namespaces, controllerSelector"
}

// parseBindingScope parses a scope argument named a.name. The texts name the
// argument, so one parser serves "scope" and "controllerScope".
func parseBindingScope(raw interface{}, a scopeArg) (*v1alpha1.VarroaRoleBindingScope, error) {
	if raw == nil {
		return nil, nil
	}
	m, ok := raw.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("invalid %s: %s must be an object naming %s", a.name, a.name, a.dims())
	}
	// An empty scope matches every controller. The text must not call it
	// cluster-wide, because an empty VarroaRoleBinding scope grants no
	// cluster-scoped resource.
	if len(m) == 0 {
		return nil, fmt.Errorf("invalid %s: an empty %s names no dimension and matches every controller; name %s, or omit %s", a.name, a.name, a.dims(), a.name)
	}
	for key := range m {
		switch {
		case key == "namespaces", key == "controllerSelector":
		case key == "tenants" && a.tenants:
		case key == "tenants":
			return nil, fmt.Errorf("invalid %s: a Jenkins role binding has no tenant meaning; name %s", a.name, a.dims())
		default:
			return nil, fmt.Errorf("invalid %s: unknown %s key %q; allowed keys are %s", a.name, a.name, key, a.keys())
		}
	}
	var namespaces []string
	if nsRaw, present := m["namespaces"]; present {
		nsArr, ok := nsRaw.([]interface{})
		if !ok {
			return nil, fmt.Errorf("invalid %s: %s.namespaces must be a list of strings", a.name, a.name)
		}
		if len(nsArr) == 0 {
			return nil, fmt.Errorf("invalid %s: %s.namespaces is empty and sets no namespace limit; name one namespace or omit the key", a.name, a.name)
		}
		for i, ns := range nsArr {
			if _, ok := ns.(string); !ok {
				return nil, fmt.Errorf("invalid %s: %s.namespaces[%d] must be a string", a.name, a.name, i)
			}
		}
		namespaces = strSliceAny(nsRaw)
	}
	var tenants []v1alpha1.TenantScope
	if tenantsRaw, present := m["tenants"]; present {
		var err error
		tenants, err = buildTenantScopes(tenantsRaw)
		if err != nil {
			return nil, err
		}
	}
	scope := &v1alpha1.VarroaRoleBindingScope{
		Namespaces: namespaces,
		Tenants:    tenants,
	}
	if csRaw, present := m["controllerSelector"]; present {
		sel, err := buildLabelSelector(csRaw, a.name)
		if err != nil {
			return nil, err
		}
		// An empty selector matches every controller. The VarroaRoleBinding
		// CRD refuses it, so the parser refuses it first with a clearer message.
		if len(sel.MatchLabels) == 0 && len(sel.MatchExpressions) == 0 {
			return nil, fmt.Errorf("invalid %s: %s.controllerSelector is empty and sets no label limit; name one label or expression, or omit the key", a.name, a.name)
		}
		scope.ControllerSelector = sel
	}
	return scope, nil
}

// buildLabelSelector parses a "controllerSelector" term of the argument arg
// into a metav1.LabelSelector with its matchLabels and matchExpressions. A
// dropped term widens the selector, so the decode refuses an unknown key and a
// value of the wrong type. metav1.LabelSelectorAsSelector then refuses a
// selector that the resolver cannot evaluate.
func buildLabelSelector(raw interface{}, arg string) (*metav1.LabelSelector, error) {
	if _, ok := raw.(map[string]interface{}); !ok {
		return nil, fmt.Errorf("invalid %s: %s.controllerSelector must be an object", arg, arg)
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid %s: %s.controllerSelector: %w", arg, arg, err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	sel := &metav1.LabelSelector{}
	if err := dec.Decode(sel); err != nil {
		return nil, fmt.Errorf("invalid %s: %s.controllerSelector: %w", arg, arg, err)
	}
	if _, err := metav1.LabelSelectorAsSelector(sel); err != nil {
		return nil, fmt.Errorf("invalid %s: %s.controllerSelector: %w", arg, arg, err)
	}
	return sel, nil
}

// buildTenantScopes parses a "tenants" argument: a list of objects each
// holding a required "name" and an optional "jobs" list of folder-relative
// globs. It rejects, with an error naming the violated rule, the shapes that
// buildBindingScope's omitempty round trip would otherwise turn into a
// broader-than-written grant: a present-and-empty tenants list, a tenant
// entry that is not an object, an entry with an empty name, a
// present-and-empty jobs list, and a "tenants" value that is not a list at
// all — that last shape must reject too, or a non-array "tenants" silently
// parses as no tenant restriction, which scopeMatches (internal/rbac)
// reads as a scope that matches every controller.
func buildTenantScopes(raw interface{}) ([]v1alpha1.TenantScope, error) {
	arr, ok := raw.([]interface{})
	if !ok {
		return nil, fmt.Errorf("invalid scope: scope.tenants must be a list")
	}
	if len(arr) == 0 {
		return nil, fmt.Errorf("invalid scope: a scope that names no tenant grants nothing")
	}
	tenants := make([]v1alpha1.TenantScope, 0, len(arr))
	for i, t := range arr {
		m, ok := t.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("invalid scope: scope.tenants[%d]: a tenant entry must be an object", i)
		}
		name := strVal(m, "name")
		if name == "" {
			return nil, fmt.Errorf("invalid scope: a grant that names no tenant grants nothing")
		}
		var jobs []string
		if jobsRaw, present := m["jobs"]; present {
			jobsArr, _ := jobsRaw.([]interface{})
			if len(jobsArr) == 0 {
				return nil, fmt.Errorf("invalid scope: a grant that matches nothing reads as an oversight")
			}
			jobs = strSliceAny(jobsRaw)
		}
		tenants = append(tenants, v1alpha1.TenantScope{
			Name: name,
			Jobs: jobs,
		})
	}
	return tenants, nil
}

// varroaRoleBindingSummary is the default projection for
// list_varroa_role_bindings.
//
// The cost is spec.subjects[] — one live binding carries five subjects — plus
// the scope namespaces list. The counts carry the same operational signal
// ("who is bound here, how many, how broadly") and the detail is one
// get_varroa_role_binding away. VarroaRoleBinding is cluster-scoped
// (kubebuilder scope=Cluster), so the summary carries no namespace. The three
// hive counts tally status.federation by state, so a caller finds a binding
// that failed on a hive without a get per binding.
type varroaRoleBindingSummary struct {
	Name            string                  `json:"name"`
	RoleRef         string                  `json:"roleRef,omitempty"`
	SubjectCount    int                     `json:"subjectCount"`
	ScopeNamespaces int                     `json:"scopeNamespaces"`
	Owner           *varroaRoleBindingOwner `json:"owner,omitempty"`
	HivesFederated  int                     `json:"hivesFederated"`
	HivesSkipped    int                     `json:"hivesSkipped"`
	HivesFailed     int                     `json:"hivesFailed"`
}

// varroaRoleBindingOwner names the object whose reconciler writes a binding.
type varroaRoleBindingOwner struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

func summarizeVarroaRoleBinding(vrb *v1alpha1.VarroaRoleBinding) varroaRoleBindingSummary {
	if vrb == nil {
		return varroaRoleBindingSummary{}
	}
	s := varroaRoleBindingSummary{
		Name:         vrb.Name,
		RoleRef:      vrb.Spec.RoleRef,
		SubjectCount: len(vrb.Spec.Subjects),
	}
	// Scope is optional: nil means a cluster-wide binding. Guard before
	// dereference — an unguarded len(r.Spec.Scope.Namespaces) panics on
	// every cluster-wide binding, taking the whole listing down with it.
	if vrb.Spec.Scope != nil {
		s.ScopeNamespaces = len(vrb.Spec.Scope.Namespaces)
	}
	for _, entry := range vrb.Status.Federation {
		switch entry.State {
		case v1alpha1.BindingFederated:
			s.HivesFederated++
		case v1alpha1.BindingSkipped:
			s.HivesSkipped++
		case v1alpha1.BindingFailed:
			s.HivesFailed++
		}
	}
	if o, ok := v1alpha1.VarroaRoleBindingOwner(vrb); ok {
		s.Owner = &varroaRoleBindingOwner{Kind: o.Kind, Namespace: o.Namespace, Name: o.Name}
	}
	return s
}

var varroaRoleBindingListOutputSchema = listOutputSchema("Default summary projection.", []schemaField{
	{Name: "name", Type: "string", Desc: "VarroaRoleBinding name."},
	{Name: "roleRef", Type: "string", Desc: "VarroaRole name this binding grants."},
	{Name: "subjectCount", Type: "integer", Desc: "Number of bound subjects."},
	{Name: "scopeNamespaces", Type: "integer", Desc: "Number of namespaces the binding names; 0 means no namespace limit. A controllerSelector or tenants entry can still narrow the binding."},
	{Name: "owner", Type: "object", Desc: "The object whose reconciler writes this binding: kind (TenantAgent, AgentTask, or BroodSchedule), namespace, and name. Absent for every other binding."},
	{Name: "hivesFederated", Type: "integer", Desc: "Number of hive clusters that hold the binding's federated Jenkins grant."},
	{Name: "hivesSkipped", Type: "integer", Desc: "Number of hive clusters where federation skips the binding on purpose."},
	{Name: "hivesFailed", Type: "integer", Desc: "Number of hive clusters where federation of the binding failed. get_varroa_role_binding gives the reason in status.federation."},
})
