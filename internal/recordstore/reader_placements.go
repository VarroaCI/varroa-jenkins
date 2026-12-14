package recordstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// TenantPlacement is the slot-0 coordinate of one tenant_placements row.
// Generation is 0 for a row whose tenant a teardown ended: the row stays
// for the interrupted-run sweep, but it names no live tenant.
type TenantPlacement struct {
	Cluster    string
	Tenant     string
	Namespace  string
	Cell       string
	Generation int64
}

// ListTenantPlacements answers the slot-0 coordinate of every placement
// row of tenant, one row for each cluster, ordered by cluster.
func (r *pgReader) ListTenantPlacements(ctx context.Context, tenant string) ([]TenantPlacement, error) {
	if err := r.checkSchema(ctx); err != nil {
		return nil, err
	}
	return r.queryTenantPlacements(ctx, `
		SELECT cluster, tenant, namespace, cell, generation
		FROM varroa.tenant_placements
		WHERE tenant = $1
		ORDER BY cluster
	`, tenant)
}

// TenantBadgeToken answers the badge token of the live placement row of tenant
// on cluster. A row that names no cell, or sits at generation 0 after a
// teardown, answers "", like a missing row or a NULL column, with a nil error.
func (r *pgReader) TenantBadgeToken(ctx context.Context, cluster, tenant string) (string, error) {
	if err := r.checkSchema(ctx); err != nil {
		return "", err
	}
	var token string
	err := r.pool.QueryRow(ctx, `
		SELECT COALESCE(badge_token, '')
		FROM varroa.tenant_placements
		WHERE cluster = $1 AND tenant = $2 AND cell <> '' AND generation > 0
	`, cluster, tenant).Scan(&token)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read tenant badge token: %w", err)
	}
	return token, nil
}

// ListAllTenantPlacements answers the slot-0 coordinate of every placement
// row of every tenant, ordered by tenant, then by cluster.
func (r *pgReader) ListAllTenantPlacements(ctx context.Context) ([]TenantPlacement, error) {
	if err := r.checkSchema(ctx); err != nil {
		return nil, err
	}
	return r.queryTenantPlacements(ctx, `
		SELECT cluster, tenant, namespace, cell, generation
		FROM varroa.tenant_placements
		ORDER BY tenant, cluster
	`)
}

// livePlacementSQL is the SQL test of a live placement row: the row names a
// cell, and no teardown reset its generation to zero. The run fence reads the
// tenant creation time of such a row only.
const livePlacementSQL = `cell <> '' AND generation > 0`

// LiveTenantCreatedAt answers the newest tenant_created_at of the live rows
// of each tenant name outside exceptCluster. An empty exceptCluster skips no
// row. The BFF passes its own cluster: a row of that cluster describes a
// Tenant object of that cluster, which the BFF reads from its informer.
func (r *pgReader) LiveTenantCreatedAt(ctx context.Context, exceptCluster string) (map[string]time.Time, error) {
	if err := r.checkSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := r.pool.Query(ctx, `
		SELECT tenant, max(tenant_created_at)
		FROM varroa.tenant_placements
		WHERE cluster <> $1 AND tenant_created_at IS NOT NULL AND `+livePlacementSQL+`
		GROUP BY tenant
	`, exceptCluster)
	if err != nil {
		return nil, fmt.Errorf("list tenant creation times: %w", err)
	}
	defer rows.Close()

	out := map[string]time.Time{}
	for rows.Next() {
		var (
			tenant  string
			created time.Time
		)
		if err := rows.Scan(&tenant, &created); err != nil {
			return nil, fmt.Errorf("scan tenant creation time: %w", err)
		}
		out[tenant] = created
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list tenant creation times: %w", err)
	}
	return out, nil
}

// queryTenantPlacements runs one placement query. Every query must select
// the five columns in TenantPlacement's field order.
func (r *pgReader) queryTenantPlacements(ctx context.Context, query string, args ...any) ([]TenantPlacement, error) {
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list tenant placements: %w", err)
	}
	defer rows.Close()

	var out []TenantPlacement
	for rows.Next() {
		var p TenantPlacement
		if err := rows.Scan(&p.Cluster, &p.Tenant, &p.Namespace, &p.Cell, &p.Generation); err != nil {
			return nil, fmt.Errorf("scan tenant placement: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list tenant placements: %w", err)
	}
	return out, nil
}

// TenantRetention answers the record-store windows of one tenant from its
// tenant_placements.policy. A missing row answers the zero policy with a
// nil error.
func (r *pgReader) TenantRetention(ctx context.Context, cluster, tenant string) (TenantRetentionPolicy, error) {
	if err := r.checkSchema(ctx); err != nil {
		return TenantRetentionPolicy{}, err
	}
	var raw []byte
	err := r.pool.QueryRow(ctx, `
		SELECT policy FROM varroa.tenant_placements
		WHERE cluster = $1 AND tenant = $2
	`, cluster, tenant).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return TenantRetentionPolicy{}, nil
	}
	if err != nil {
		return TenantRetentionPolicy{}, fmt.Errorf("read tenant retention: %w", err)
	}
	return decodeRetention(raw), nil
}
