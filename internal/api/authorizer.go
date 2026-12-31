package api

import (
	"slices"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/rbac"
)

// Authorizer wraps the RBAC resolver to provide Can* authorization methods
// for BFF API handlers.
type Authorizer struct {
	resolver    *rbac.Resolver
	defaultRead bool
	// memberClock answers the creation time of a Tenant with no local
	// object (tenantCreatedAt). Nil applies no fence to such a Tenant.
	memberClock MemberTenantClock
}

// NewAuthorizer creates an Authorizer.
func NewAuthorizer(resolver *rbac.Resolver, defaultRead bool) *Authorizer {
	return &Authorizer{resolver: resolver, defaultRead: defaultRead}
}

// effective returns the capability set for the given claims and target.
// If claims is nil, the caller is unauthenticated.
func (a *Authorizer) effective(claims *auth.Claims, target rbac.ControllerTarget) rbac.APICapabilitySet {
	if claims == nil {
		if a.defaultRead {
			return rbac.APICapabilitySet{"controllers": {"read": true}}
		}
		return rbac.APICapabilitySet{}
	}
	return a.resolver.EffectiveControllerCapabilities(claims, target)
}

// LocalTarget returns the check target of a controller of the BFF's own
// cluster. Use it only on a path that serves the local cluster alone.
func (a *Authorizer) LocalTarget(namespace, name string) rbac.ControllerTarget {
	return a.resolver.LocalControllerTarget(namespace, name)
}

// hasVerb checks if a resource+verb combination is allowed in the capability set.
// Wildcards are supported: "*" resource or "*" verb grants all.
func hasVerb(caps rbac.APICapabilitySet, resource, verb string) bool {
	if caps["*"] != nil && (caps["*"]["*"] || caps["*"][verb]) {
		return true
	}
	if caps[resource] != nil && (caps[resource]["*"] || caps[resource][verb]) {
		return true
	}
	return false
}

// CanReadController checks if the caller can read a specific controller.
// target names the controller and the cluster whose labels a selector reads.
func (a *Authorizer) CanReadController(claims *auth.Claims, target rbac.ControllerTarget) bool {
	return hasVerb(a.effective(claims, target), "controllers", "read")
}

// CanCreateController checks if the caller can create a controller. A new
// controller has no labels, so a controllerSelector binding never grants
// create.
func (a *Authorizer) CanCreateController(claims *auth.Claims, namespace, name string) bool {
	if claims == nil {
		return false
	}
	target := rbac.ControllerTarget{Namespace: namespace, Name: name}
	return hasVerb(a.resolver.EffectiveControllerCapabilities(claims, target), "controllers", "create")
}

// IsAdmin reports whether the caller holds full administrative access, i.e. the
// wildcard "*" verb on the wildcard "*" resource. This is the capability of the
// built-in varroa:admin role and is the gate for the admin-only Settings hub
// sections (Users, Groups, Identity, Built-in roles). Note this is strictly
// narrower than CanCreateController, which the operator role also satisfies.
func (a *Authorizer) IsAdmin(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	caps := a.globalEffective(claims)
	return caps["*"] != nil && caps["*"]["*"]
}

// CanUpdateController checks if the caller can update a controller.
func (a *Authorizer) CanUpdateController(claims *auth.Claims, target rbac.ControllerTarget) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.resolver.EffectiveControllerCapabilities(claims, target), "controllers", "update")
}

// CanDeleteController checks if the caller can delete a controller.
func (a *Authorizer) CanDeleteController(claims *auth.Claims, target rbac.ControllerTarget) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.resolver.EffectiveControllerCapabilities(claims, target), "controllers", "delete")
}

// CanApproveRestart checks if the caller can approve a restart on a controller.
func (a *Authorizer) CanApproveRestart(claims *auth.Claims, target rbac.ControllerTarget) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.resolver.EffectiveControllerCapabilities(claims, target), "controllers", "approve-restart")
}

// CanApproveDeletion checks if the caller can approve an item deletion on a controller.
func (a *Authorizer) CanApproveDeletion(claims *auth.Claims, target rbac.ControllerTarget) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.resolver.EffectiveControllerCapabilities(claims, target), "controllers", "approve-deletion")
}

