package api

import (
	"path"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// TenantTag names the pipelines tenant and the item path of one activity
// event. A service builds it with tenantTag or storedTenantTag, from a tenant
// value that it resolved or read from a record. The tenant never comes from
// request text, because a caller could then put its event in the feed of a
// tenant it names.
type TenantTag struct {
	Tenant   string
	ItemPath string
}

// tenantTag answers the tag of an event about itemPath in ref. Tenant is
// empty when ref names no pipelines tenant, such as a <namespace>/<controller>
// tenant, or when itemPath is not the tenant folder or a path in it. The
// controller rule and the global rule then decide the event alone.
// An itemPath that is not clean, such as one with a ".." segment, names no
// tenant, because a reader's glob grant matches the literal path.
func tenantTag(ref TenantRef, itemPath string) TenantTag {
	tag := TenantTag{ItemPath: itemPath}
	tenant := activity.PipelinesTenant(ref.Tenant)
	if tenant != "" && ref.Folder == tenant && withinFolder(tenant, itemPath) && path.Clean(itemPath) == itemPath {
		tag.Tenant = tenant
	}
	return tag
}

// storedTenantTag answers the tag of an event about itemPath of a stored
// tenant value, such as the tenant column of a record row.
func storedTenantTag(tenant, itemPath string) TenantTag {
	ref, err := TenantRefFromTenant(tenant)
	if err != nil {
		return TenantTag{ItemPath: itemPath}
	}
	return tenantTag(ref, itemPath)
}

// Apply returns e with the tenant and the item path of t.
func (t TenantTag) Apply(e activity.Event) activity.Event {
	e.Tenant = t.Tenant
	e.ItemPath = t.ItemPath
	return e
}

// RequestTarget names the cluster and the controller that the command of a
// pipelines request reached, the tenant tag, and the type and the message
// of the activity event of that request. The service of the request builds
// it, so the route and the MCP tool publish the same event.
type RequestTarget struct {
	Cluster    string
	Namespace  string
	Controller string
	Type       string
	Message    string
	TenantTag
}

// requestTarget answers the target of a request about itemPath. reached is
// the reference that the command went to: it names the cluster and the
// controller of the event. owner is the resolved tenant, or the run's own
// tenant, and gives the tenant tag.
func requestTarget(reached, owner TenantRef, itemPath, eventType, message string) RequestTarget {
	return RequestTarget{
		Cluster:    reached.Cluster,
		Namespace:  reached.Namespace,
		Controller: reached.Controller,
		Type:       eventType,
		Message:    message,
		TenantTag:  tenantTag(owner, itemPath),
	}
}

// Event returns the activity event of the request. Source, Actor,
// Severity, and the client fields stay empty, because the surface that
// served the request sets them.
func (t RequestTarget) Event() activity.Event {
	return t.Apply(activity.Event{
		Type:       t.Type,
		Message:    t.Message,
		Cluster:    t.Cluster,
		Namespace:  t.Namespace,
		Controller: t.Controller,
	})
}

// notifyRequestActivity publishes the request event of a pipelines route
// with the user source. A dashboard request and a varroactl request both
// take this path.
func (s *Server) notifyRequestActivity(claims *auth.Claims, target RequestTarget) {
	e := target.Event()
	e.Source = "user"
	e.Actor = ActorFrom(claims)
	e.Severity = "info"
	s.notifyActivity(e)
}
