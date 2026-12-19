package recordstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// TestActivityRecorderConsumerConfig asserts D3's consumer shape:
// DeliverAll, AckExplicit, a 30s ack wait, unlimited delivery, the
// shared durable name, and the 256-message fetch batch this change
// chooses.
func TestActivityRecorderConsumerConfig(t *testing.T) {
	cfg := activityRecorderConsumerConfig()
	if cfg.Durable != "activity-recorder" {
		t.Fatalf("durable = %q, want activity-recorder", cfg.Durable)
	}
	if cfg.DeliverPolicy != nats.DeliverAllPolicy {
		t.Fatalf("deliver policy = %v, want DeliverAllPolicy", cfg.DeliverPolicy)
	}
	if cfg.AckPolicy != nats.AckExplicitPolicy {
		t.Fatalf("ack policy = %v, want AckExplicitPolicy", cfg.AckPolicy)
	}
	if cfg.AckWait != 30*time.Second {
		t.Fatalf("ack wait = %v, want 30s", cfg.AckWait)
	}
	if cfg.MaxDeliver != -1 {
		t.Fatalf("max deliver = %d, want -1 (unlimited)", cfg.MaxDeliver)
	}
	if activityFetchBatch != 256 {
		t.Fatalf("fetch batch = %d, want 256", activityFetchBatch)
	}
}

// metricValue sums every data point of the named counter across a
// fresh collection.
func metricValue(t *testing.T, reader *sdkmetric.ManualReader, name string) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect: %v", err)
	}
	var total int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			switch data := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range data.DataPoints {
					total += dp.Value
				}
			}
		}
	}
	return total
}

// TestActivityConsumerInsertsRow asserts a well-formed event is stored
// and acknowledged.
func TestActivityConsumerInsertsRow(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)

	mp := noop.NewMeterProvider()

	s := startIngestTestServer(t)
	conn, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	if err := EnsureActivityStream(conn, 1); err != nil {
		t.Fatalf("ensure activity stream: %v", err)
	}
	metrics, err := NewActivityMetrics(mp, conn, bus.ActivityStreamName, ActivityRecorderConsumerName)
	if err != nil {
		t.Fatalf("new activity metrics: %v", err)
	}
	ingester := NewActivityIngester(pool)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = RunActivityIngestConsumer(ctx, conn, ingester, metrics, 30*24*time.Hour, nil) }()

	e := activity.Event{
		Cluster: "core", Namespace: "jenkins", Controller: "foo", Source: "operator",
		Type: "controller.created", Message: "created", Timestamp: time.Now().UTC(),
	}
	publishActivityEvent(t, conn, "foo", e)

	waitForRow(t, func() bool {
		var count int
		_ = db.QueryRowContext(ctx, "SELECT count(*) FROM varroa.activity WHERE type = 'controller.created'").Scan(&count)
		return count == 1
	})
}

// TestActivityConsumerDuplicateRedelivery asserts a redelivered event
// is acknowledged and counted as a duplicate, without a second row.
func TestActivityConsumerDuplicateRedelivery(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)

	mp, reader := newTestMeterProvider(t)

	s := startIngestTestServer(t)
	conn, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	if err := EnsureActivityStream(conn, 1); err != nil {
		t.Fatalf("ensure activity stream: %v", err)
	}
	metrics, err := NewActivityMetrics(mp, conn, bus.ActivityStreamName, ActivityRecorderConsumerName)
	if err != nil {
		t.Fatalf("new activity metrics: %v", err)
	}
	ingester := NewActivityIngester(pool)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = RunActivityIngestConsumer(ctx, conn, ingester, metrics, 30*24*time.Hour, nil) }()

	e := activity.Event{
		Cluster: "core", Namespace: "jenkins", Controller: "dup", Source: "operator",
		Type: "controller.created", Message: "created", Timestamp: time.Now().UTC(),
	}
	publishActivityEvent(t, conn, "dup", e)
	publishActivityEvent(t, conn, "dup", e)

	waitForRow(t, func() bool {
		var count int
		_ = db.QueryRowContext(ctx, "SELECT count(*) FROM varroa.activity WHERE controller = 'dup'").Scan(&count)
		return count == 1
	})
	waitForRow(t, func() bool { return metricValue(t, reader, "recorder_activity_duplicate_total") >= 1 })
}

