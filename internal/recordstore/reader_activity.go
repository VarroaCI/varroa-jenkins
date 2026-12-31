package recordstore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
)

// defaultActivityPageLimit is ListActivity's page size when the caller
// gives no limit, or a limit of zero or less. maxActivityPageLimit bounds
// an explicit limit, matching the BFF's existing activity page-size cap.
const (
	defaultActivityPageLimit = 100
	maxActivityPageLimit     = 250
)

// ActivityQuery is ListActivity's filter, scope, and paging input. Every
// filter but Start and End is an exact match; Start and End bound the
// timestamp range. ExcludeRoutineSignIns is the one exclusion: it leaves
// out each routine local sign-in. Scope is D5's SQL-pushed-down read
// scope — a sound superset of what the caller may read. The caller
// applies the authoritative per-event predicate afterward; ListActivity
// does not.
type ActivityQuery struct {
	Cluster, Controller, Namespace, Source, Severity, Actor, Type string
	Start, End                                                    *time.Time
	ExcludeRoutineSignIns                                         bool
	// ExcludeBuildEvents leaves out each event that repeats a run row (activity.IsBuildEvent).
	ExcludeBuildEvents bool
	// ExcludeRoutineEvents leaves out each event that activity.IsRoutineEvent matches.
	ExcludeRoutineEvents bool
	Limit                int
	Cursor               string
	Scope                activity.Scope
}

// ActivityPage is one page of ListActivity. NextCursor is empty on the
// last page.
type ActivityPage struct {
	Items      []activity.Event
	NextCursor string
	HasMore    bool
}

// activityCursor is ListActivity's decoded keyset position: the primary
// key of the last row a page kept and a fingerprint of the filters and
// scope that produced it. A cursor from a different query returns
// activity.ErrInvalidCursor rather than silently resuming at the wrong
// position.
type activityCursor struct {
	Filters  string    `json:"filters"`
	TS       time.Time `json:"ts"`
	EventKey string    `json:"eventKey"`
}

// activityFilterKey fingerprints the nine filters ListActivity accepts,
// the routine sign-in exclusion when it is set, and the scope, so a cursor
// minted for one query cannot silently resume a differently filtered or
// differently scoped one. An unset exclusion adds nothing to the key.
// Scope.Since stays out of the key: a new Tenant of any name changes it for
// a reader with a cluster-wide grant. Each page applies the fence of its own
// request, and the event check authorizes each row, so a cursor that goes on
// under a newer fence returns no row that the reader may not read.
// It keeps the caller's Start, never the retention edge. The edge moves on
// every call, and a key built from it would refuse the next page's cursor.
func activityFilterKey(q ActivityQuery) string {
	start, end := "", ""
	if q.Start != nil {
		start = q.Start.UTC().Format(time.RFC3339Nano)
	}
	if q.End != nil {
		end = q.End.UTC().Format(time.RFC3339Nano)
	}
	parts := []string{
		start, end, q.Cluster, q.Controller, q.Namespace, q.Source, q.Severity, q.Actor, q.Type,
		fmt.Sprintf("%v|%v|%v", q.Scope.All, q.Scope.Global, q.Scope.Namespaces),
	}
	// A scope with no tenant part adds nothing, so the key of a caller with
	// no tenant grant stays the same.
	if q.Scope.AllTenants || len(q.Scope.Tenants) > 0 || len(q.Scope.TenantJobs) > 0 {
		parts = append(parts, fmt.Sprintf("tenants|%v|%v|%v", q.Scope.AllTenants, q.Scope.Tenants, q.Scope.TenantJobs))
	}
	if q.ExcludeRoutineSignIns {
		parts = append(parts, "excludeRoutineSignIns")
	}
	if q.ExcludeBuildEvents {
		parts = append(parts, "excludeBuildEvents")
	}
	if q.ExcludeRoutineEvents {
		parts = append(parts, "excludeRoutineEvents")
	}
	return strings.Join(parts, "\x1f")
}

