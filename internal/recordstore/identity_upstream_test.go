package recordstore

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

func TestUpstreamTenant(t *testing.T) {
	t.Parallel()
	pool, db := setupLedgerPool(t)
	want := func(what string, run uuid.UUID, tenant string) {
		t.Helper()
		got, err := upstreamTenantOf(context.Background(), pool, run)
		if err != nil || got != tenant {
			t.Errorf("%s: %q, %v, want %q", what, got, err, tenant)
		}
	}
	seed := func(key string, edit func(*ClaimRequest)) uuid.UUID {
		t.Helper()
		req := newTestClaimRequest(key, 0)
		if edit != nil {
			edit(&req)
		}
		return uuid.MustParse(mustGrant(t, NewLedger(pool, nil), req).RunID)
	}
	rerun := func(scheme string, source uuid.UUID) string {
		if scheme == "retry" {
			return "retry:" + source.String()
		}
		return scheme + ":" + source.String() + ":" + newTestUUIDv7String()
	}

	producer := seed("manual:producer", func(r *ClaimRequest) { r.Tenant, r.JobPath = "platform", "platform/release" })
	key := "upstream:" + producer.String() + ":s1"
	seedUpstreamOrigin(t, pool, key)
	triggered := seed(key, nil)
	want("a build that another tenant started", triggered, "platform")
	want("a manual build", seed("manual:own", nil), testTenant)
	want("a cron build", seed("cron:"+testJobPath+":2030-01-01T00:00Z", nil), testTenant)
	want("a run with no row", uuid.Must(uuid.NewV7()), identity.UnknownTenant)

	want("a forged key", seed("upstream:"+producer.String()+":s2", nil), identity.UnknownTenant)
	for i, origin := range [][3]string{
		{"member-b", testTenant, testJobPath}, {testCluster, "billing", testJobPath}, {testCluster, testTenant, "acme/other"},
	} {
		key := "upstream:" + producer.String() + ":x" + string(rune('0'+i))
		recordTestOrigin(t, pool, key, origin[0], origin[1], origin[2])
		want("the origin row of "+strings.Join(origin[:], " "), seed(key, nil), identity.UnknownTenant)
	}
	gone := "upstream:" + newTestUUIDv7String() + ":s1"
	seedUpstreamOrigin(t, pool, gone)
	want("a producer with no row", seed(gone, nil), identity.UnknownTenant)

	for _, scheme := range []string{"retry", "replay", "restart"} {
		once := seed(rerun(scheme, triggered), nil)
		want("a "+scheme, once, "platform")
		want("a "+scheme+" of a lost source", seed(rerun(scheme, uuid.Must(uuid.NewV7())), nil), identity.UnknownTenant)
		otherJob := seed("manual:other-"+scheme, func(r *ClaimRequest) { r.JobPath = "acme/other" })
		want("a "+scheme+" of another job", seed(rerun(scheme, otherJob), nil), identity.UnknownTenant)
		want("a "+scheme+" of another tenant", seed(rerun(scheme, producer), nil), identity.UnknownTenant)
	}

	// Sources of three kinds: the eighth counts, and the ninth does not.
	last := triggered
	for i := range maxRunSources {
		last = seed(rerun([]string{"restart", "replay", "retry"}[i%3], last), nil)
	}
	want("eight sources", last, "platform")
	want("nine sources", seed(rerun("restart", last), nil), identity.UnknownTenant)

	// A key that names no valid run must give an answer and no error of the cast.
	for _, bad := range []string{"retry:x", "restart:" + strings.Repeat("0", 36) + ":y", "replay:" + producer.String()[:35] + ":z"} {
		if _, err := db.Exec(`UPDATE varroa.run_intents SET intent_key = $2 WHERE run_id = $1`, last, bad); err != nil {
			t.Fatal(err)
		}
		want(bad, last, identity.UnknownTenant)
	}
}

// TestIdentityQueriesUseIndexes reads the plans for a job with many builds. Each
// step must read one row by the run identifier, and not each build of the job.
func TestIdentityQueriesUseIndexes(t *testing.T) {
	t.Parallel()
	_, db := setupLedgerPool(t)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`
		INSERT INTO varroa.run_intents (intent_key, run_id, created_at, cluster, namespace, tenant, job_path, build_number, state)
		SELECT 'manual:' || n, gen_random_uuid(), now(), $1, $2, $3, $4, n, 'CONSUMED' FROM generate_series(1, 5000) n`,
		testCluster, testNamespace, testTenant, testJobPath); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`ANALYZE varroa.run_intents`); err != nil {
		t.Fatal(err)
	}
	for name, query := range map[string]string{"upstream": upstreamSourcesSQL, "mark": markedSourcesSQL} {
		rows, err := tx.Query(`EXPLAIN `+query, uuid.Must(uuid.NewV7()))
		if err != nil {
			t.Fatal(err)
		}
		var plan strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan.WriteString(line + "\n")
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		_ = rows.Close()
		if got := plan.String(); strings.Count(got, "using run_intents_run_id_key") != 2 || strings.Contains(got, "Seq Scan") {
			t.Errorf("%s: a step uses no index:\n%s", name, got)
		}
	}
}
