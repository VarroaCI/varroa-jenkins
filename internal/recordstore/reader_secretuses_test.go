package recordstore

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/rbac/jobglob"
)

// secretRow is one secret event of a test. Its cluster and tenant default to the
// ones of the suite.
type secretRow struct {
	cluster, tenant, job, name, kind string
	build                            int64
	at                               time.Time
}

func insertSecretRows(t *testing.T, pool *pgxpool.Pool, rows ...secretRow) {
	t.Helper()
	for _, row := range rows {
		if row.cluster == "" {
			row.cluster = testCluster
		}
		if row.tenant == "" {
			row.tenant = testTenant
		}
		e := activity.Event{
			Timestamp: row.at, Cluster: row.cluster, Namespace: "cells", Controller: "cell-a", Source: "jenkins",
			Type: row.kind, Tenant: row.tenant, ItemPath: row.tenant + "/" + row.job, BuildNumber: row.build,
			SecretName: row.name, Message: fmt.Sprintf("%+v", row),
		}
		e.Normalize()
		if _, err := NewActivityIngester(pool).Insert(context.Background(), e, activity.EventKey(e)); err != nil {
			t.Fatalf("insert %+v: %v", row, err)
		}
	}
}

func buildOf(e *activity.Event) int64 {
	if e == nil {
		return 0
	}
	return e.BuildNumber
}