// activityScopeClause returns the SQL form of activity.Scope.Admits for a
// scope that is not All, with its arguments appended to args. ListActivity
// and searchActivity both use it, so the two reads admit the same rows.
//
// Every tenant arm first applies the shared row rules of the event check: a
// tenant with no "/", an item path that is the tenant folder or a path in it,
// and no row older than the Since time of its tenant. Scope.TenantJobs and
// Scope.Since go in as pairs of arrays of equal length. A TenantJobs pattern
// never admits the tenant folder itself, which only a grant with no job glob
// reads. So the row limit counts only rows that the event check can admit.
func activityScopeClause(scope activity.Scope, args []any) (string, []any) {
	tenants := scope.Tenants
	if tenants == nil {
		tenants = []string{}
	}
	jobTenants, jobPatterns := []string{}, []string{}
	for _, tj := range scope.TenantJobs {
		for _, pattern := range tj.Patterns {
			jobTenants = append(jobTenants, tj.Tenant)
			jobPatterns = append(jobPatterns, pattern)
		}
	}
	sinceTenants := make([]string, 0, len(scope.Since))
	sinceTimes := make([]time.Time, 0, len(scope.Since))
	for _, since := range scope.Since {
		sinceTenants = append(sinceTenants, since.Tenant)
		sinceTimes = append(sinceTimes, since.At)
	}
	args = append(args, scope.Namespaces, scope.Global, tenants, scope.AllTenants, jobTenants, jobPatterns, sinceTenants, sinceTimes)
	n := len(args)
	return fmt.Sprintf("(namespace = ANY($%d) OR ($%d AND controller = '') OR ("+
		"tenant <> '' AND strpos(tenant, '/') = 0"+
		" AND (item_path = tenant OR left(item_path, length(tenant) + 1) = tenant || '/')"+
		" AND NOT EXISTS (SELECT 1 FROM unnest($%d::text[], $%d::timestamptz[]) AS s(t, at) WHERE tenant = s.t AND ts < s.at)"+
		" AND (tenant = ANY($%d::text[]) OR $%d"+
		" OR (item_path <> tenant AND EXISTS (SELECT 1 FROM unnest($%d::text[], $%d::text[]) AS j(t, re) WHERE tenant = j.t AND item_path ~ j.re)))))",
		n-7, n-6, n-1, n, n-5, n-4, n-3, n-2), args
}

