package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller/cells"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// errTenantRead marks a failed read of a placed Tenant. It does not mean that
// the Tenant does not exist: a caller stops its decision for this tick and
// keeps the present state of the cell.
var errTenantRead = errors.New("tenant read failed")

// listPlacedTenants runs placedTenants with the store of the reconciler.
func (r *Reconciler) listPlacedTenants(ctx context.Context, cr *v1alpha1.Controller) ([]*v1alpha1.Tenant, error) {
	return placedTenants(ctx, r.store, r.Logger, cr)
}

// placedTenants reads each Tenant named in cr.Status.Cell.Tenants. A Tenant
// that does not exist is skipped and logged, and leaves every other tenant
// unaffected. Each other error wraps errTenantRead and returns no list, because
// the mite deletes the jobs of a tenant that the desired state leaves out.
func placedTenants(ctx context.Context, store crdstore.Backend, logger *slog.Logger, cr *v1alpha1.Controller) ([]*v1alpha1.Tenant, error) {
	if cr.Status.Cell == nil {
		return nil, nil
	}
	tenants := make([]*v1alpha1.Tenant, 0, len(cr.Status.Cell.Tenants))
	for _, name := range cr.Status.Cell.Tenants {
		tenant, err := crdstore.Get[v1alpha1.Tenant](ctx, store, name, "")
		if apierrors.IsNotFound(err) {
			if logger != nil {
				logger.Warn("cell content: placed tenant does not exist", "tenant", name,
					"controller", cr.Namespace+"/"+cr.Name)
			}
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("tenant %q: %w: %w", name, errTenantRead, err)
		}
		tenants = append(tenants, tenant)
	}
	return tenants, nil
}

// tenantIsDrainingFromCell reports whether tenant drains from cr (design D4,
// tenant-isolation spec). A draining tenant's folder is omitted from the
// merged manifest. cells.TenantDrainsFromCell holds the rule, so the
// placement pass and the controller reconciler read the same one.
func tenantIsDrainingFromCell(tenant *v1alpha1.Tenant, cr *v1alpha1.Controller) bool {
	return cells.TenantDrainsFromCell(&tenant.Status, cr.Namespace, cr.Name)
}