// CanBreakGlass checks if the caller can request a break-glass grant on a controller.
// The verb is distinct from every other controllers verb: it grants and is granted
// independently of approve-restart, approve-deletion, and every other action.
func (a *Authorizer) CanBreakGlass(claims *auth.Claims, target rbac.ControllerTarget) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.resolver.EffectiveControllerCapabilities(claims, target), "controllers", "break-glass")
}

// CanManageController checks if the caller can manage a controller (power, restart, reprovision, ingress).
func (a *Authorizer) CanManageController(claims *auth.Claims, target rbac.ControllerTarget) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.resolver.EffectiveControllerCapabilities(claims, target), "controllers", "manage")
}

// CanReadRoles checks if the caller can read VarroaRoles.
func (a *Authorizer) CanReadRoles(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "roles", "read")
}

// CanCreateRole checks if the caller can create VarroaRoles.
func (a *Authorizer) CanCreateRole(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "roles", "create")
}

// CanUpdateRole checks if the caller can update VarroaRoles.
func (a *Authorizer) CanUpdateRole(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "roles", "update")
}

// CanDeleteRole checks if the caller can delete VarroaRoles.
func (a *Authorizer) CanDeleteRole(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "roles", "delete")
}

// CanReadRoleBindings checks if the caller can read VarroaRoleBindings.
func (a *Authorizer) CanReadRoleBindings(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "rolebindings", "read")
}

// CanCreateRoleBinding checks if the caller can create VarroaRoleBindings.
func (a *Authorizer) CanCreateRoleBinding(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "rolebindings", "create")
}

// CanUpdateRoleBinding checks if the caller can update VarroaRoleBindings.
func (a *Authorizer) CanUpdateRoleBinding(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "rolebindings", "update")
}

// CanDeleteRoleBinding checks if the caller can delete VarroaRoleBindings.
func (a *Authorizer) CanDeleteRoleBinding(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "rolebindings", "delete")
}

// CanReadJenkinsRoles checks if the caller can read JenkinsRoles.
func (a *Authorizer) CanReadJenkinsRoles(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "jenkinsroles", "read")
}

// CanCreateJenkinsRole checks if the caller can create JenkinsRoles.
func (a *Authorizer) CanCreateJenkinsRole(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "jenkinsroles", "create")
}

// CanUpdateJenkinsRole checks if the caller can update JenkinsRoles.
func (a *Authorizer) CanUpdateJenkinsRole(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "jenkinsroles", "update")
}

// CanDeleteJenkinsRole checks if the caller can delete JenkinsRoles.
func (a *Authorizer) CanDeleteJenkinsRole(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "jenkinsroles", "delete")
}

// CanReadJenkinsRoleBindings checks if the caller can read JenkinsRoleBindings.
func (a *Authorizer) CanReadJenkinsRoleBindings(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "jenkinsrolebindings", "read")
}

// CanCreateJenkinsRoleBinding checks if the caller can create JenkinsRoleBindings.
func (a *Authorizer) CanCreateJenkinsRoleBinding(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "jenkinsrolebindings", "create")
}

// CanUpdateJenkinsRoleBinding checks if the caller can update JenkinsRoleBindings.
func (a *Authorizer) CanUpdateJenkinsRoleBinding(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "jenkinsrolebindings", "update")
}

// CanDeleteJenkinsRoleBinding checks if the caller can delete JenkinsRoleBindings.
func (a *Authorizer) CanDeleteJenkinsRoleBinding(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "jenkinsrolebindings", "delete")
}

// CanUpdateProvisioningDefaults checks if the caller can update ProvisioningDefaults.
func (a *Authorizer) CanUpdateProvisioningDefaults(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "provisioningdefaults", "update")
}

// CanUploadPlugin checks if the caller can push a plugin artifact into the
// update center. `updatecenter` is cluster-scoped (the UpdateCenter CR is a
// cluster singleton), so globalEffective — not clusterEffective or effective —
// is correct.
func (a *Authorizer) CanUploadPlugin(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "updatecenter", "upload")
}

// CanCreateVersionProfile checks if the caller can create JenkinsVersionProfiles.
func (a *Authorizer) CanCreateVersionProfile(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "version-profiles", "create")
}

// CanUpdateVersionProfile checks if the caller can update JenkinsVersionProfiles.
func (a *Authorizer) CanUpdateVersionProfile(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "version-profiles", "update")
}

// CanDeleteVersionProfile checks if the caller can delete JenkinsVersionProfiles.
func (a *Authorizer) CanDeleteVersionProfile(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "version-profiles", "delete")
}