// TestSecretUsesNewest asserts the newest read and the newest refusal of each
// name, inside one tenant, one cluster, and the retention window.
func TestSecretUsesNewest(t *testing.T) {
	t.Parallel()
	pool, _ := setupLedgerPool(t)
	now := time.Now().UTC().Truncate(time.Second)
	if err := EnsurePartitions(context.Background(), pool, now, 60*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	read, refused := activity.SecretReadType, activity.SecretRefusedType
	insertSecretRows(t, pool,
		secretRow{job: "deploy", name: "deploy-key", kind: read, build: 1, at: now.Add(-3 * time.Minute)},
		secretRow{job: "deploy", name: "deploy-key", kind: read, build: 2, at: now.Add(-2 * time.Minute)},
		secretRow{job: "deploy", name: "deploy-key", kind: refused, build: 3, at: now.Add(-time.Minute)},
		secretRow{job: "app/main", name: "deploy-key", kind: read, build: 9, at: now.Add(-4 * time.Minute)},
		secretRow{job: "app-two", name: "deploy-key", kind: read, build: 8, at: now.Add(-90 * time.Second)},
		secretRow{job: "deploy", name: "old", kind: read, build: 4, at: now.Add(-40 * 24 * time.Hour)},
		secretRow{job: "deploy", name: "not-declared", kind: read, build: 5, at: now},
		secretRow{job: "deploy", name: "deploy-key", kind: read, build: 6, at: now, tenant: "other"},
		secretRow{job: "deploy", name: "deploy-key", kind: read, build: 7, at: now, cluster: "member-b"},
	)
	q := SecretUseQuery{Cluster: testCluster, Tenant: testTenant, Names: []string{"deploy-key", "old"}, Scope: activity.Scope{All: true}}
	for name, c := range map[string]struct {
		days          int
		job           string
		read, refused int64
		names         int
	}{
		"whole tenant":           {30, "", 8, 3, 1},
		"no retention window":    {0, "", 8, 3, 2},
		"one job":                {30, testTenant + "/deploy", 2, 3, 1},
		"the branches of a job":  {30, testTenant + "/app", 9, 0, 1},
		"a job without an event": {30, testTenant + "/none", 0, 0, 0},
	} {
		q := q
		q.ItemPath = c.job
		uses, err := NewReader(pool, c.days).ListSecretUses(context.Background(), q)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		use := uses["deploy-key"]
		if len(uses) != c.names || buildOf(use.Read) != c.read || buildOf(use.Refused) != c.refused {
			t.Errorf("%s: %d names, read %d, refused %d; want %d, %d, %d", name,
				len(uses), buildOf(use.Read), buildOf(use.Refused), c.names, c.read, c.refused)
		}
	}
	q.Names = nil
	if uses, err := NewReader(pool).ListSecretUses(context.Background(), q); err != nil || len(uses) != 0 {
		t.Errorf("no names: %v, %v; want no row", uses, err)
	}
}

// TestSecretUsesScope covers the scenario "A reader of one job sees no other job".
// A newer row of another job must not hide the row that the reader may read.
func TestSecretUsesScope(t *testing.T) {
	t.Parallel()
	pool, _ := setupLedgerPool(t)
	now := time.Now().UTC().Truncate(time.Second)
	insertSecretRows(t, pool,
		secretRow{job: "release", name: "deploy-key", kind: activity.SecretReadType, build: 1, at: now},
		secretRow{job: "release", name: "shared", kind: activity.SecretReadType, build: 2, at: now},
		secretRow{job: "deploy", name: "shared", kind: activity.SecretReadType, build: 3, at: now.Add(-time.Minute)},
	)
	pattern := "^" + testTenant + "/" + jobglob.RegexpBody("deploy") + "$"
	for name, c := range map[string]struct {
		scope             activity.Scope
		deployKey, shared int64
	}{
		"one job":        {activity.Scope{TenantJobs: []activity.TenantJobs{{Tenant: testTenant, Patterns: []string{pattern}}}}, 0, 3},
		"whole tenant":   {activity.Scope{Tenants: []string{testTenant}}, 1, 2},
		"another tenant": {activity.Scope{Tenants: []string{"other"}}, 0, 0},
		"no grant":       {activity.Scope{}, 0, 0},
	} {
		uses, err := NewReader(pool).ListSecretUses(context.Background(), SecretUseQuery{
			Cluster: testCluster, Tenant: testTenant, Names: []string{"deploy-key", "shared"}, Scope: c.scope,
		})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got, shared := buildOf(uses["deploy-key"].Read), buildOf(uses["shared"].Read); got != c.deployKey || shared != c.shared {
			t.Errorf("%s: deploy-key build %d, shared build %d; want %d, %d", name, got, shared, c.deployKey, c.shared)
		}
	}
}

// TestSecretUsesRun asserts that a use names the stored run of its build. A build
// whose run is gone, and a build of another job, give no run.
func TestSecretUsesRun(t *testing.T) {
	t.Parallel()
	pool, _ := setupLedgerPool(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	created := now.Add(-time.Minute)
	seed := func(job string, build int64, withRun bool) string {
		id := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO varroa.run_intents (intent_key, run_id, created_at, cluster, namespace, tenant, job_path, build_number, state)
			VALUES ($1, $2, $3, $4, 'cells', $5, $6, $7, 'CONSUMED')
		`, "manual:"+id.String(), id, created, testCluster, testTenant, testTenant+"/"+job, build); err != nil {
			t.Fatal(err)
		}
		if withRun {
			if _, err := pool.Exec(ctx, `
				INSERT INTO varroa.runs (run_id, created_at, intent_key, cluster, namespace, cell, tenant, job_path, build_number, status)
				VALUES ($1, $2, $3, $4, 'cells', 'cell-a', $5, $6, $7, 'RUNNING')
			`, id, created, "manual:"+id.String(), testCluster, testTenant, testTenant+"/"+job, build); err != nil {
				t.Fatal(err)
			}
		}
		return id.String()
	}
	read, refused := seed("deploy", 7, true), seed("deploy", 8, true)
	seed("deploy", 9, false)
	seed("release", 10, true)
	insertSecretRows(t, pool,
		secretRow{job: "deploy", name: "deploy-key", kind: activity.SecretReadType, build: 7, at: now},
		secretRow{job: "deploy", name: "deploy-key", kind: activity.SecretRefusedType, build: 8, at: now},
		secretRow{job: "deploy", name: "gone", kind: activity.SecretReadType, build: 9, at: now},
		secretRow{job: "deploy", name: "gone", kind: activity.SecretRefusedType, build: 10, at: now},
		secretRow{job: "deploy", name: "no-build", kind: activity.SecretReadType, at: now},
	)
	uses, err := NewReader(pool).ListSecretUses(ctx, SecretUseQuery{
		Cluster: testCluster, Tenant: testTenant, Names: []string{"deploy-key", "gone", "no-build"}, Scope: activity.Scope{All: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	key := uses["deploy-key"]
	if key.ReadRun == nil || key.ReadRun.RunID != read || !key.ReadRun.CreatedAt.Equal(created) {
		t.Errorf("run of the read = %+v, want %s", key.ReadRun, read)
	}
	if key.RefusedRun == nil || key.RefusedRun.RunID != refused {
		t.Errorf("run of the refusal = %+v, want %s", key.RefusedRun, refused)
	}
	gone, none := uses["gone"], uses["no-build"]
	if gone.Read == nil || gone.Refused == nil || none.Read == nil {
		t.Fatalf("uses = %+v, want an event of each name", uses)
	}
	if gone.ReadRun != nil || gone.RefusedRun != nil || none.ReadRun != nil {
		t.Errorf("runs = %+v, %+v, %+v; want none", gone.ReadRun, gone.RefusedRun, none.ReadRun)
	}
}

// TestSecretUsesPlan asserts that 30 partitions are read through the index of the
// tenant, also with a generic plan, which does not know the arguments.
func TestSecretUsesPlan(t *testing.T) {
	t.Parallel()
	pool, _ := setupLedgerPool(t)
	ctx := context.Background()
	now := time.Now().UTC()
	// The rows cover less than 878 days. The 29 full months before the present
	// month have at least 880 days, so each row has a partition on each day of
	// the month.
	if _, err := pool.Exec(ctx, `
		DO $$
		DECLARE m date := date_trunc('month', now() AT TIME ZONE 'UTC')::date;
		BEGIN
			FOR i IN 0..29 LOOP
				EXECUTE format('CREATE TABLE IF NOT EXISTS varroa.%I PARTITION OF varroa.activity FOR VALUES FROM (%L) TO (%L)',
					'activity_p' || to_char(m - make_interval(months => i), 'YYYYMM'),
					to_char(m - make_interval(months => i), 'YYYY-MM-DD') || ' 00:00:00+00',
					to_char(m - make_interval(months => i - 1), 'YYYY-MM-DD') || ' 00:00:00+00');
			END LOOP;
		END $$;
		INSERT INTO varroa.activity (ts, event_key, cluster, namespace, controller, source, severity, type, message, item_path, tenant, payload)
		SELECT now() - make_interval(mins => i * 16), 'plan-' || i, 'core', 'cells', 'cell-a', 'jenkins', 'info', 'secret.read', 'row',
			'tenant-' || i % 200 || '/app', 'tenant-' || i % 200,
			jsonb_build_object('type', 'secret.read', 'secretName', 'deploy-key')
		FROM generate_series(1, 79000) AS i;
		ANALYZE varroa.activity;
	`); err != nil {
		t.Fatal(err)
	}
	r := NewReader(pool, 910).(*pgReader)
	sql, args := r.secretUsesSQL(SecretUseQuery{
		Cluster: "core", Tenant: "tenant-7", Names: []string{"deploy-key"},
		Scope: activity.Scope{Tenants: []string{"tenant-7"}, Since: []activity.TenantSince{{Tenant: "tenant-7", At: now.Add(-900 * 24 * time.Hour)}}},
	})
	rows, err := pool.Query(ctx, "EXPLAIN (COSTS OFF) "+sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	custom, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	// The simple protocol sends the statement with its parameter numbers.
	results, err := conn.Conn().PgConn().Exec(ctx, "EXPLAIN (COSTS OFF, GENERIC_PLAN) "+sql).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	generic := make([]string, 0, len(results[0].Rows))
	for _, row := range results[0].Rows {
		generic = append(generic, string(row[0]))
	}
	for name, lines := range map[string][]string{"custom plan": custom, "generic plan": generic} {
		plan := strings.Join(lines, "\n")
		t.Logf("%s:\n%s", name, plan)
		// The first and the last month can hold too few rows for an index.
		if indexed := strings.Count(plan, "_tenant_ts_idx"); indexed < 27 {
			t.Errorf("%s: the index of the tenant serves %d of 30 partitions, want at least 27", name, indexed)
		}
	}
}