// TestActivityConsumerExpiredEventDropped asserts an event older than
// the configured retention is acknowledged, counted expired, and writes
// no row.
func TestActivityConsumerExpiredEventDropped(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)

	mp, reader := newTestMeterProvider(t)

	s := startIngestTestServer(t)
	conn, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	if err := EnsureActivityStream(conn, 1); err != nil {
		t.Fatalf("ensure activity stream: %v", err)
	}
	metrics, err := NewActivityMetrics(mp, conn, bus.ActivityStreamName, ActivityRecorderConsumerName)
	if err != nil {
		t.Fatalf("new activity metrics: %v", err)
	}
	ingester := NewActivityIngester(pool)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = RunActivityIngestConsumer(ctx, conn, ingester, metrics, 30*24*time.Hour, nil) }()

	e := activity.Event{
		Cluster: "core", Namespace: "jenkins", Controller: "old", Source: "operator",
		Type: "controller.created", Message: "created",
		Timestamp: time.Now().UTC().Add(-40 * 24 * time.Hour),
	}
	publishActivityEvent(t, conn, "old", e)

	waitForRow(t, func() bool { return metricValue(t, reader, "recorder_activity_expired_total") >= 1 })

	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM varroa.activity WHERE controller = 'old'").Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Fatalf("want no row for an expired event, got %d", count)
	}
}

// TestActivityConsumerUndecodablePayload asserts a message whose payload
// does not decode as an activity event is acknowledged, counted, and
// never stops the consumer from processing the rest of the batch.
func TestActivityConsumerUndecodablePayload(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)

	mp, reader := newTestMeterProvider(t)

	s := startIngestTestServer(t)
	conn, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	if err := EnsureActivityStream(conn, 1); err != nil {
		t.Fatalf("ensure activity stream: %v", err)
	}
	metrics, err := NewActivityMetrics(mp, conn, bus.ActivityStreamName, ActivityRecorderConsumerName)
	if err != nil {
		t.Fatalf("new activity metrics: %v", err)
	}
	ingester := NewActivityIngester(pool)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = RunActivityIngestConsumer(ctx, conn, ingester, metrics, 30*24*time.Hour, nil) }()

	if err := conn.Publish("activity.core.jenkins.bad", []byte("not json")); err != nil {
		t.Fatalf("publish: %v", err)
	}

	e := activity.Event{
		Cluster: "core", Namespace: "jenkins", Controller: "after-bad", Source: "operator",
		Type: "controller.created", Message: "created", Timestamp: time.Now().UTC(),
	}
	publishActivityEvent(t, conn, "after-bad", e)

	waitForRow(t, func() bool { return metricValue(t, reader, "recorder_activity_unknown_total") >= 1 })
	waitForRow(t, func() bool {
		var count int
		_ = db.QueryRowContext(ctx, "SELECT count(*) FROM varroa.activity WHERE controller = 'after-bad'").Scan(&count)
		return count == 1
	})
}

// TestActivityConsumerCreatesMissingPartition asserts an event whose
// month has no partition yet still gets stored: the consumer creates
// that month's partition and retries the insert once.
func TestActivityConsumerCreatesMissingPartition(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)

	mp := noop.NewMeterProvider()

	s := startIngestTestServer(t)
	conn, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	if err := EnsureActivityStream(conn, 1); err != nil {
		t.Fatalf("ensure activity stream: %v", err)
	}
	metrics, err := NewActivityMetrics(mp, conn, bus.ActivityStreamName, ActivityRecorderConsumerName)
	if err != nil {
		t.Fatalf("new activity metrics: %v", err)
	}
	ingester := NewActivityIngester(pool)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = RunActivityIngestConsumer(ctx, conn, ingester, metrics, 365*24*time.Hour, nil) }()

	// migration 00002 creates only the previous, current, and next two
	// months. Five months out has no partition yet.
	ts := time.Now().UTC().AddDate(0, 5, 0)
	e := activity.Event{
		Cluster: "core", Namespace: "jenkins", Controller: "future", Source: "operator",
		Type: "controller.created", Message: "created", Timestamp: ts,
	}
	publishActivityEvent(t, conn, "future", e)

	waitForRow(t, func() bool {
		var count int
		_ = db.QueryRowContext(ctx, "SELECT count(*) FROM varroa.activity WHERE controller = 'future'").Scan(&count)
		return count == 1
	})
}