// CanReadRunners checks if the caller can read Runners. Runner is
// cluster-scoped, so the check honors only cluster-wide (nil-scope)
// bindings, matching CanReadJenkinsRoles.
func (a *Authorizer) CanReadRunners(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "runners", "read")
}

// CanCreateRunners checks if the caller can create Runners.
func (a *Authorizer) CanCreateRunners(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "runners", "create")
}

// CanUpdateRunners checks if the caller can update Runners.
func (a *Authorizer) CanUpdateRunners(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "runners", "update")
}

// CanDeleteRunners checks if the caller can delete Runners.
func (a *Authorizer) CanDeleteRunners(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "runners", "delete")
}

// CanReadCellPools checks if the caller can read CellPools. CellPool is
// cluster-scoped, so the decision reads the cluster-wide partition only.
func (a *Authorizer) CanReadCellPools(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "cellpools", "read")
}

// CanUpdateCellPools checks if the caller can scale a CellPool. CellPool is
// cluster-scoped, so the decision reads the cluster-wide partition only.
func (a *Authorizer) CanUpdateCellPools(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "cellpools", "update")
}

// CanReadFleetLocks checks if the caller can read the fleet-wide lock
// list. varroa.fleet_locks is a Postgres table and not a CRD, and the
// decision takes the cluster-wide partition anyway: one fleet-wide read
// discloses every tenant's lock names and job paths at once, which is
// the disclosure CanReadCellPools guards against.
func (a *Authorizer) CanReadFleetLocks(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "fleetlocks", "read")
}

// CanReleaseFleetLocks checks if the caller can force-release a releasing
// fleet lock. The release can reach any tenant's lock, so the decision
// takes the cluster-wide partition, as CanReadFleetLocks does.
func (a *Authorizer) CanReleaseFleetLocks(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "fleetlocks", "release")
}

// CanUseAssistant checks if the caller may open the assistant and send it
// messages. The assistant is one cluster-wide surface, so the decision reads
// only the cluster-wide grant, as CanReadFleetLocks does.
func (a *Authorizer) CanUseAssistant(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "assistant", "use")
}

// CanGrantUnattended reports whether the caller may enable unattended writes
// on a Tenant agent. The decision reads the cluster-wide grant only.
func (a *Authorizer) CanGrantUnattended(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "tenantagents", "unattended")
}

// CanGrantTaskUnattended reports whether the caller may grant unattended
// writes to an agent task. AgentTask is a namespaced kind, but the decision
// reads the cluster-wide grant only, as CanGrantUnattended does.
func (a *Authorizer) CanGrantTaskUnattended(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "agenttasks", "unattended")
}

// CanReadAgentSessions reports whether the caller may read every Tenant agent
// session. The decision reads the cluster-wide grant only.
func (a *Authorizer) CanReadAgentSessions(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "agentsessions", "read")
}

// CanAdminAssistant checks if the caller may change the assistant's global
// settings, and read every session. Approving a write needs only the owner check.
// The decision reads the cluster-wide grant only.
func (a *Authorizer) CanAdminAssistant(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.globalEffective(claims), "assistant", "admin")
}

// CanReadCatalogSources checks if the caller can read CatalogSources.
func (a *Authorizer) CanReadCatalogSources(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.resolver.EffectiveAPICapabilities(claims, "", ""), "catalogsources", "read")
}

// CanManageCatalogSourcesInNamespace checks the CatalogSource write capability
// against a specific target namespace, so a namespace-scoped binding cannot act
// on (or publish into) another tenant's namespace when the namespace comes from
// the request. Mirrors CanWriteComposedBundlesInNamespace.
func (a *Authorizer) CanManageCatalogSourcesInNamespace(claims *auth.Claims, verb, namespace string) bool {
	if claims == nil {
		return false
	}
	// An empty namespace must deny, not fall through: EffectiveAPICapabilities
	// skips scope filtering entirely when both namespace and controllerName are
	// empty (the /me/permissions introspection path), which would let a
	// namespace-scoped binding pass this write gate. Callers that accept the
	// namespace from request input (MCP tools, query params) can reach here
	// with "".
	if namespace == "" {
		return false
	}
	return hasVerb(a.resolver.EffectiveAPICapabilities(claims, namespace, ""), "catalogsources", verb)
}

