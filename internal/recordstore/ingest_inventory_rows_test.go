package recordstore

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// refusedInventoryRowMessage is the Error line of a refused inventory row.
const refusedInventoryRowMessage = "job inventory row refused by the database; the other rows are stored"

// startLoggedIngest runs the recorder consumer over a fresh database until
// the test ends, and captures its log. A nil pub publishes no activity.
func startLoggedIngest(t *testing.T, pub *activity.Publisher) (*sql.DB, *bus.Conn, *logCapture) {
	t.Helper()
	pool, db := setupLedgerPool(t)
	s := startIngestTestServer(t)
	conn, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	if err := EnsureBuildsStream(conn, 1); err != nil {
		t.Fatalf("ensure stream: %v", err)
	}
	ingester := NewIngester(pool, conn, nil)
	ingester.SetActivityPublisher(pub)
	logger, logs := newLogCapture()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		_ = RunIngestConsumer(ctx, conn, ingester, nil, time.Hour, logger)
	}()
	return db, conn, logs
}

// waitForEmptyBuildsStream waits until the consumer has acknowledged or
// terminated every published message.
func waitForEmptyBuildsStream(t *testing.T, conn *bus.Conn) {
	t.Helper()
	waitForRow(t, func() bool {
		info, err := conn.JetStream().StreamInfo(bus.BuildsStreamName)
		return err == nil && info.State.Msgs == 0
	})
}

// queryStrings answers the one text column of every row that query returns.
func queryStrings(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.Query(query, args...)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("scan %q: %v", query, err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read %q: %v", query, err)
	}
	return out
}

// TestIngestConsumerLeavesOutARefusedScheduleRow sends two schedule sets of a
// cell that hosts two tenants. The second set holds one row of tenant alpha
// that Postgres refuses, because an indexed value is too large. Tenant beta
// still gets its new trigger and loses its removed trigger.
func TestIngestConsumerLeavesOutARefusedScheduleRow(t *testing.T) {
	t.Parallel()

	longPath := "alpha/" + randomHex(t, 2000)
	tests := []struct {
		name        string
		refused     JobScheduleRowInput
		wantJobPath string
		wantBytes   string
	}{
		{
			name:        "long job path",
			refused:     JobScheduleRowInput{Tenant: "alpha", JobPath: longPath, TriggerType: "cron", Spec: "H * * * *"},
			wantJobPath: " jobPath=" + longPath[:maxLoggedJobPathBytes] + " ",
			wantBytes:   " jobPathBytes=4006 ",
		},
		{
			// The first set stores a row under this same key.
			name: "long upstream job",
			refused: JobScheduleRowInput{Tenant: "alpha", JobPath: "alpha/app", TriggerType: "varroa-upstream",
				UpstreamTenant: "beta", UpstreamJob: randomHex(t, 3000), UpstreamResult: "SUCCESS"},
			wantJobPath: " jobPath=alpha/app ",
			wantBytes:   " jobPathBytes=9 ",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			db, conn, logs := startLoggedIngest(t, nil)
			t1 := time.Now().UTC().Add(-time.Minute)
			publishBuildEvent(t, conn, newJobScheduleEnvelope(t, jsTestCell, t1, JobSchedulesPayload{
				Hash: "h1",
				Rows: []JobScheduleRowInput{
					{Tenant: "alpha", JobPath: "alpha/app", TriggerType: "varroa-upstream",
						UpstreamTenant: "beta", UpstreamJob: "beta/kept", UpstreamResult: "SUCCESS"},
					{Tenant: "beta", JobPath: "beta/kept", TriggerType: "cron", Spec: "old"},
					{Tenant: "beta", JobPath: "beta/removed", TriggerType: "cron", Spec: "H * * * *"},
				},
			}))
			waitForRow(t, func() bool { return countJobScheduleRows(t, db) == 3 })

			second := newJobScheduleEnvelope(t, jsTestCell, t1.Add(time.Minute), JobSchedulesPayload{
				Hash: "h2",
				Rows: []JobScheduleRowInput{
					{Tenant: "beta", JobPath: "beta/kept", TriggerType: "cron", Spec: "new"},
					tc.refused,
					{Tenant: "beta", JobPath: "beta/added", TriggerType: "cron", Spec: "H * * * *"},
				},
			})
			publishBuildEvent(t, conn, second)
			waitForEmptyBuildsStream(t, conn)

			got := queryStrings(t, db, `SELECT job_path || '=' || spec FROM varroa.job_schedules ORDER BY job_path`)
			want := []string{"beta/added=H * * * *", "beta/kept=new"}
			if !slices.Equal(got, want) {
				t.Fatalf("stored rows = %.300q, want %q", got, want)
			}
			var watermark time.Time
			if err := db.QueryRow(`SELECT observed_at FROM varroa.job_schedule_cells WHERE cell = $1 AND NOT schedules_truncated`,
				jsTestCell).Scan(&watermark); err != nil {
				t.Fatalf("read watermark: %v", err)
			}
			if !watermark.Equal(second.OccurredAt) {
				t.Fatalf("watermark = %v, want %v", watermark, second.OccurredAt)
			}

			assertErrorLogged(t, logs.String(), refusedInventoryRowMessage, "54000")
			for _, field := range []string{" tenant=alpha ", tc.wantJobPath, tc.wantBytes, " triggerType=" + tc.refused.TriggerType + " "} {
				if !strings.Contains(logs.String(), field) {
					t.Fatalf("the log holds no field %.300q; log:\n%.2000s", field, logs.String())
				}
			}
		})
	}
}

