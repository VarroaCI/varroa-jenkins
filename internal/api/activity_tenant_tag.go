package api

import (
	"path"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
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

// RequestTarget names the cluster that the command of a pipelines request
// reached, and the tenant tag of the activity event of that request.
type RequestTarget struct {
	Cluster string
	TenantTag
}

// requestTarget answers the target of a request about itemPath in ref, on
// the cluster that the command reached.
func requestTarget(cluster string, ref TenantRef, itemPath string) RequestTarget {
	return RequestTarget{Cluster: cluster, TenantTag: tenantTag(ref, itemPath)}
}