// TestActivityConsumerLegacySubjectUnattributed asserts a message on a
// pre-cutover three-token subject is stored with whatever cluster its
// payload carries, and is never re-attributed.
func TestActivityConsumerLegacySubjectUnattributed(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)

	s := startIngestTestServer(t)
	conn, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	if err := EnsureActivityStream(conn, 1); err != nil {
		t.Fatalf("ensure activity stream: %v", err)
	}
	metrics, err := NewActivityMetrics(noop.NewMeterProvider(), conn, bus.ActivityStreamName, ActivityRecorderConsumerName)
	if err != nil {
		t.Fatalf("new activity metrics: %v", err)
	}
	ingester := NewActivityIngester(pool)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = RunActivityIngestConsumer(ctx, conn, ingester, metrics, 30*24*time.Hour, nil) }()

	// Legacy payload: no Cluster field at all, and a three-token subject
	// (activity.<namespace>.<controller>) rather than the current
	// cluster-qualified four-token form.
	legacy := activity.Event{
		Namespace: "jenkins", Controller: "legacy-foo", Source: "operator",
		Type: "controller.created", Message: "created", Timestamp: time.Now().UTC(),
	}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := conn.Publish("activity.jenkins.legacy-foo", data); err != nil {
		t.Fatalf("publish legacy: %v", err)
	}

	waitForRow(t, func() bool {
		var cluster string
		err := db.QueryRowContext(ctx, "SELECT cluster FROM varroa.activity WHERE controller = 'legacy-foo'").Scan(&cluster)
		return err == nil && cluster == ""
	})
}

// TestActivityConsumerSubstitutesMessageTimestamp asserts a payload with
// no timestamp gets the JetStream message timestamp, and that the
// substitution is stable across a redelivery: the JetStream message
// timestamp is fixed to when that one stored message was appended, so
// two deliveries of the SAME stored message compute the same EventKey
// and produce one row. This drives handleActivityMessage directly on
// one fetched *nats.Msg, twice, rather than publishing twice — two
// separate publishes would each get their own message timestamp, which
// is not what a redelivery is.
func TestActivityConsumerSubstitutesMessageTimestamp(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)

	s := startIngestTestServer(t)
	conn, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	if err := EnsureActivityStream(conn, 1); err != nil {
		t.Fatalf("ensure activity stream: %v", err)
	}
	if err := conn.EnsureConsumer(bus.ActivityStreamName, ActivityRecorderConsumerName, activityRecorderConsumerConfig()); err != nil {
		t.Fatalf("ensure consumer: %v", err)
	}
	metrics, err := NewActivityMetrics(noop.NewMeterProvider(), conn, bus.ActivityStreamName, ActivityRecorderConsumerName)
	if err != nil {
		t.Fatalf("new activity metrics: %v", err)
	}
	ingester := NewActivityIngester(pool)

	// No Timestamp field: decodes to the zero value.
	untimed := activity.Event{
		Cluster: "core", Namespace: "jenkins", Controller: "untimed", Source: "operator",
		Type: "controller.created", Message: "created",
	}
	data, err := json.Marshal(untimed)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := conn.Publish("activity.core.jenkins.untimed", data); err != nil {
		t.Fatalf("publish: %v", err)
	}

	sub, err := conn.PullSubscribe(bus.ActivityWildcard, bus.ActivityStreamName, ActivityRecorderConsumerName)
	if err != nil {
		t.Fatalf("pull subscribe: %v", err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	var msg *nats.Msg
	waitForRow(t, func() bool {
		msgs, ferr := sub.Fetch(1, nats.MaxWait(time.Second))
		if ferr != nil || len(msgs) != 1 {
			return false
		}
		msg = msgs[0]
		return true
	})

	ctx := context.Background()
	// Deliver the exact same fetched message twice: its JetStream
	// metadata (and therefore its substituted timestamp) is fixed to
	// when it was stored, regardless of how many times it is handled.
	handleActivityMessage(ctx, ingester, metrics, 30*24*time.Hour, nil, msg)
	handleActivityMessage(ctx, ingester, metrics, 30*24*time.Hour, nil, msg)

	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM varroa.activity WHERE controller = 'untimed'").Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 1 {
		t.Fatalf("want one row for two deliveries of the same untimed message, got %d", count)
	}
}

