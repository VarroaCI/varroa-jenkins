package store

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// freshPool creates a migrated database that only this test uses, and drops it
// when the test ends. It skips when VARROA_TEST_DSN is not set.
func freshPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("VARROA_TEST_DSN")
	if dsn == "" {
		t.Skip("VARROA_TEST_DSN is not set; skipping Tenant agent store database test")
	}
	ctx := context.Background()
	name := "tastore_" + strings.ReplaceAll(uuid.Must(uuid.NewV7()).String(), "-", "")[:20]
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		c, err := pgx.Connect(context.Background(), dsn)
		if err != nil {
			return
		}
		defer c.Close(context.Background())
		_, _ = c.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	})
	_ = admin.Close(ctx)

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	u.Path = "/" + name
	target := u.String()
	if err := recordstore.RunMigrations(ctx, target); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := pgxpool.New(ctx, target)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestUpsertSpend_RollsUpOneUTCDay(t *testing.T) {
	pool := freshPool(t)
	ctx := context.Background()
	day := time.Date(2026, 10, 18, 23, 59, 0, 0, time.UTC)
	_, err := pool.Exec(ctx, `
		INSERT INTO varroa.agent_sessions (id, kind, principal, tenant, cluster, trigger, context,
		  provider, model, key_source, data_sharing, instructions_sha, tenant_agent_generation,
		  state, skip_reason, prompt_tokens, completion_tokens, steps, lease_owner,
		  lease_expires_at, started_at, ended_at)
		VALUES ($1, 'tenant_agent', 'agent:ns/t/x', 't', 'core', 'run.failed', '{}',
		  'p', 'm', 'chart', 'logs', '', 1, 'completed', NULL, 100, 50, 1, NULL, NULL, $2, $2)`,
		uuid.Must(uuid.NewV7()), day)
	if err != nil {
		t.Fatalf("insert session: %v", err)
	}
	s := New(pool, func() time.Time { return day })
	if err := s.UpsertSpend(ctx, "t", day); err != nil {
		t.Fatalf("UpsertSpend: %v", err)
	}
	if err := s.UpsertSpend(ctx, "t", day); err != nil {
		t.Fatalf("second UpsertSpend: %v", err)
	}
	got, err := s.TenantDaySpend(ctx, "t", day)
	if err != nil {
		t.Fatalf("TenantDaySpend: %v", err)
	}
	if got != 150 {
		t.Fatalf("TenantDaySpend = %d, want 150 (prompt plus completion, counted once)", got)
	}
	next, err := s.TenantDaySpend(ctx, "t", day.AddDate(0, 0, 1))
	if err != nil || next != 0 {
		t.Fatalf("next UTC day = %d, %v; want 0", next, err)
	}
}

func TestLookups_EmptyAnswers(t *testing.T) {
	pool := freshPool(t)
	ctx := context.Background()
	s := New(pool, nil)
	if run, err := s.RunOfBuild(ctx, "core", "t", "build", 7); err != nil || run != (Run{}) {
		t.Fatalf("RunOfBuild on an empty table = %+v, %v", run, err)
	}
	if branch, err := s.JobBranch(ctx, "core", "t", "build"); err != nil || branch != "" {
		t.Fatalf("JobBranch on an empty table = %q, %v", branch, err)
	}
	if _, ok, err := s.LivePlacement(ctx, "t"); err != nil || ok {
		t.Fatalf("LivePlacement on an empty table ok=%v err=%v", ok, err)
	}
	if _, ok, err := s.LastSession(ctx, "agent:ns/t/x", "uid-x"); err != nil || ok {
		t.Fatalf("LastSession on an empty table ok=%v err=%v", ok, err)
	}
	ids, err := s.ResumeCandidates(ctx, []string{"t"}, time.Now().Add(-time.Hour))
	if err != nil || len(ids) != 0 {
		t.Fatalf("ResumeCandidates on an empty table = %v, %v", ids, err)
	}
}