// TestIngestConsumerLeavesOutARefusedBranchProject sends a branch set with
// one refused project between two valid projects. Each project holds a failed
// scan. The refused project stores no row and no scan event, and the recorder
// publishes no event for it.
func TestIngestConsumerLeavesOutARefusedBranchProject(t *testing.T) {
	t.Parallel()

	pub, activityConn := newActivityStreamPublisher(t)
	db, conn, logs := startLoggedIngest(t, pub)

	now := time.Now().UTC()
	project := func(tenant, jobPath string) JobBranchProjectInput {
		p := oneBranchProject(jobPath)
		p.Tenant = tenant
		p.LastScan = &BranchScanInput{ScanID: "scan-" + tenant, State: "failed", Result: "FAILURE", EndedAt: now.Format(time.RFC3339)}
		return p
	}
	publishBuildEvent(t, conn, newJobBranchesEnvelope(t, jsTestCell, now, JobBranchesPayload{
		Hash: "h1",
		Projects: []JobBranchProjectInput{
			project("beta", "beta/first"),
			project("alpha", "alpha/"+randomHex(t, 3000)),
			project("gamma", "gamma/last"),
		},
	}))
	waitForEmptyBuildsStream(t, conn)

	want := []string{"beta/first", "gamma/last"}
	if got := queryStrings(t, db, `SELECT job_path FROM varroa.job_branch_projects ORDER BY job_path`); !slices.Equal(got, want) {
		t.Fatalf("stored projects = %.300q, want %q", got, want)
	}
	if got := queryStrings(t, db, `SELECT item_path FROM varroa.activity ORDER BY item_path`); !slices.Equal(got, want) {
		t.Fatalf("stored scan events = %.300q, want %q", got, want)
	}
	events := storedActivityEvents(t, pub, activityConn)
	published := make([]string, 0, len(events))
	for _, e := range events {
		published = append(published, e.ItemPath)
	}
	slices.Sort(published)
	if !slices.Equal(published, want) {
		t.Fatalf("published scan events = %.300q, want %q", published, want)
	}
	assertErrorLogged(t, logs.String(), refusedInventoryRowMessage, "54000")
}

// TestCutLogValue pins the cut of a long job path in a log line.
func TestCutLogValue(t *testing.T) {
	t.Parallel()

	exact := strings.Repeat("a", maxLoggedJobPathBytes)
	tests := []struct{ name, in, want string }{
		{"short", "acme/app", "acme/app"},
		{"at the limit", exact, exact},
		{"past the limit", exact + "b", exact},
		{"character across the limit", exact[1:] + "é", exact[1:]},
	}
	for _, tc := range tests {
		if got := cutLogValue(tc.in); got != tc.want {
			t.Errorf("%s: cutLogValue answers %d bytes, want %d", tc.name, len(got), len(tc.want))
		}
	}
}
