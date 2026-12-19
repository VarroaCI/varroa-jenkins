package recordstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// TestReplaceNULEscapes pins the rewrite of a NUL escape in raw JSON. Each
// backslash starts a pair with the next byte, so an escaped backslash before
// the letters u0000 stays as it is.
func TestReplaceNULEscapes(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"no escape", `{"a":"b"}`, `{"a":"b"}`},
		{"NUL escape", `{"a":"x\u0000y"}`, `{"a":"x\ufffdy"}`},
		{"NUL escape in a key", `{"\u0000":1}`, `{"\ufffd":1}`},
		{"two NUL escapes", `["\u0000\u0000"]`, `["\ufffd\ufffd"]`},
		{"NUL escape before a digit", `{"a":"\u00001"}`, `{"a":"\ufffd1"}`},
		{"escaped backslash before u0000", `{"a":"x\\u0000y"}`, `{"a":"x\\u0000y"}`},
		{"two escaped backslashes before u0000", `{"a":"\\\\u0000"}`, `{"a":"\\\\u0000"}`},
		{"escaped backslash, then a NUL escape", `{"a":"\\\u0000"}`, `{"a":"\\\ufffd"}`},
		{"escaped quote, then a NUL escape", `{"a":"\"\u0000"}`, `{"a":"\"\ufffd"}`},
		{"other control escape", `{"a":"\u0001"}`, `{"a":"\u0001"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := []byte(tc.in)
			got := replaceNULEscapes(in)
			if string(got) != tc.want {
				t.Fatalf("replaceNULEscapes(%s) = %s, want %s", tc.in, got, tc.want)
			}
			if string(in) != tc.in {
				t.Fatalf("replaceNULEscapes changed its input to %s", in)
			}
			if !json.Valid(got) {
				t.Fatalf("replaceNULEscapes(%s) = %s, which is not valid JSON", tc.in, got)
			}
		})
	}
}

// startIngestHarness starts an embedded NATS server with the builds stream
// and runs the recorder consumer over a fresh database until the test ends.
func startIngestHarness(t *testing.T) (*pgxpool.Pool, *sql.DB, *bus.Conn) {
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
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		_ = RunIngestConsumer(ctx, conn, NewIngester(pool, conn, nil), nil, time.Hour, nil)
	}()
	return pool, db, conn
}

// TestIngestConsumerStoresANULInAStageName asserts that a stage name with a
// NUL character is stored with U+FFFD in its place.
func TestIngestConsumerStoresANULInAStageName(t *testing.T) {
	t.Parallel()

	pool, db, conn := startIngestHarness(t)
	runID := seedGrantedIntent(t, pool, "manual:nul-stage")
	publishBuildEvent(t, conn, newTestEnvelope(t, runID, "manual:nul-stage", KindRunStage, RunStagePayload{
		StageID: "node-1", Name: "Build\x00x", NodeType: "stage", Status: "IN_PROGRESS",
	}))

	waitForRow(t, func() bool {
		var name string
		err := db.QueryRow(`SELECT name FROM varroa.run_stages WHERE run_id = $1 AND stage_id = 'node-1'`, runID).Scan(&name)
		return err == nil && name == "Build\uFFFDx"
	})
}

// TestIngestConsumerStoresANULInAParameterValue asserts that a parameter
// value with a NUL character is stored with U+FFFD in its place, and that
// the run starts. The value Q holds an escaped backslash and the letters
// u0000, which hold no NUL character and stay as they are.
func TestIngestConsumerStoresANULInAParameterValue(t *testing.T) {
	t.Parallel()

	pool, db, conn := startIngestHarness(t)
	runID := seedGrantedIntent(t, pool, "manual:nul-param")
	buildNumber := int64(1)
	publishBuildEvent(t, conn, newTestEnvelope(t, runID, "manual:nul-param", KindRunStarted, RunStartedPayload{
		BuildNumber: &buildNumber,
		Params:      json.RawMessage(`{"P":"a\u0000b","Q":"c\\u0000d"}`),
	}))

	waitForRow(t, func() bool {
		var status, p, q string
		err := db.QueryRow(`SELECT status, params->>'P', params->>'Q' FROM varroa.runs WHERE run_id = $1`, runID).Scan(&status, &p, &q)
		return err == nil && status == StatusRunning && p == "a\uFFFDb" && q == `c\u0000d`
	})
}

// TestIngestConsumerStoresEveryRowOfAnInventoryWithANUL sends a schedule
// envelope of two tenants. The spec of one row holds a NUL character in a
// comment line. Both rows are stored, so the other tenant keeps its row.
func TestIngestConsumerStoresEveryRowOfAnInventoryWithANUL(t *testing.T) {
	t.Parallel()

	_, db, conn := startIngestHarness(t)
	publishBuildEvent(t, conn, newJobScheduleEnvelope(t, jsTestCell, time.Now().UTC(), JobSchedulesPayload{
		Hash: "h1",
		Rows: []JobScheduleRowInput{
			{Tenant: "alpha", JobPath: "alpha/app", TriggerType: "cron", Spec: "H * * * *"},
			{Tenant: "beta", JobPath: "beta/app", TriggerType: "cron", Spec: "H * * * *\n# owner \x00x"},
		},
	}))

	waitForRow(t, func() bool {
		specs := map[string]string{}
		rows, err := db.Query(`SELECT tenant, spec FROM varroa.job_schedules WHERE cell = $1`, jsTestCell)
		if err != nil {
			return false
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var tenant, spec string
			if rows.Scan(&tenant, &spec) != nil {
				return false
			}
			specs[tenant] = spec
		}
		return len(specs) == 2 && specs["alpha"] == "H * * * *" && specs["beta"] == "H * * * *\n# owner \uFFFDx"
	})
}

// TestIngestConsumerRetriesARetryableDatabaseError raises a real Postgres
// error of class 23, 08, and 40 in the stage insert. Each one gets a
// negative acknowledgement, and the message comes back.
func TestIngestConsumerRetriesARetryableDatabaseError(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	installRaiseTrigger(t, db, "run_stages", "name")

	s := startIngestTestServer(t)
	conn, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	if err := EnsureBuildsStream(conn, 1); err != nil {
		t.Fatalf("ensure stream: %v", err)
	}
	if err := EnsureIngestConsumer(conn, bus.BuildsStreamName); err != nil {
		t.Fatalf("ensure consumer: %v", err)
	}
	sub, err := conn.PullSubscribe(bus.BuildsWildcard, bus.BuildsStreamName, RecorderConsumerName)
	if err != nil {
		t.Fatalf("pull subscribe: %v", err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	terminated := terminatedAdvisories(t, conn, bus.BuildsStreamName, RecorderConsumerName)
	ingester := NewIngester(pool, conn, nil)
	ctx := context.Background()

	for _, code := range []string{"23505", "08006", "40001"} {
		intentKey := "manual:raise-" + code
		runID := seedGrantedIntent(t, pool, intentKey)
		publishBuildEvent(t, conn, newTestEnvelope(t, runID, intentKey, KindRunStage, RunStagePayload{
			StageID: "node-1", Name: "raise:" + code, NodeType: "stage", Status: "IN_PROGRESS",
		}))
		msg := fetchOne(t, sub)
		logger, logs := newLogCapture()
		replies := ackReplies(t, conn, msg)
		handleIngestMessage(ctx, ingester, nil, time.Hour, logger, msg)
		assertNakBackoff(t, replies, code)

		// A negative acknowledgement redelivers after the one-second floor.
		again := fetchOne(t, sub)
		if n := deliveries(t, again); n != 2 {
			t.Fatalf("SQLSTATE %s: delivery %d, want the second delivery of the same message", code, n)
		}
		assertNotTerminated(t, terminated, code)
		if !strings.Contains(logs.String(), "retryable ingest failure") || !strings.Contains(logs.String(), code) {
			t.Fatalf("SQLSTATE %s: want the retry line with the code; log:\n%s", code, logs.String())
		}
		_ = again.Ack()
	}
}
