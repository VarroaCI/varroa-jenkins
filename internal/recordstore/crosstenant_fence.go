package recordstore

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
)

// crossTenantRunFence answers the fence instant of the runs of tenant: the
// end of the creation second (activity.TenantFence) of the newest live
// placement row of that name on any cluster. It answers the zero time when no
// live row holds a creation time, and no fence applies then.
//
// The tenant is the source of the read, the tenant that owns the run or the
// artifact, never the caller. A grant names a tenant by its name only, and a
// deleted Tenant can come back as a new object of that name for other people.
// The fence keeps a pipeline of the new object from the runs of the object
// before it. The BFF run fence uses the same instant.
func crossTenantRunFence(ctx context.Context, pool livenessQuerier, tenant string) (time.Time, error) {
	var created *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT max(tenant_created_at)
		FROM varroa.tenant_placements
		WHERE tenant = $1 AND `+livePlacementSQL+`
	`, tenant).Scan(&created); err != nil {
		return time.Time{}, fmt.Errorf("read the run fence of tenant %s: %w", tenant, err)
	}
	if created == nil {
		return time.Time{}, nil
	}
	return activity.TenantFence(*created), nil
}

// crossTenantRunFenced reports whether the run fence of rec's own tenant
// refuses rec. A run created before the fence instant belongs to an earlier
// tenant object of the same name.
func crossTenantRunFenced(ctx context.Context, pool *pgxpool.Pool, rec crossTenantRunRecord) (bool, error) {
	fence, err := crossTenantRunFence(ctx, pool, rec.tenant)
	if err != nil {
		return false, err
	}
	return !fence.IsZero() && rec.createdAt.Before(fence), nil
}