// TestActivityConsumerInsertFailureNotAcked asserts D3's disposition
// table: a message whose insert fails is neither acknowledged nor
// dropped. It handles one fetched message twice — first through an
// ingester whose pool is already closed, so Insert fails and the
// message goes back to the stream unacknowledged (Nak, D3's default
// case), then, after the backoff redelivers it, through a healthy
// ingester that inserts the row and acknowledges.
func TestActivityConsumerInsertFailureNotAcked(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	dsn := requireTestDSN(t)

	brokenPool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open broken pool: %v", err)
	}
	brokenPool.Close() // Closed before use: every Exec on it fails.

	s := startIngestTestServer(t)
	conn, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	if err := EnsureActivityStream(conn, 1); err != nil {
		t.Fatalf("ensure activity stream: %v", err)
	}
	if err := conn.EnsureConsumer(bus.ActivityStreamName, ActivityRecorderConsumerName, activityRecorderConsumerConfig()); err != nil {
		t.Fatalf("ensure consumer: %v", err)
	}
	metrics, err := NewActivityMetrics(noop.NewMeterProvider(), conn, bus.ActivityStreamName, ActivityRecorderConsumerName)
	if err != nil {
		t.Fatalf("new activity metrics: %v", err)
	}

	e := activity.Event{
		Cluster: "core", Namespace: "jenkins", Controller: "insert-fail", Source: "operator",
		Type: "controller.created", Message: "created", Timestamp: time.Now().UTC(),
	}
	publishActivityEvent(t, conn, "insert-fail", e)

	sub, err := conn.PullSubscribe(bus.ActivityWildcard, bus.ActivityStreamName, ActivityRecorderConsumerName)
	if err != nil {
		t.Fatalf("pull subscribe: %v", err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	var msg *nats.Msg
	waitForRow(t, func() bool {
		msgs, ferr := sub.Fetch(1, nats.MaxWait(time.Second))
		if ferr != nil || len(msgs) != 1 {
			return false
		}
		msg = msgs[0]
		return true
	})

	ctx := context.Background()
	logger := slog.Default()
	brokenIngester := NewActivityIngester(brokenPool)
	handleActivityMessage(ctx, brokenIngester, metrics, 30*24*time.Hour, logger, msg)

	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM varroa.activity WHERE controller = 'insert-fail'").Scan(&count); err != nil {
		t.Fatalf("count after failed insert: %v", err)
	}
	if count != 0 {
		t.Fatalf("count after failed insert = %d, want 0 (a failed insert must write no row)", count)
	}

	// A Nak'd message redelivers after the backoff floor; fetch it again
	// and hand it to a healthy ingester.
	var redelivered *nats.Msg
	waitForRow(t, func() bool {
		msgs, ferr := sub.Fetch(1, nats.MaxWait(time.Second))
		if ferr != nil || len(msgs) != 1 {
			return false
		}
		redelivered = msgs[0]
		return true
	})

	goodIngester := NewActivityIngester(pool)
	handleActivityMessage(ctx, goodIngester, metrics, 30*24*time.Hour, logger, redelivered)

	waitForRow(t, func() bool {
		var c int
		_ = db.QueryRowContext(ctx, "SELECT count(*) FROM varroa.activity WHERE controller = 'insert-fail'").Scan(&c)
		return c == 1
	})
}

