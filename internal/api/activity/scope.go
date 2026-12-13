package activity

import (
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/rbac"
)

// Scope is a superset of what the caller may read from persisted activity
// history. The per-event predicate (Authorizer.CanReadActivityEvent) stays
// authoritative, so a Scope wider than the caller's real grant cannot
// disclose a row: it only narrows what a SQL reader has to scan.
type Scope struct {
	All        bool     // no row restriction; every controller and every global event
	Global     bool     // rows with an empty controller are admitted
	Namespaces []string // rows in these namespaces are admitted
	// Tenants admits the rows whose tenant is in the list. It is sorted and
	// holds each name once, so the cursor key of one caller stays stable.
	Tenants []string
	// AllTenants admits every row that names a tenant. A cluster-wide
	// pipelines read grant sets it, and Tenants is then empty.
	AllTenants bool
	// TenantJobs admits a row of a tenant whose read grants all carry job
	// globs, only when the row's item path matches one of its patterns and
	// is not the tenant folder itself. ScopeFromPermissions never sets it.
	// Authorizer.ActivityScope moves such a tenant out of Tenants and into
	// this list.
	TenantJobs []TenantJobs
	// Since holds, for each tenant with a present Tenant object, the fence
	// instant of that object (TenantFence). No tenant arm admits a row of
	// such a tenant from before that instant, because the row can belong to
	// an older object of the same name. ScopeFromPermissions never sets it.
	Since []TenantSince
}

// TenantSince names one tenant and the fence instant of its present Tenant
// object.
type TenantSince struct {
	Tenant string
	At     time.Time
}

// TenantFence returns the fence instant of a Tenant object created at
// created: the end of its creation second. Kubernetes stores a creation time
// in whole seconds, so an older object of the same name can record an event
// later in that same second. A tenant reader therefore reads no event of the
// first second of the object. The event check, Scope.Since, and so the SQL
// arm all use this one value.
func TenantFence(created time.Time) time.Time {
	return created.Truncate(time.Second).Add(time.Second)
}

// TenantJobs names one tenant and the anchored regular expressions over the
// full job path that its read grants admit. The patterns come from
// Authorizer.PipelineReadJobPatterns, so Go and Postgres read them the same
// way.
type TenantJobs struct {
	Tenant   string
	Patterns []string
}

// Admits reports whether e falls inside scope. It is the Go form of the SQL
// clause that a reader pushes down for a non-All scope: the namespace arm,
// the global arm, and the tenant arms. A tenant arm admits a row only when
// tenantRowReadable holds for it. The tenant arms are Tenants, AllTenants,
// and TenantJobs, whose pattern must match the item path.
func (s Scope) Admits(e Event) bool {
	if s.All {
		return true
	}
	if s.Global && e.Controller == "" {
		return true
	}
	if slices.Contains(s.Namespaces, e.Namespace) {
		return true
	}
	if !s.tenantRowReadable(e) {
		return false
	}
	if s.AllTenants || slices.Contains(s.Tenants, e.Tenant) {
		return true
	}
	for _, tj := range s.TenantJobs {
		if tj.Tenant != e.Tenant || e.ItemPath == e.Tenant {
			continue
		}
		for _, pattern := range tj.Patterns {
			if ok, err := regexp.MatchString(pattern, e.ItemPath); err == nil && ok {
				return true
			}
		}
	}
	return false
}

// tenantRowReadable holds the rules that every tenant arm shares, the same
// rules that Authorizer.CanReadActivityEvent applies before it tests a grant:
// the row names a pipelines tenant, its item path is the tenant folder or a
// path in it, and the row is not older than the Since time of the tenant. A
// row that fails them can never pass the event check through a tenant grant,
// so no tenant arm spends a row of the read limit on it.
func (s Scope) tenantRowReadable(e Event) bool {
	if e.Tenant == "" || PipelinesTenant(e.Tenant) == "" {
		return false
	}
	if e.ItemPath != e.Tenant && !strings.HasPrefix(e.ItemPath, e.Tenant+"/") {
		return false
	}
	for _, since := range s.Since {
		if since.Tenant == e.Tenant && e.Timestamp.Before(since.At) {
			return false
		}
	}
	return true
}

// hasRead reports whether caps grants the "read" verb on resource,
// honoring the "*" resource/verb wildcards the same way internal/api's
// hasVerb does.
func hasRead(caps rbac.APICapabilitySet, resource string) bool {
	if caps["*"] != nil && (caps["*"]["*"] || caps["*"]["read"]) {
		return true
	}
	if caps[resource] != nil && (caps[resource]["*"] || caps[resource]["read"]) {
		return true
	}
	return false
}

// ScopeFromPermissions builds the activity read Scope from D5's algorithm.
// perms is the caller's scope-partitioned capabilities
// (Authorizer.EffectivePermissions); canReadGlobal must equal
// Authorizer.CanReadGlobalActivity for the same caller — a cluster-wide
// controllers:read grant, which also admits every controller.
//
// The binding model has four shapes (VarroaRoleBindingScope): a nil scope
// (cluster-wide), a Namespaces list, a ControllerSelector, and a Tenants
// list. There is no binding that names one controller directly, so a
// selector-scoped grant falls back to the whole table (case 3) — the
// per-event predicate does the whole job for that caller.
//
// The tenant part admits the rows of every tenant that a grant with
// pipelines read reaches: a tenant-scoped binding, a Tenant membership
// (perms.Tenants), and a cluster-wide binding (AllTenants). The predicate
// admits a tenant row only through one of these grants, so the scope stays
// a superset.
func ScopeFromPermissions(perms rbac.PermissionScopes, canReadGlobal bool) Scope {
	if canReadGlobal {
		return Scope{All: true, Global: true}
	}
	var s Scope
	var tenants []string
	for _, sc := range perms.Scopes {
		if hasRead(sc.Capabilities, "controllers") {
			if sc.HasControllerSelector {
				s.All = true
			} else {
				s.Namespaces = append(s.Namespaces, sc.Namespaces...)
			}
		}
		if hasRead(sc.Capabilities, "pipelines") {
			for _, t := range sc.Tenants {
				tenants = append(tenants, t.Name)
			}
		}
	}
	for _, t := range perms.Tenants {
		if hasRead(t.Capabilities, "pipelines") {
			tenants = append(tenants, t.Tenant)
		}
	}
	if hasRead(perms.Global, "pipelines") {
		s.AllTenants = true
		return s
	}
	for _, name := range tenants {
		if name := PipelinesTenant(name); name != "" {
			s.Tenants = append(s.Tenants, name)
		}
	}
	slices.Sort(s.Tenants)
	s.Tenants = slices.Compact(s.Tenants)
	return s
}
