//nolint:nilerr // NewToolResultError encodes errors in the result, not the Go error return
package mcp

import (
	"context"
	"errors"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/auth/identity"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// =============================================================================
// User tools (5) — admin-only
// =============================================================================

// userSummary is the default projection for list_users.
//
// User is namespaced and carries a write-only spec.password plus
// status.credentials.passwordHash. Neither belongs in a listing, and both are
// already stripped by api.SanitizeObject at the resultJSON chokepoint, so the
// summary simply never projects them. LastLogin is the one field with real
// fleet-survey signal beyond identity: a missing lastLogin is how a caller
// spots an account nobody has ever used.
type userSummary struct {
	Name        string `json:"name"`
	Namespace   string `json:"namespace"`
	DisplayName string `json:"displayName,omitempty"`
	Email       string `json:"email,omitempty"`
	LastLogin   string `json:"lastLogin,omitempty"`
}

// summarizeUser projects a User CR down to its summary.
//
// Status.LastLogin is a *metav1.Time and nil for a user who has never logged
// in; the nil guard turns that into an omitted field rather than a JSON null.
// When set it is formatted as RFC3339 UTC, matching summarizeController's
// createdAt.
func summarizeUser(u *v1alpha1.User) userSummary {
	if u == nil {
		return userSummary{}
	}
	lastLogin := ""
	if u.Status.LastLogin != nil {
		lastLogin = u.Status.LastLogin.UTC().Format("2006-01-02T15:04:05Z")
	}
	return userSummary{
		Name:        u.Name,
		Namespace:   u.Namespace,
		DisplayName: u.Spec.DisplayName,
		Email:       u.Spec.Email,
		LastLogin:   lastLogin,
	}
}

var userListOutputSchema = listOutputSchema("Default summary projection.", []schemaField{
	{Name: "name", Type: "string", Desc: "User name."},
	{Name: "namespace", Type: "string", Desc: "User namespace."},
	{Name: "displayName", Type: "string", Desc: "Human-readable display name."},
	{Name: "email", Type: "string", Desc: "Email address."},
	{Name: "lastLogin", Type: "string", Desc: "Most recent login, RFC3339 UTC; absent if the user never logged in."},
})

func registerUserTools(mcpServer *server.MCPServer, deps *api.Dependencies) {
	listU := mcp.NewTool("list_users",
		mcp.WithDescription("List all Varroa users (admin only). Returns a compact "+
			"summary per user (name, namespace, displayName, email, lastLogin) \u2014 enough "+
			"to survey the user base and spot accounts that have never logged in (no "+
			"lastLogin). Use get_user for the full resource."),
		mcp.WithString("namespace", mcp.Description("Optional namespace filter")),
		mcp.WithBoolean("verbose", mcp.Description("Return full User resources instead "+
			"of summaries. Expensive: full resources carry status.credentials, "+
			"status.activeControllers and status.observedGroups, so a fleet-sized listing "+
			"can exhaust the context window. Prefer get_user for detail on specific users.")),
		withListOutput(userListOutputSchema),
	)
	addTool(mcpServer, kindRead, listU, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if deps.Authorizer == nil {
			return mcp.NewToolResultError("authorizer not configured"), nil
		}
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		if !deps.Authorizer.IsAdmin(claims) {
			return mcp.NewToolResultError("access denied: admin only"), nil
		}
		ns := namespaceOrDefault(getArgs(req))
		users, err := crdstore.List[v1alpha1.User](ctx, deps.Store, ns, "")
		if err != nil {
			return mcp.NewToolResultError("failed to list users: " + err.Error()), nil
		}
		if verbose, _ := getArgs(req)["verbose"].(bool); verbose {
			return resultJSON(users)
		}
		summaries := make([]userSummary, 0, len(users))
		for _, u := range users {
			summaries = append(summaries, summarizeUser(u))
		}
		return resultJSON(summaries)
	})

	getU := mcp.NewTool("get_user",
		mcp.WithDescription("Get a specific Varroa user (admin only)"),
		mcp.WithString("namespace", mcp.Required(), mcp.Description("User namespace")),
		mcp.WithString("name", mcp.Required(), mcp.Description("User name")),
	)
	addTool(mcpServer, kindRead, getU, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if deps.Authorizer == nil {
			return mcp.NewToolResultError("authorizer not configured"), nil
		}
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		if !deps.Authorizer.IsAdmin(claims) {
			return mcp.NewToolResultError("access denied: admin only"), nil
		}
		ns, _ := getArgs(req)["namespace"].(string)
		name, _ := getArgs(req)["name"].(string)
		user, err := crdstore.Get[v1alpha1.User](ctx, deps.Store, name, ns)
		if err != nil {
			return mcp.NewToolResultError("user not found: " + err.Error()), nil
		}
		return resultJSON(user)
	})

	createU := mcp.NewTool("create_user",
		mcp.WithDescription("Create a new Varroa local user (admin only, local accounts only). This tool does not set group membership."),
		mcp.WithString("namespace", mcp.Required(), mcp.Description("User namespace. Local users live in the operator namespace; any other value is refused.")),
		mcp.WithString("name", mcp.Required(), mcp.Description("User name")),
		mcp.WithString("email", mcp.Description("Email address")),
		mcp.WithString("displayName", mcp.Description("Display name")),
		mcp.WithString("password", mcp.Required(), mcp.Description("Initial password")),
		mcp.WithString("purpose", mcp.Enum(string(v1alpha1.UserPurposeService), string(v1alpha1.UserPurposeBreakGlass)),
			mcp.Description("Purpose of a local account beside OIDC: service or break-glass. Required when local accounts run beside OIDC.")),
	)
	addTool(mcpServer, kindCreateStrict, createU, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if deps.Authorizer == nil {
			return mcp.NewToolResultError("authorizer not configured"), nil
		}
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		if !deps.Authorizer.IsAdmin(claims) {
			return mcp.NewToolResultError("access denied: admin only"), nil
		}
		if !deps.IdentityConfig.LocalAccountsOn() {
			return mcp.NewToolResultError("user creation is only available with local accounts"), nil
		}
		args := getArgs(req)
		if msg := operatorNamespaceArg(deps, args); msg != "" {
			return mcp.NewToolResultError(msg), nil
		}
		purpose, perr := userPurposeArg(deps, args, true)
		if perr != "" {
			return mcp.NewToolResultError(perr), nil
		}
		password := strArg(args, "password")
		if password == "" {
			return mcp.NewToolResultError("password is required"), nil
		}
		name := strArg(args, "name")
		if err := identity.ValidateLocalUsername(name); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		user := &v1alpha1.User{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: deps.OperatorNamespace,
				Labels: map[string]string{
					v1alpha1.LabelManagedBy: v1alpha1.ManagedByLocal,
				},
			},
			Spec: v1alpha1.UserSpec{
				Email:       strArg(args, "email"),
				DisplayName: strArg(args, "displayName"),
				Password:    password,
				Purpose:     purpose,
			},
		}
		if err := crdstore.Create[v1alpha1.User](ctx, deps.Store, user); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return mcp.NewToolResultError(fmt.Sprintf("user %s/%s already exists; use update_user to change it", user.Namespace, user.Name)), nil
			}
			return mcp.NewToolResultError(fmt.Sprintf("failed to create user: %v", err)), nil
		}
		emitActivity(ctx, deps, claims, api.UserActivityEvent(api.UserCreated, user.Namespace, user.Name))
		return resultJSON(user)
	})

	updateU := mcp.NewTool("update_user",
		mcp.WithDescription("Update an existing Varroa local user (admin only, local accounts only). Local users live in the operator namespace; a User with any other managed-by label is refused."),
		mcp.WithString("namespace", mcp.Required(), mcp.Description("User namespace. Local users live in the operator namespace; any other value is refused.")),
		mcp.WithString("name", mcp.Required(), mcp.Description("User name")),
		mcp.WithString("email", mcp.Description("Email address")),
		mcp.WithString("displayName", mcp.Description("Display name")),
		mcp.WithString("purpose", mcp.Enum(string(v1alpha1.UserPurposeService), string(v1alpha1.UserPurposeBreakGlass)),
			mcp.Description("Purpose of a local account beside OIDC: service or break-glass.")),
	)
	addTool(mcpServer, kindUpdate, updateU, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if deps.Authorizer == nil {
			return mcp.NewToolResultError("authorizer not configured"), nil
		}
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		if !deps.Authorizer.IsAdmin(claims) {
			return mcp.NewToolResultError("access denied: admin only"), nil
		}
		if !deps.IdentityConfig.LocalAccountsOn() {
			return mcp.NewToolResultError("user editing is only available with local accounts"), nil
		}
		args := getArgs(req)
		if msg := operatorNamespaceArg(deps, args); msg != "" {
			return mcp.NewToolResultError(msg), nil
		}
		ns, name := deps.OperatorNamespace, strArg(args, "name")
		// An empty field keeps the stored value, so a partial update leaves
		// the other fields as they are.
		edit := api.LocalUserEdit{Purpose: v1alpha1.UserPurpose(strArg(args, "purpose"))}
		if v := strArg(args, "email"); v != "" {
			edit.Email = &v
		}
		if v := strArg(args, "displayName"); v != "" {
			edit.DisplayName = &v
		}
		u, err := api.UpdateLocalUser(ctx, deps.Store, deps.IdentityConfig, ns, name, edit)
		var pe api.PurposeError
		switch {
		case apierrors.IsNotFound(err):
			return mcp.NewToolResultError(fmt.Sprintf("user not found: %v", err)), nil
		case errors.Is(err, api.ErrNotLocalAccount):
			return mcp.NewToolResultError(api.ErrNotLocalAccount.Error()), nil
		case errors.As(err, &pe):
			return mcp.NewToolResultError(pe.Error()), nil
		case err != nil:
			return mcp.NewToolResultError(fmt.Sprintf("failed to update user: %v", err)), nil
		}
		emitActivity(ctx, deps, claims, api.UserActivityEvent(api.UserUpdated, ns, name))
		return resultJSON(u)
	})

	deleteU := mcp.NewTool("delete_user",
		mcp.WithDescription("Delete a Varroa user, remove it from every role binding and group, and revoke its API keys (admin only). Local users live in the operator namespace; any other namespace is refused."),
		mcp.WithString("namespace", mcp.Required(), mcp.Description("User namespace. Local users live in the operator namespace; any other value is refused.")),
		mcp.WithString("name", mcp.Required(), mcp.Description("User name")),
	)
	addTool(mcpServer, kindDelete, deleteU, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if deps.Authorizer == nil {
			return mcp.NewToolResultError("authorizer not configured"), nil
		}
		claims, err := requireClaims(ctx)
		if err != nil {
			return mcp.NewToolResultError("authentication required"), nil
		}
		if !deps.Authorizer.IsAdmin(claims) {
			return mcp.NewToolResultError("access denied: admin only"), nil
		}
		args := getArgs(req)
		if msg := operatorNamespaceArg(deps, args); msg != "" {
			return mcp.NewToolResultError(msg), nil
		}
		ns, name := deps.OperatorNamespace, strArg(args, "name")
		revoker := api.OAuthUserRevoker(deps.OAuthAdmin)
		if err := api.DeleteUser(ctx, deps.Store, deps.KeyVerifier, revoker, ns, name, deps.IdentityConfig.Mode, api.ActorFrom(claims)); err != nil {
			if errors.Is(err, api.ErrUserNotFound) {
				return mcp.NewToolResultError("user not found"), nil
			}
			return mcp.NewToolResultError("failed to delete user: " + err.Error()), nil
		}
		emitActivity(ctx, deps, claims, api.UserActivityEvent(api.UserDeleted, ns, name))
		return mcp.NewToolResultText("user " + ns + "/" + name + " deleted"), nil
	})
}

// operatorNamespaceArg returns an error message unless the namespace argument
// is empty or the operator namespace. Local users live only in the operator
// namespace, so every user tool acts there.
func operatorNamespaceArg(deps *api.Dependencies, args map[string]any) string {
	if ns := strArg(args, "namespace"); ns != "" && ns != deps.OperatorNamespace {
		return "local users live in the operator namespace " + deps.OperatorNamespace
	}
	return ""
}

// userPurposeArg reads and checks the purpose argument. On create, a local
// account beside OIDC must carry a purpose. It returns an error message, or
// "" when the value is valid.
func userPurposeArg(deps *api.Dependencies, args map[string]any, create bool) (v1alpha1.UserPurpose, string) {
	p := v1alpha1.UserPurpose(strArg(args, "purpose"))
	switch p {
	case v1alpha1.UserPurposeService, v1alpha1.UserPurposeBreakGlass:
		return p, ""
	case "":
		if create && deps.IdentityConfig.LocalAccounts {
			return "", "purpose is required for a local account beside OIDC: service or break-glass"
		}
		return "", ""
	default:
		return "", "purpose must be service or break-glass"
	}
}