// TestActivityConsumerStoresAnEventWithANULCharacter asserts that an event
// whose text holds a NUL character is stored and acknowledged. Postgres
// refuses a NUL in text and in jsonb, so the recorder stores U+FFFD in its
// place, in the typed columns and in the payload.
func TestActivityConsumerStoresAnEventWithANULCharacter(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)

	s := startIngestTestServer(t)
	conn, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	if err := EnsureActivityStream(conn, 1); err != nil {
		t.Fatalf("ensure activity stream: %v", err)
	}
	metrics, err := NewActivityMetrics(noop.NewMeterProvider(), conn, bus.ActivityStreamName, ActivityRecorderConsumerName)
	if err != nil {
		t.Fatalf("new activity metrics: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		_ = RunActivityIngestConsumer(ctx, conn, NewActivityIngester(pool), metrics, 30*24*time.Hour, nil)
	}()

	e := activity.Event{
		Cluster: "core", Namespace: "jenkins", Controller: "nul-text", Source: "user", Actor: "alice",
		Type: activity.RunInputAbortedType, Message: "Run r1 input \x00x abort requested",
		ItemPath: "acme/app\x00", Timestamp: time.Now().UTC(),
	}
	publishActivityEvent(t, conn, "nul-text", e)

	const wantMessage = "Run r1 input \uFFFDx abort requested"
	waitForRow(t, func() bool {
		var message, itemPath, payloadMessage string
		err := db.QueryRowContext(ctx, `
			SELECT message, item_path, payload->>'message'
			  FROM varroa.activity WHERE controller = 'nul-text'`).Scan(&message, &itemPath, &payloadMessage)
		return err == nil && message == wantMessage && itemPath == "acme/app\uFFFD" && payloadMessage == wantMessage
	})
	waitForRow(t, func() bool {
		info, err := conn.JetStream().ConsumerInfo(bus.ActivityStreamName, ActivityRecorderConsumerName)
		return err == nil && info.NumPending == 0 && info.NumAckPending == 0
	})
}

// TestActivityConsumerTerminatesAnEventTheDatabaseRefuses asserts that an
// event that Postgres refuses for its data leaves the stream. The cluster
// value is too large for the btree index on that column, so Postgres answers
// SQLSTATE 54000 on every attempt. A redelivery cannot store the event, so
// the recorder terminates the message and does not redeliver it.
func TestActivityConsumerTerminatesAnEventTheDatabaseRefuses(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)

	s := startIngestTestServer(t)
	conn, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	if err := EnsureActivityStream(conn, 1); err != nil {
		t.Fatalf("ensure activity stream: %v", err)
	}
	if err := conn.EnsureConsumer(bus.ActivityStreamName, ActivityRecorderConsumerName, activityRecorderConsumerConfig()); err != nil {
		t.Fatalf("ensure consumer: %v", err)
	}
	metrics, err := NewActivityMetrics(noop.NewMeterProvider(), conn, bus.ActivityStreamName, ActivityRecorderConsumerName)
	if err != nil {
		t.Fatalf("new activity metrics: %v", err)
	}

	// Random bytes do not compress, so the index entry stays above the
	// btree row limit.
	raw := make([]byte, 6000)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("read random bytes: %v", err)
	}
	e := activity.Event{
		Cluster: base64.StdEncoding.EncodeToString(raw), Namespace: "jenkins", Controller: "refused",
		Source: "operator", Type: "controller.created", Message: "created", Timestamp: time.Now().UTC(),
	}
	publishActivityEvent(t, conn, "refused", e)

	sub, err := conn.PullSubscribe(bus.ActivityWildcard, bus.ActivityStreamName, ActivityRecorderConsumerName)
	if err != nil {
		t.Fatalf("pull subscribe: %v", err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	var msg *nats.Msg
	waitForRow(t, func() bool {
		msgs, ferr := sub.Fetch(1, nats.MaxWait(time.Second))
		if ferr != nil || len(msgs) != 1 {
			return false
		}
		msg = msgs[0]
		return true
	})

	terminated := terminatedAdvisories(t, conn, bus.ActivityStreamName, ActivityRecorderConsumerName)

	ctx := context.Background()
	logger, logs := newLogCapture()
	handleActivityMessage(ctx, NewActivityIngester(pool), metrics, 30*24*time.Hour, logger, msg)
	awaitTerminated(t, terminated)
	assertErrorLogged(t, logs.String(), "activity event refused by the database; message terminated", "54000")

	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM varroa.activity WHERE controller = 'refused'").Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Fatalf("count = %d, want 0", count)
	}

	// A negative acknowledgement redelivers after the one-second backoff
	// floor. A terminated message never comes back.
	msgs, ferr := sub.Fetch(1, nats.MaxWait(3*time.Second))
	if ferr == nil && len(msgs) > 0 {
		t.Fatalf("the refused event was delivered again (%d deliveries), want it terminated", deliveries(t, msgs[0]))
	}
	info, err := conn.JetStream().ConsumerInfo(bus.ActivityStreamName, ActivityRecorderConsumerName)
	if err != nil {
		t.Fatalf("consumer info: %v", err)
	}
	if info.NumAckPending != 0 || info.NumPending != 0 {
		t.Fatalf("consumer holds %d pending and %d ack-pending messages, want 0 and 0", info.NumPending, info.NumAckPending)
	}
}

