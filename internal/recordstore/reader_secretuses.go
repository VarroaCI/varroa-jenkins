package recordstore

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
)

// SecretUseQuery is the input of ListSecretUses.
type SecretUseQuery struct {
	// Cluster and Tenant name one pipelines tenant. An empty Cluster reads the
	// rows of each cluster.
	Cluster, Tenant string
	// ItemPath limits the rows to one job and the jobs below it, such as the
	// branches of a multibranch job. Empty reads each job of the tenant.
	ItemPath string
	// Names lists the secret names to look for. A script can write any name into
	// an event, so the list bounds the answer. An empty list finds nothing.
	Names []string
	// Scope is the read scope of the caller, in SQL. A row that the caller may
	// not read never hides an older one that the caller may read.
	Scope activity.Scope
}

// SecretUse holds the newest events of one secret name. A nil event means that the
// store holds no such row in the scope of the query.
type SecretUse struct {
	Read    *activity.Event
	Refused *activity.Event
}

// SecretUses maps a secret name to its newest events. A name with no event is
// absent.
type SecretUses map[string]SecretUse

// secretUsesSQL returns the statement of ListSecretUses and its arguments.
//
// The second condition on the tenant is the one of activity_tenant_idx, a partial
// index. A generic plan, which does not know $1, needs it to take that index.
func (r *pgReader) secretUsesSQL(q SecretUseQuery) (string, []any) {
	names := q.Names
	if names == nil {
		names = []string{}
	}
	args := []any{q.Tenant, []string{activity.SecretReadType, activity.SecretRefusedType}, names}
	clauses := []string{
		"tenant = $1", "tenant <> ''", "type = ANY($2::text[])", "payload->>'secretName' = ANY($3::text[])",
	}
	if q.Cluster != "" {
		args = append(args, q.Cluster)
		clauses = append(clauses, fmt.Sprintf("cluster = $%d", len(args)))
	}
	if q.ItemPath != "" {
		args = append(args, q.ItemPath)
		n := len(args)
		clauses = append(clauses, fmt.Sprintf("(item_path = $%d::text OR starts_with(item_path, $%d::text || '/'))", n, n))
	}
	if edge := r.activityEdge(); edge != nil {
		args = append(args, *edge)
		clauses = append(clauses, fmt.Sprintf("ts >= $%d", len(args)))
	}
	if !q.Scope.All {
		var clause string
		clause, args = activityScopeClause(q.Scope, args)
		clauses = append(clauses, clause)
	}
	return `
		SELECT DISTINCT ON (payload->>'secretName', type) payload
		FROM varroa.activity
		WHERE ` + strings.Join(clauses, " AND ") + `
		ORDER BY payload->>'secretName', type, ts DESC, event_key DESC
	`, args
}

// ListSecretUses reads varroa.activity one time for the events secret.read and
// secret.refused of one tenant. It returns the newest one of each type for each
// name. No row is older than the activity retention window. The caller applies the
// event check to each returned event, as it does for ListActivity.
func (r *pgReader) ListSecretUses(ctx context.Context, q SecretUseQuery) (SecretUses, error) {
	if err := r.checkSchema(ctx); err != nil {
		return nil, err
	}
	sql, args := r.secretUsesSQL(q)
	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("list secret uses: %w", err)
	}
	defer rows.Close()

	uses := SecretUses{}
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return nil, fmt.Errorf("scan secret use: %w", err)
		}
		var e activity.Event
		if err := json.Unmarshal(payload, &e); err != nil {
			return nil, fmt.Errorf("unmarshal secret use: %w", err)
		}
		use := uses[e.SecretName]
		if e.Type == activity.SecretReadType {
			use.Read = &e
		} else {
			use.Refused = &e
		}
		uses[e.SecretName] = use
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list secret uses: %w", err)
	}
	return uses, nil
}