// CanReadCatalogItems checks if the caller can read CatalogItems.
func (a *Authorizer) CanReadCatalogItems(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.resolver.EffectiveAPICapabilities(claims, "", ""), "catalogitems", "read")
}

// CanReadComposedBundles checks if the caller can read ComposedBundles.
func (a *Authorizer) CanReadComposedBundles(claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return hasVerb(a.resolver.EffectiveAPICapabilities(claims, "", ""), "composedbundles", "read")
}

// CanReadConfigInNamespace reports whether the caller may read one
// namespaced config object. resource is catalogitems, catalogsources, or
// composedbundles. A caller reads an object in a namespace where a binding
// grants the read verb. A caller with the read verb in any scope also reads
// the operator namespace, because an unqualified itemRef resolves there.
// An empty namespace denies.
func (a *Authorizer) CanReadConfigInNamespace(claims *auth.Claims, resource, namespace, operatorNamespace string) bool {
	if claims == nil || namespace == "" {
		return false
	}
	if operatorNamespace != "" && namespace == operatorNamespace &&
		hasVerb(a.resolver.EffectiveAPICapabilities(claims, "", ""), resource, "read") {
		return true
	}
	return hasVerb(a.resolver.EffectiveAPICapabilities(claims, namespace, ""), resource, "read")
}

// ConfigReadFilter returns a predicate that applies CanReadConfigInNamespace
// and caches each namespace's answer for one list call.
func (a *Authorizer) ConfigReadFilter(claims *auth.Claims, resource, operatorNamespace string) func(namespace string) bool {
	seen := map[string]bool{}
	return func(ns string) bool {
		if v, ok := seen[ns]; ok {
			return v
		}
		v := a.CanReadConfigInNamespace(claims, resource, ns, operatorNamespace)
		seen[ns] = v
		return v
	}
}

// CanWriteComposedBundlesInNamespace checks the ComposedBundle write capability
// against a specific target namespace, so a namespace-scoped binding cannot act
// on (or resolve secrets/catalog items in) another tenant's namespace when the
// namespace comes from the request.
func (a *Authorizer) CanWriteComposedBundlesInNamespace(claims *auth.Claims, verb, namespace string) bool {
	if claims == nil {
		return false
	}
	// An empty namespace must deny for the same reason as
	// CanManageCatalogSourcesInNamespace: an empty scope passes every binding.
	if namespace == "" {
		return false
	}
	return hasVerb(a.resolver.EffectiveAPICapabilities(claims, namespace, ""), "composedbundles", verb)
}

// clusterEffective returns the capability set from cluster-wide (nil-scope)
// bindings only. Mirrors the effective() pattern but uses
// EffectiveClusterAPICapabilities instead of EffectiveAPICapabilities.
func (a *Authorizer) clusterEffective(claims *auth.Claims) rbac.APICapabilitySet {
	if claims == nil {
		if a.defaultRead {
			return rbac.APICapabilitySet{"controllers": {"read": true}}
		}
		return rbac.APICapabilitySet{}
	}
	return a.resolver.EffectiveClusterAPICapabilities(claims)
}

// globalEffective returns the caller's capabilities from cluster-wide (nil-scope)
// bindings only, via the scope-partitioned resolver. It gates
// cluster-scoped Varroa resources (roles, rolebindings, jenkinsroles,
// jenkinsrolebindings, provisioningdefaults, and the admin wildcard) so a
// namespace-scoped binding cannot satisfy them cluster-wide.
func (a *Authorizer) globalEffective(claims *auth.Claims) rbac.APICapabilitySet {
	return a.resolver.EffectivePermissionScopes(claims).Global
}

// CanReadGlobalActivity reports whether the caller may read Varroa-global activity
// events (events with no controller scope). True only for callers holding a
// cluster-wide (nil-scope) binding that grants controllers:read; admins qualify
// via the wildcard. Honors defaultRead for nil claims.
func (a *Authorizer) CanReadGlobalActivity(claims *auth.Claims) bool {
	return hasVerb(a.clusterEffective(claims), "controllers", "read")
}