func TestLastSession_ReadsOnlyTheSessionsOfTheObject(t *testing.T) {
	pool := freshPool(t)
	ctx := context.Background()
	const principal = "agent:ns/t/x"
	base := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	newID := uuid.Must(uuid.NewV7())
	oldID := uuid.Must(uuid.NewV7())
	insert := func(id uuid.UUID, uid string, at time.Time) {
		t.Helper()
		_, err := pool.Exec(ctx, `
			INSERT INTO varroa.agent_sessions (id, kind, principal, tenant, cluster, trigger, context,
			  provider, model, key_source, data_sharing, instructions_sha, tenant_agent_generation,
			  state, skip_reason, prompt_tokens, completion_tokens, steps, lease_owner,
			  lease_expires_at, started_at, ended_at)
			VALUES ($1, 'tenant_agent', $2, 't', 'core', 'run.failed', $3,
			  'p', 'm', 'chart', 'logs', '', 1, 'completed', NULL, 1, 1, 1, NULL, NULL, $4, $4)`,
			id, principal, `{"tenantagent":{"uid":"`+uid+`"}}`, at)
		if err != nil {
			t.Fatalf("insert session: %v", err)
		}
	}
	insert(newID, "uid-new", base)
	insert(oldID, "uid-old", base.Add(time.Hour))
	s := New(pool, nil)
	got, ok, err := s.LastSession(ctx, principal, "uid-new")
	if err != nil || !ok || got.ID != newID {
		t.Fatalf("LastSession uid-new = %+v, %v, %v; want the uid-new session", got, ok, err)
	}
	if _, ok, err := s.LastSession(ctx, principal, "uid-none"); err != nil || ok {
		t.Fatalf("LastSession uid-none ok=%v err=%v; want no session", ok, err)
	}
}

// runClock is the time of the newest run in the lookup tests. It follows the
// present time and not a fixed month: a test database has partitions of
// varroa.runs only around the present month.
var runClock = time.Now().UTC().Truncate(time.Second).Add(-time.Hour)

// insertRun stores one run row for the lookup tests. source is the source branch
// of the change request in the start event, and "" leaves it out.
func insertRun(t *testing.T, pool *pgxpool.Pool, cluster, tenant, job string, build int64, branch, source string, at time.Time) string {
	t.Helper()
	id := uuid.Must(uuid.NewV7()).String()
	payload := "{}"
	if source != "" {
		payload = `{"run.started":{"payload":{"change_request":{"source_branch":"` + source + `"}}}}`
	}
	_, err := pool.Exec(context.Background(), `
		INSERT INTO varroa.runs (run_id, created_at, intent_key, cluster, namespace, cell, tenant,
		  job_path, build_number, status, result, branch, payload)
		VALUES ($1::uuid, $2, 'manual:' || $1, $3, 'ns-a', 'cell-a', $4, $5, $6, 'COMPLETED', 'FAILURE', $7, $8::jsonb)`,
		id, at, cluster, tenant, job, build, branch, payload)
	if err != nil {
		t.Fatalf("insert run: %v", err)
	}
	return id
}

func TestRunOfBuildReadsItsCluster(t *testing.T) {
	pool := freshPool(t)
	ctx := context.Background()
	core := insertRun(t, pool, "core", "edge", "edge/build", 7, "", "", runClock)
	member := insertRun(t, pool, "member-b", "edge", "edge/build", 7, "", "", runClock)
	if _, err := pool.Exec(ctx, `UPDATE varroa.runs SET scm_revision = CASE WHEN cluster = 'core' THEN 'head-core' ELSE 'head-member' END WHERE build_number = 7`); err != nil {
		t.Fatal(err)
	}
	s := New(pool, nil)
	if run, err := s.RunOfBuild(ctx, "core", "edge", "edge/build", 7); err != nil || run.ID != core || run.Revision != "head-core" {
		t.Fatalf("core run = %+v, %v; want %s at head-core", run, err, core)
	}
	if run, err := s.RunOfBuild(ctx, "member-b", "edge", "edge/build", 7); err != nil || run.ID != member || run.Revision != "head-member" {
		t.Fatalf("member-b run = %+v, %v; want %s at head-member", run, err, member)
	}
}