// terminatedAdvisories subscribes to the advisory that the server
// publishes when a consumer terminates a message. Ack and Term both
// remove a message from the pending set, so only this advisory tells
// a termination from an acknowledgement. The subscription is flushed
// before the answer returns, so a later termination is not missed.
func terminatedAdvisories(t *testing.T, conn *bus.Conn, stream, consumer string) <-chan struct{} {
	t.Helper()
	ch := make(chan struct{}, 8)
	sub, err := conn.Subscribe("$JS.EVENT.ADVISORY.CONSUMER.MSG_TERMINATED."+stream+"."+consumer, func(*nats.Msg) {
		ch <- struct{}{}
	})
	if err != nil {
		t.Fatalf("subscribe to terminated advisories: %v", err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	if err := conn.NATSConn().Flush(); err != nil {
		t.Fatalf("flush advisory subscription: %v", err)
	}
	return ch
}

// awaitTerminated fails the test unless a termination advisory arrives.
// An acknowledgement publishes none.
func awaitTerminated(t *testing.T, terminated <-chan struct{}) {
	t.Helper()
	select {
	case <-terminated:
	case <-time.After(5 * time.Second):
		t.Fatal("no terminated advisory: the refused event was acknowledged, not terminated")
	}
}

// logCapture holds every line a consumer logs, for assertions. It is
// safe for the consumer goroutine and the test goroutine to share.
type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *logCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *logCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// newLogCapture returns a logger that writes to a logCapture.
func newLogCapture() (*slog.Logger, *logCapture) {
	c := &logCapture{}
	return slog.New(slog.NewTextHandler(c, &slog.HandlerOptions{Level: slog.LevelDebug})), c
}

// ackReplies subscribes to the reply subject of msg, which the handler
// answers with its acknowledgement. The server reads the same subject, so
// each payload is the disposition that the server applies. Call it before
// the handler runs.
func ackReplies(t *testing.T, conn *bus.Conn, msg *nats.Msg) <-chan []byte {
	t.Helper()
	ch := make(chan []byte, 4)
	sub, err := conn.Subscribe(msg.Reply, func(m *nats.Msg) { ch <- m.Data })
	if err != nil {
		t.Fatalf("subscribe to the reply subject: %v", err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	if err := conn.NATSConn().Flush(); err != nil {
		t.Fatalf("flush the reply subscription: %v", err)
	}
	return ch
}

// assertNakBackoff fails unless the handler answered with a negative
// acknowledgement whose delay is the backoff floor. A bare Nak and a Nak
// with a zero delay send "-NAK" with no delay. The check reads the payload,
// not a clock, so a step of the wall clock cannot fail it.
func assertNakBackoff(t *testing.T, replies <-chan []byte, code string) {
	t.Helper()
	var data []byte
	select {
	case data = <-replies:
	case <-time.After(5 * time.Second):
		t.Fatalf("SQLSTATE %s: the handler sent no acknowledgement", code)
	}
	rest, ok := bytes.CutPrefix(data, []byte("-NAK"))
	var opts struct {
		Delay time.Duration `json:"delay"`
	}
	if !ok || json.Unmarshal(bytes.TrimSpace(rest), &opts) != nil || opts.Delay != backoffFloor {
		t.Fatalf("SQLSTATE %s: acknowledgement %q, want -NAK with a delay of %v", code, data, backoffFloor)
	}
}

// assertErrorLogged fails the test unless exactly one line of out is an
// Error line with msg, and that line carries the given SQLSTATE.
func assertErrorLogged(t *testing.T, out, msg, sqlstate string) {
	t.Helper()
	marker := "level=ERROR msg=\"" + msg + "\""
	var found []string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, marker) {
			found = append(found, line)
		}
	}
	field := " sqlstate=" + sqlstate
	if len(found) != 1 || !strings.Contains(found[0], field+" ") && !strings.HasSuffix(found[0], field) {
		t.Fatalf("want exactly one Error line %q with sqlstate=%s; log:\n%s", msg, sqlstate, out)
	}
}

// TestActivityConsumerClassifiesRaisedSQLStates raises a real Postgres error
// of each class in the insert. A class 23, 08, or 40 error gets a negative
// acknowledgement, and the message comes back. A class 22 error terminates
// the message.
func TestActivityConsumerClassifiesRaisedSQLStates(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	installRaiseTrigger(t, db, "activity", "reason")

	s := startIngestTestServer(t)
	conn, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	if err := EnsureActivityStream(conn, 1); err != nil {
		t.Fatalf("ensure activity stream: %v", err)
	}
	if err := conn.EnsureConsumer(bus.ActivityStreamName, ActivityRecorderConsumerName, activityRecorderConsumerConfig()); err != nil {
		t.Fatalf("ensure consumer: %v", err)
	}
	metrics, err := NewActivityMetrics(noop.NewMeterProvider(), conn, bus.ActivityStreamName, ActivityRecorderConsumerName)
	if err != nil {
		t.Fatalf("new activity metrics: %v", err)
	}
	sub, err := conn.PullSubscribe(bus.ActivityWildcard, bus.ActivityStreamName, ActivityRecorderConsumerName)
	if err != nil {
		t.Fatalf("pull subscribe: %v", err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	terminated := terminatedAdvisories(t, conn, bus.ActivityStreamName, ActivityRecorderConsumerName)
	ingester := NewActivityIngester(pool)
	ctx := context.Background()

	for _, code := range []string{"23505", "08006", "40001"} {
		e := activity.Event{
			Cluster: "core", Namespace: "jenkins", Controller: "raise", Source: "operator",
			Type: "controller.created", Message: "retry " + code, Reason: "raise:" + code, Timestamp: time.Now().UTC(),
		}
		publishActivityEvent(t, conn, "raise", e)
		msg := fetchOne(t, sub)
		logger, logs := newLogCapture()
		replies := ackReplies(t, conn, msg)
		handleActivityMessage(ctx, ingester, metrics, 30*24*time.Hour, logger, msg)
		assertNakBackoff(t, replies, code)

		// A negative acknowledgement redelivers after the one-second floor.
		again := fetchOne(t, sub)
		if n := deliveries(t, again); n != 2 {
			t.Fatalf("SQLSTATE %s: delivery %d, want the second delivery of the same message", code, n)
		}
		assertNotTerminated(t, terminated, code)
		if !strings.Contains(logs.String(), "retryable activity ingest failure") || !strings.Contains(logs.String(), code) {
			t.Fatalf("SQLSTATE %s: want the retry line with the code; log:\n%s", code, logs.String())
		}
		_ = again.Ack()
	}

	e := activity.Event{
		Cluster: "core", Namespace: "jenkins", Controller: "raise", Source: "operator",
		Type: "controller.created", Message: "refuse", Reason: "raise:22P05", Timestamp: time.Now().UTC(),
	}
	publishActivityEvent(t, conn, "raise", e)
	msg := fetchOne(t, sub)
	logger, logs := newLogCapture()
	handleActivityMessage(ctx, ingester, metrics, 30*24*time.Hour, logger, msg)
	awaitTerminated(t, terminated)
	assertErrorLogged(t, logs.String(), "activity event refused by the database; message terminated", "22P05")
}

// TestActivityConsumerTerminatesARefusedRetryAfterThePartitionCreate sends
// an event for a month that has no partition yet. The consumer creates the
// partition and tries the insert once more. That retry meets an index row
// that is too large (SQLSTATE 54000), so the consumer terminates the
// message and does not retry it.
func TestActivityConsumerTerminatesARefusedRetryAfterThePartitionCreate(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)

	s := startIngestTestServer(t)
	conn, err := bus.Connect(s.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	if err := EnsureActivityStream(conn, 1); err != nil {
		t.Fatalf("ensure activity stream: %v", err)
	}
	if err := conn.EnsureConsumer(bus.ActivityStreamName, ActivityRecorderConsumerName, activityRecorderConsumerConfig()); err != nil {
		t.Fatalf("ensure consumer: %v", err)
	}
	metrics, err := NewActivityMetrics(noop.NewMeterProvider(), conn, bus.ActivityStreamName, ActivityRecorderConsumerName)
	if err != nil {
		t.Fatalf("new activity metrics: %v", err)
	}
	sub, err := conn.PullSubscribe(bus.ActivityWildcard, bus.ActivityStreamName, ActivityRecorderConsumerName)
	if err != nil {
		t.Fatalf("pull subscribe: %v", err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	terminated := terminatedAdvisories(t, conn, bus.ActivityStreamName, ActivityRecorderConsumerName)

	// The migration creates partitions up to two months ahead. Six months
	// ahead has none.
	ts := time.Now().UTC().AddDate(0, 6, 0)
	partition := "varroa.activity_p" + ts.Format("200601")
	raw := make([]byte, 6000)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("read random bytes: %v", err)
	}
	e := activity.Event{
		Cluster: base64.StdEncoding.EncodeToString(raw), Namespace: "jenkins", Controller: "future",
		Source: "operator", Type: "controller.created", Message: "created", Timestamp: ts,
	}
	publishActivityEvent(t, conn, "future", e)
	msg := fetchOne(t, sub)

	ctx := context.Background()
	logger, logs := newLogCapture()
	handleActivityMessage(ctx, NewActivityIngester(pool), metrics, 30*24*time.Hour, logger, msg)
	awaitTerminated(t, terminated)
	assertErrorLogged(t, logs.String(), "activity event refused by the database; message terminated", "54000")

	var created sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT to_regclass($1)::text`, partition).Scan(&created); err != nil {
		t.Fatalf("read partition: %v", err)
	}
	if !created.Valid {
		t.Fatalf("partition %s is missing, want the consumer to create it before the retry", partition)
	}
}

// deliveries answers the delivery count of msg.
func deliveries(t *testing.T, msg *nats.Msg) uint64 {
	t.Helper()
	meta, err := msg.Metadata()
	if err != nil {
		t.Fatalf("message metadata: %v", err)
	}
	return meta.NumDelivered
}

// publishActivityEvent marshals e and publishes it as a core,
// fire-and-forget publish on the activity subject for
// core/jenkins/controller, matching how a publisher emits an activity
// event.
func publishActivityEvent(t *testing.T, conn *bus.Conn, controller string, e activity.Event) {
	t.Helper()
	data, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	subject := bus.ActivitySubject("core", "jenkins", controller)
	if err := conn.Publish(subject, data); err != nil {
		t.Fatalf("publish activity event: %v", err)
	}
}