// CanReadActivityEvent reports whether the caller may see a single activity
// event. An event with a tenant is readable through canReadTenantEvent, in
// addition to the two rules below. A controller event gates on
// CanReadController. Only an event of localCluster, or an event with no
// cluster, reads the BFF informer labels. An event of another cluster has no
// labels, so a selector binding never admits it. A global event gates on
// CanReadGlobalActivity.
func (a *Authorizer) CanReadActivityEvent(claims *auth.Claims, e activity.Event, localCluster string) bool {
	if a.canReadTenantEvent(claims, e) {
		return true
	}
	if e.Controller == "" {
		return a.CanReadGlobalActivity(claims)
	}
	target := rbac.ControllerTarget{Namespace: e.Namespace, Name: e.Controller}
	if e.Cluster == "" || e.Cluster == localCluster {
		target = a.LocalTarget(e.Namespace, e.Controller)
	}
	return a.CanReadController(claims, target)
}

// canReadTenantEvent reports whether a tenant grant admits e. It applies the
// run read rule (CanReadRun) to the event's tenant and item path, so the
// event is readable exactly where a run of that tenant and job is readable.
// The tenant must name a pipelines tenant, and the item path must be in the
// tenant folder: a cross-tenant item path denies. An event with no item
// path denies. The cluster of the event is not read, as the run read rule
// does not read it.
//
// An item path equal to the tenant folder names the whole tenant, such as
// a placement move. Such an event needs one pipelines read grant with no
// job glob. A glob such as "*" or "**" matches the empty folder-relative
// path, so the run read rule alone would admit a narrowed grant.
//
// The grants name the tenant only, and a deleted Tenant can come back as a
// new object of the same name with other members. So an event from before
// the fence instant of the present Tenant object (activity.TenantFence, the
// end of its creation second) denies, whatever the grant. The check reads the
// creation time through tenantCreatedAt: the informer, or the member clock
// for a Tenant with no local object. It holds on the live stream too.
//
// The grant decision must run before the fence lookup. The informer store
// never goes back to an older object of a key, so a grant read from a new
// Tenant object then always meets the fence of that object or a newer one.
func (a *Authorizer) canReadTenantEvent(claims *auth.Claims, e activity.Event) bool {
	if e.Tenant == "" || e.ItemPath == "" || activity.PipelinesTenant(e.Tenant) == "" {
		return false
	}
	if a == nil || a.resolver == nil {
		return false
	}
	if !a.tenantEventGranted(claims, e) {
		return false
	}
	if created, ok := a.tenantCreatedAt(e.Tenant); ok && e.Timestamp.Before(activity.TenantFence(created)) {
		return false
	}
	return true
}

// tenantEventGranted reports whether one grant of the caller on the event's
// tenant reads the event's item path. The tenant folder itself needs a
// pipelines read grant with no job glob. Any other path takes the run read
// rule.
func (a *Authorizer) tenantEventGranted(claims *auth.Claims, e activity.Event) bool {
	if e.ItemPath != e.Tenant {
		return a.CanReadRun(claims, RunTenantRow{Tenant: e.Tenant, JobPath: e.ItemPath, CreatedAt: e.Timestamp})
	}
	grants, ok := a.tenantGrants(claims, e.Tenant, e.Tenant)
	if !ok {
		return false
	}
	for _, g := range grants {
		if g.Globs == nil && hasVerb(g.Capabilities, "pipelines", "read") {
			return true
		}
	}
	return false
}

// ActivityScope returns the SQL read scope of the caller's activity reads.
// It starts from activity.ScopeFromPermissions and moves each tenant whose
// read grants all carry job globs into Scope.TenantJobs, with the job-path
// patterns of PipelineReadJobPatterns. It adds Scope.Since, the fence instant
// (activity.TenantFence) of the present Tenant object of each tenant in the
// scope, through tenantCreatedAt. The tenant arms of the SQL then admit only rows
// that CanReadActivityEvent can admit, so the row limit of a read never fills
// with rows that the check refuses. A tenant with no read grant leaves the
// scope. CanReadActivityEvent stays authoritative on every row.
//
// The scope is canonical: tenants are sorted, and the patterns of each
// tenant are sorted and hold each value once. The cursor key is derived from
// the scope, and the resolver returns grants in no fixed order.
func (a *Authorizer) ActivityScope(claims *auth.Claims) activity.Scope {
	return a.activityScope(claims, a.EffectivePermissions(claims))
}