func encodeActivityCursor(c activityCursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeActivityCursor(raw, filters string) (activityCursor, error) {
	var c activityCursor
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || json.Unmarshal(b, &c) != nil || c.Filters != filters {
		return c, activity.ErrInvalidCursor
	}
	return c, nil
}

// activityEdge returns the instant that no activity read goes behind. Zero
// retention days set no edge.
func (r *pgReader) activityEdge() *time.Time {
	if r.activityRetentionDays <= 0 {
		return nil
	}
	edge := time.Now().Add(-time.Duration(r.activityRetentionDays) * 24 * time.Hour)
	return &edge
}

// ListActivity pages varroa.activity by keyset on (ts, event_key), newest
// first, with (ts, event_key) < cursor. Start and End bound the range.
// With a retention window, no read returns a row older than the window
// edge, and a Start before the edge reads from the edge. It reads limit+1
// rows and keeps the first limit: HasMore is true, and NextCursor anchors
// on the limit-th kept row, exactly when the (limit+1)-th row existed — the
// probe row itself is never returned and is re-scanned by the next page.
func (r *pgReader) ListActivity(ctx context.Context, q ActivityQuery) (ActivityPage, error) {
	if err := r.checkSchema(ctx); err != nil {
		return ActivityPage{}, err
	}

	limit := q.Limit
	if limit <= 0 {
		limit = defaultActivityPageLimit
	}
	if limit > maxActivityPageLimit {
		limit = maxActivityPageLimit
	}

	filters := activityFilterKey(q)

	edge := r.activityEdge()

	var args []any
	var clauses []string
	addEq := func(col, val string) {
		args = append(args, val)
		clauses = append(clauses, fmt.Sprintf("%s = $%d", col, len(args)))
	}
	if q.Cluster != "" {
		addEq("cluster", q.Cluster)
	}
	if q.Controller != "" {
		args = append(args, q.Controller, q.Controller)
		clauses = append(clauses, fmt.Sprintf("(controller = $%d OR namespace || '/' || controller = $%d)", len(args)-1, len(args)))
	}
	if q.Namespace != "" {
		addEq("namespace", q.Namespace)
	}
	if q.Source != "" {
		addEq("source", q.Source)
	}
	if q.Severity != "" {
		addEq("severity", q.Severity)
	}
	if q.Actor != "" {
		addEq("actor", q.Actor)
	}
	if q.Type != "" {
		addEq("type", q.Type)
	}
	if q.ExcludeRoutineSignIns {
		// The SQL form of activity.IsRoutineSignIn. The severity column holds
		// the normalized severity, so a warning or error row is never routine.
		args = append(args, activity.LocalSignInType)
		clauses = append(clauses, fmt.Sprintf("NOT (type = $%d AND severity NOT IN ('warning', 'error'))", len(args)))
	}
	if q.ExcludeBuildEvents {
		// The SQL form of activity.IsBuildEvent, read from the same list.
		args = append(args, activity.BuildRepeatTypes())
		clauses = append(clauses, fmt.Sprintf("NOT (type = ANY($%d::text[]))", len(args)))
	}
	if q.ExcludeRoutineEvents {
		// The SQL form of activity.IsRoutineEvent, read from the same three lists.
		args = append(args, activity.RoutineTypes(), activity.RoutineItemTypes(), activity.MachineActors())
		n := len(args)
		clauses = append(clauses, fmt.Sprintf("NOT (type = ANY($%d::text[]) OR (type = ANY($%d::text[]) AND actor = ANY($%d::text[])))", n-2, n-1, n))
	}
	lower := q.Start
	if edge != nil && (lower == nil || lower.Before(*edge)) {
		lower = edge
	}
	if lower != nil {
		args = append(args, *lower)
		clauses = append(clauses, fmt.Sprintf("ts >= $%d", len(args)))
	}
	if q.End != nil {
		args = append(args, *q.End)
		clauses = append(clauses, fmt.Sprintf("ts < $%d", len(args)))
	}
	if !q.Scope.All {
		var clause string
		clause, args = activityScopeClause(q.Scope, args)
		clauses = append(clauses, clause)
	}

	if q.Cursor != "" {
		cur, err := decodeActivityCursor(q.Cursor, filters)
		if err != nil {
			return ActivityPage{}, err
		}
		if edge != nil && cur.TS.Before(*edge) {
			return ActivityPage{}, activity.ErrCursorExpired
		}
		args = append(args, cur.TS, cur.EventKey)
		clauses = append(clauses, fmt.Sprintf("(ts, event_key) < ($%d, $%d)", len(args)-1, len(args)))
	}

	where := "TRUE"
	if len(clauses) > 0 {
		where = strings.Join(clauses, " AND ")
	}
	args = append(args, limit+1)
	sql := fmt.Sprintf(`
		SELECT event_key, ts, payload
		FROM varroa.activity
		WHERE %s
		ORDER BY ts DESC, event_key DESC
		LIMIT $%d
	`, where, len(args))

	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return ActivityPage{}, fmt.Errorf("list activity: %w", err)
	}
	defer rows.Close()

	type scannedRow struct {
		key string
		ts  time.Time
		e   activity.Event
	}
	var all []scannedRow
	for rows.Next() {
		var key string
		var ts time.Time
		var payload []byte
		if err := rows.Scan(&key, &ts, &payload); err != nil {
			return ActivityPage{}, fmt.Errorf("scan activity: %w", err)
		}
		var e activity.Event
		if err := json.Unmarshal(payload, &e); err != nil {
			return ActivityPage{}, fmt.Errorf("unmarshal activity payload: %w", err)
		}
		all = append(all, scannedRow{key: key, ts: ts, e: e})
	}
	if err := rows.Err(); err != nil {
		return ActivityPage{}, fmt.Errorf("list activity: %w", err)
	}

	var page ActivityPage
	for _, s := range all {
		page.Items = append(page.Items, s.e)
	}
	if len(page.Items) > limit {
		last := all[limit-1]
		page.NextCursor = encodeActivityCursor(activityCursor{Filters: filters, TS: last.ts, EventKey: last.key})
		page.Items = page.Items[:limit]
		page.HasMore = true
	}
	return page, nil
}

// ActivityRetentionDays reports the configured activity retention window
// in days, from VARROA_ACTIVITY_RETENTION_DAYS. It is the day count
// Backfill.Retention reports, the floor ListActivity applies to every
// read, and the bound it checks an incoming cursor's timestamp against.
func (r *pgReader) ActivityRetentionDays(ctx context.Context) (int, error) {
	if err := r.checkSchema(ctx); err != nil {
		return 0, err
	}
	return r.activityRetentionDays, nil
}