func TestJobBranch(t *testing.T) {
	const job = "edge/build"
	// row is one run of the job. age is the number of hours before runClock.
	type row struct {
		build          int64
		branch, source string
		age            int
	}
	// silent returns n runs that hold no branch, the newest one hour before runClock.
	silent := func(n int) []row {
		out := make([]row, 0, n)
		for i := range n {
			out = append(out, row{build: int64(100 + i), age: i + 1})
		}
		return out
	}
	cases := []struct {
		name string
		runs []row
		want string
	}{
		{name: "branch of the newest run", runs: []row{{build: 1, branch: "varroa/a/4d2a6c8e0f17"}}, want: "varroa/a/4d2a6c8e0f17"},
		{name: "source branch before the branch", runs: []row{{build: 1, branch: "PR-58", source: "varroa/a/4d2a6c8e0f17"}}, want: "varroa/a/4d2a6c8e0f17"},
		{name: "newest run without a value, older run with one", runs: []row{
			{build: 2, age: 0}, {build: 1, branch: "varroa/a/4d2a6c8e0f17", age: 1},
		}, want: "varroa/a/4d2a6c8e0f17"},
		{name: "run 21 is not read", runs: append(silent(20), row{build: 1, branch: "varroa/a/4d2a6c8e0f17", age: 30}), want: ""},
		{name: "no run and no value", runs: nil, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := freshPool(t)
			ctx := context.Background()
			for _, r := range tc.runs {
				insertRun(t, pool, "core", "edge", job, r.build, r.branch, r.source, runClock.Add(-time.Duration(r.age)*time.Hour))
			}
			got, err := New(pool, nil).JobBranch(ctx, "core", "edge", job)
			if err != nil || got != tc.want {
				t.Fatalf("JobBranch = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestJobBranchReadsTheInventoryOfItsParent(t *testing.T) {
	pool := freshPool(t)
	ctx := context.Background()
	const heads = `[{"job_path":"edge/org/PR-58","name":"PR-58","change_request":{"source_branch":"varroa/a/4d2a6c8e0f17"}}]`
	_, err := pool.Exec(ctx, `
		INSERT INTO varroa.job_branch_projects (cluster, namespace, cell, tenant, job_path, observed_at, heads)
		VALUES ('core', 'ns-a', 'cell-a', 'edge', 'edge/org', now(), $1::jsonb)`, heads)
	if err != nil {
		t.Fatalf("insert inventory: %v", err)
	}
	s := New(pool, nil)
	if got, err := s.JobBranch(ctx, "core", "edge", "edge/org/PR-58"); err != nil || got != "varroa/a/4d2a6c8e0f17" {
		t.Fatalf("JobBranch on core = %q, %v; want the source branch", got, err)
	}
	if got, err := s.JobBranch(ctx, "member-b", "edge", "edge/org/PR-58"); err != nil || got != "" {
		t.Fatalf("JobBranch on member-b = %q, %v; want no branch", got, err)
	}
}

func TestLivePlacement(t *testing.T) {
	// row is one placement row of the tenant "edge".
	type row struct {
		cluster, cell string
		generation    int64
	}
	for _, tc := range []struct {
		name string
		rows []row
		want string
	}{
		{"a live row", []row{{"member-a", "cell-a", 3}}, "member-a"},
		{"a row that a teardown left", []row{{"member-a", "cell-a", 0}}, ""},
		{"a row with no cell", []row{{"member-a", "", 2}}, ""},
		{"a torn-down row beside a live row", []row{{"member-a", "cell-a", 0}, {"member-b", "cell-b", 1}}, "member-b"},
		{"the highest generation wins", []row{{"member-a", "cell-a", 2}, {"member-b", "cell-b", 5}}, "member-b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := freshPool(t)
			ctx := context.Background()
			for _, r := range tc.rows {
				if _, err := pool.Exec(ctx, `
					INSERT INTO varroa.tenant_placements (cluster, tenant, namespace, cell, generation)
					VALUES ($1, 'edge', 'ns-a', $2, $3)`, r.cluster, r.cell, r.generation); err != nil {
					t.Fatalf("insert placement: %v", err)
				}
			}
			cluster, ok, err := New(pool, nil).LivePlacement(ctx, "edge")
			if err != nil || cluster != tc.want || ok != (tc.want != "") {
				t.Fatalf("LivePlacement = %q, %v, %v; want %q", cluster, ok, err, tc.want)
			}
		})
	}
}
