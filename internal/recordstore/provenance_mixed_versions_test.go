package recordstore

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// drainAsOldRecorder handles count messages with the handler of the recorder.
// It gives run.provenance a kind that this version does not know, so the
// handler answers as a recorder does that does not know run.provenance.
func drainAsOldRecorder(t *testing.T, conn *bus.Conn, g *Ingester, count int) {
	t.Helper()
	if err := EnsureIngestConsumer(conn, bus.BuildsStreamName); err != nil {
		t.Fatalf("ensure consumer: %v", err)
	}
	sub, err := conn.PullSubscribe(bus.BuildsWildcard, bus.BuildsStreamName, RecorderConsumerName)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer func() { _ = sub.Unsubscribe() }()

	deadline := time.Now().Add(waitForRowTimeout)
	for handled := 0; handled < count; {
		if time.Now().After(deadline) {
			t.Fatalf("handled %d messages, want %d", handled, count)
		}
		msgs, err := conn.DrainConsumer(sub, count-handled)
		if err != nil && !errors.Is(err, nats.ErrTimeout) {
			t.Fatalf("drain: %v", err)
		}
		for _, msg := range msgs {
			handled++
			var env IngestEnvelope
			if err := json.Unmarshal(msg.Data, &env); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if env.Kind == KindRunProvenance {
				env.Kind = "run.provenance.next"
				if msg.Data, err = json.Marshal(env); err != nil {
					t.Fatalf("encode: %v", err)
				}
			}
			handleIngestMessage(context.Background(), g, nil, 24*time.Hour, slog.Default(), msg)
		}
	}
}

// TestNoRecordAfterAnOldRecorder asserts the result of a cell that rolls
// before the recorder. The old recorder drops the provenance event and stores
// the later events. A recorder of the present version that takes over gets no
// second delivery, so the six columns stay empty.
func TestNoRecordAfterAnOldRecorder(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	const key = "manual:old-recorder"
	runID := seedGrantedIntent(t, pool, key)

	s := startIngestTestServer(t)
	conn, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	if err := EnsureBuildsStream(conn, 1); err != nil {
		t.Fatalf("ensure stream: %v", err)
	}
	g := NewIngester(pool, conn, nil)

	buildNumber, revisionOfSource, result := int64(1), "bbb222", "SUCCESS"
	publishBuildEvent(t, conn, newTestEnvelope(t, runID, key, KindRunStarted, RunStartedPayload{BuildNumber: &buildNumber}))
	publishBuildEvent(t, conn, newTestEnvelope(t, runID, key, KindRunProvenance, trustedPayload()))
	publishBuildEvent(t, conn, newTestEnvelope(t, runID, key, KindRunSource, RunSourcePayload{Seq: 3, SCMRevision: &revisionOfSource}))
	drainAsOldRecorder(t, conn, g, 3)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		_ = RunIngestConsumer(ctx, conn, g, nil, 24*time.Hour, nil)
	}()
	publishBuildEvent(t, conn, newTestEnvelope(t, runID, key, KindRunCompleted, RunCompletedPayload{Result: &result}))

	var status, revision string
	waitForRow(t, func() bool {
		err := db.QueryRow(`SELECT status, COALESCE(scm_revision, '') FROM varroa.runs WHERE run_id = $1`, runID).
			Scan(&status, &revision)
		return err == nil && status == StatusCompleted
	})
	if revision != "bbb222" {
		t.Errorf("scm_revision = %q, want the value of the later event", revision)
	}
	waitForAllAcked(t, conn)
	if got := readProvenance(t, db, runID); got != (storedProvenance{}) {
		t.Fatalf("columns = %+v, want six empty columns", got)
	}

	// The dropped event was a correct record of the owner of the run, so only
	// the old recorder is the cause of the empty columns.
	mustApply(t, g, newTestEnvelope(t, runID, key, KindRunProvenance, trustedPayload()))
	if got := readProvenance(t, db, runID); got != trustedColumns {
		t.Fatalf("columns = %+v, want %+v", got, trustedColumns)
	}
}