// SecretUseScope returns the SQL read scope of a read that keeps only the newest
// event of each secret name. ActivityScope admits each row for a binding with a
// controller selector, and a newer row that the event check then refuses would
// hide an older row that the caller may read. So this scope leaves out the
// controllers part of such a binding. A caller who reads a cell only through a
// selector therefore sees fewer uses here than events in the feed.
func (a *Authorizer) SecretUseScope(claims *auth.Claims) activity.Scope {
	perms := a.EffectivePermissions(claims)
	perms.Scopes = slices.Clone(perms.Scopes)
	for i := range perms.Scopes {
		if perms.Scopes[i].HasControllerSelector {
			perms.Scopes[i].HasControllerSelector = false
			perms.Scopes[i].Namespaces = nil
		}
	}
	return a.activityScope(claims, perms)
}

// activityScope builds the scope of ActivityScope from perms, the permissions of
// claims or a part of them.
func (a *Authorizer) activityScope(claims *auth.Claims, perms rbac.PermissionScopes) activity.Scope {
	scope := activity.ScopeFromPermissions(perms, a.CanReadGlobalActivity(claims))
	if scope.All {
		return scope
	}
	var names []string
	if scope.AllTenants {
		for _, t := range perms.Tenants {
			names = append(names, t.Tenant)
		}
	} else {
		var whole []string
		var narrowed []activity.TenantJobs
		for _, tenant := range scope.Tenants {
			patterns, ok := a.PipelineReadJobPatterns(claims, TenantRef{Tenant: tenant, Folder: tenant})
			switch {
			case !ok:
				continue
			case patterns == nil:
				whole = append(whole, tenant)
			default:
				slices.Sort(patterns)
				narrowed = append(narrowed, activity.TenantJobs{Tenant: tenant, Patterns: slices.Compact(patterns)})
			}
			names = append(names, tenant)
		}
		scope.Tenants = whole
		scope.TenantJobs = narrowed
	}
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		if created, ok := a.tenantCreatedAt(name); ok {
			scope.Since = append(scope.Since, activity.TenantSince{Tenant: name, At: activity.TenantFence(created)})
		}
	}
	return scope
}

// EffectivePermissions returns the caller's scope-partitioned capabilities for
// /me/permissions. nil claims honor defaultRead in the Global partition.
// Tenants is always a non-nil array, and so is each entry's Jobs.
func (a *Authorizer) EffectivePermissions(claims *auth.Claims) rbac.PermissionScopes {
	perms := a.resolver.EffectivePermissionScopes(claims)
	perms.Tenants = a.resolver.TenantGrants(claims)
	if perms.Tenants == nil {
		perms.Tenants = []rbac.TenantCapabilities{}
	}
	return perms
}

// DeployableNamespaces contains the set of namespaces the caller may deploy
// controllers into, along with a sensible default and degradation indicator.
type DeployableNamespaces struct {
	Namespaces       []string `json:"namespaces"`       // sorted, deduped, never null
	DefaultNamespace string   `json:"defaultNamespace"` // ∈ Namespaces when non-empty, else ""
	AllowFreeform    bool     `json:"allowFreeform"`
	Degraded         bool     `json:"degraded"` // true only when a remote target's inputs were unavailable
}

// DeployableNamespaces computes the caller's create-authorized namespace set.
//
//	managed:        runtime managedNamespaces (nil/empty ⇒ cluster-wide mode)
//	curated:        ProvisioningDefaults.Namespaces (curated hint list; used only in the
//	                unrestricted + cluster-wide cell)
//	curatedDefault: ProvisioningDefaults.DefaultNamespace (already resolved to "varroa" fallback)
func (a *Authorizer) DeployableNamespaces(claims *auth.Claims, managed, curated []string, curatedDefault string) DeployableNamespaces {
	explicit, unrestricted := a.resolver.CreateScopeNamespaces(claims)
	scoped := len(managed) > 0

	var out []string
	allowFreeform := false

	switch {
	case unrestricted && scoped:
		out = dedupeSort(managed)
	case unrestricted && !scoped:
		out = dedupeSort(curated)
		allowFreeform = true
	case !unrestricted && scoped:
		out = dedupeSort(intersect(explicit, managed))
	case !unrestricted && !scoped:
		out = dedupeSort(explicit)
	}

	if out == nil {
		out = []string{}
	}

	def := ""
	if len(out) > 0 {
		if curatedDefault != "" && sliceContains(out, curatedDefault) {
			def = curatedDefault
		} else {
			def = out[0]
		}
	}

	return DeployableNamespaces{
		Namespaces:       out,
		DefaultNamespace: def,
		AllowFreeform:    allowFreeform,
	}
}
