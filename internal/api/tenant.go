package api

import (
	"time"

	"github.com/varroaci/varroa-jenkins/internal/rbac"
)

// TenantRef is a resolved tenant identity. The BFF tenant resolver produces
// it. TenantRef is a value type, passed by value.
type TenantRef struct {
	Cluster    string
	Namespace  string
	Controller string
	Tenant     string
	TenantName string
	Folder     string
}

// RunTenantRow is the subset of a stored run record that decides its
// authorization. It is not the record-store row type: internal/api must not
// import internal/recordstore for an authorization decision. CreatedAt is
// the run's created_at. The run fence reads it, and a zero value counts as
// older than every fence.
type RunTenantRow struct {
	Tenant    string
	JobPath   string
	CreatedAt time.Time
}

// TenantRefFromTenant builds a reference from a stored or resolved tenant
// value. Cluster is empty. Namespace and Controller are filled for a
// synthetic (single-controller) tenant, and stay empty for a Tenant tenant.
func TenantRefFromTenant(tenant string) (TenantRef, error) {
	parsed, err := rbac.ParseTenant(tenant)
	if err != nil {
		return TenantRef{}, err
	}
	ref := TenantRef{
		Tenant:     tenant,
		TenantName: tenantTenantName(parsed),
		Folder:     parsed.Folder,
	}
	if parsed.Kind == rbac.TenantController {
		ref.Namespace = parsed.Namespace
		ref.Controller = parsed.Controller
	}
	return ref, nil
}

// TenantRefFromRow builds a reference from a record row's four identity
// columns: cluster, namespace, cell, and tenant. Tenant and Folder come from
// parsing tenant, not from the row.
func TenantRefFromRow(cluster, namespace, cell, tenant string) (TenantRef, error) {
	parsed, err := rbac.ParseTenant(tenant)
	if err != nil {
		return TenantRef{}, err
	}
	return TenantRef{
		Cluster:    cluster,
		Namespace:  namespace,
		Controller: cell,
		Tenant:     tenant,
		TenantName: tenantTenantName(parsed),
		Folder:     parsed.Folder,
	}, nil
}

// tenantTenantName returns the Tenant name for a pipelines tenant and the
// controller name for a synthetic tenant, matching C4's resolver table.
func tenantTenantName(parsed rbac.ParsedTenant) string {
	if parsed.Kind == rbac.TenantTenant {
		return parsed.Tenant
	}
	return parsed.Controller
}
