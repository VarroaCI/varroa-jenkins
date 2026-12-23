package recordstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
)

// Dispatcher tuning. The lease keeps a row out of other replicas' hands
// while one replica sends it. A crashed replica's lease ends, and the
// row is due again.
const (
	webhookTick          = 5 * time.Second
	webhookBatchSize     = 20
	webhookConcurrency   = 4
	webhookLease         = 2 * time.Minute
	webhookTimeout       = 10 * time.Second
	webhookMaxAttempts   = 6
	webhookResponseLimit = 4096
	webhookErrorLimit    = 4096
	webhookActivityType  = "tenant.webhook_failed"
)

// webhookBackoff holds the wait after each failed attempt. The sixth
// failure ends the delivery as failed, so five waits are enough.
var webhookBackoff = []time.Duration{
	10 * time.Second,
	30 * time.Second,
	2 * time.Minute,
	10 * time.Minute,
	30 * time.Minute,
}

// webhookBackoffAfter returns the wait after the failures-th failed
// attempt, counted from one.
func webhookBackoffAfter(failures int) time.Duration {
	i := failures - 1
	if i < 0 {
		i = 0
	}
	if i >= len(webhookBackoff) {
		i = len(webhookBackoff) - 1
	}
	return webhookBackoff[i]
}

// refuseWebhookIP reports whether the webhook dialer must not reach ip.
// The dialer refuses any address that is not global unicast.
func refuseWebhookIP(ip net.IP) bool {
	return !ip.IsGlobalUnicast()
}

// newWebhookClient returns the HTTP client that sends webhook deliveries.
// The dialer refuses the addresses refuseWebhookIP names, checked on the
// address the connection really uses, so a name that resolves to one of
// them is refused too. Redirects are not followed.
func newWebhookClient() *http.Client {
	dialer := &net.Dialer{
		Timeout: webhookTimeout,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip := net.ParseIP(host)
			if ip == nil {
				return fmt.Errorf("webhook dial to a non-IP address refused")
			}
			if refuseWebhookIP(ip) {
				return fmt.Errorf("webhook dial to %s refused", ip)
			}
			return nil
		},
	}
	return &http.Client{
		Timeout:       webhookTimeout,
		Transport:     &http.Transport{DialContext: dialer.DialContext},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// WebhookDispatcher sends the outbox rows of the completion webhook. Each
// round leases a batch with FOR UPDATE SKIP LOCKED, so several recorder
// replicas never send one delivery twice.
type WebhookDispatcher struct {
	pool        *pgxpool.Pool
	client      *http.Client
	activityPub *activity.Publisher
	metrics     *WebhookMetrics
	logger      *slog.Logger
	now         func() time.Time
	nudges      chan struct{}
}

// NewWebhookDispatcher returns a dispatcher over pool. It writes a failed
// delivery to activity, then publishes that row through activityPub after
// the write. A nil activityPub writes the row and publishes nothing. A nil
// metrics value counts nothing.
func NewWebhookDispatcher(pool *pgxpool.Pool, activityPub *activity.Publisher, metrics *WebhookMetrics, logger *slog.Logger) *WebhookDispatcher {
	if logger == nil {
		logger = slog.Default()
	}
	return &WebhookDispatcher{
		pool:        pool,
		client:      newWebhookClient(),
		activityPub: activityPub,
		metrics:     metrics,
		logger:      logger,
		now:         time.Now,
		nudges:      make(chan struct{}, 1),
	}
}

// Nudge asks the dispatcher to run a round now. It never blocks. A nudge
// that finds one already queued is dropped, because that queued round
// will see the same rows.
func (d *WebhookDispatcher) Nudge() {
	select {
	case d.nudges <- struct{}{}:
	default:
	}
}

// Run runs a round every few seconds, and at once after each Nudge, until
// ctx ends.
func (d *WebhookDispatcher) Run(ctx context.Context) error {
	ticker := time.NewTicker(webhookTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case <-d.nudges:
		}
		d.drain(ctx)
	}
}

// drain runs rounds until one leases fewer rows than a full batch.
func (d *WebhookDispatcher) drain(ctx context.Context) {
	for ctx.Err() == nil {
		if d.round(ctx) < webhookBatchSize {
			return
		}
	}
}

// webhookRow is one leased outbox row.
type webhookRow struct {
	deliveryID uuid.UUID
	runID      uuid.UUID
	cluster    string
	tenant     string
	body       []byte
	attempts   int
	key        string
}

// webhookEventFor returns the X-Varroa-Event value of a delivery key. A message
// is not a run completion, so it carries its own event type.
func webhookEventFor(key string) string {
	for _, event := range messageWebhookEvents {
		if strings.HasPrefix(key, event+":") {
			return event
		}
	}
	return webhookEventRunCompleted
}

// round leases one batch, sends it, and reports how many rows it leased.
func (d *WebhookDispatcher) round(ctx context.Context) int {
	rows, err := d.lease(ctx)
	if err != nil {
		d.logger.Warn("webhook lease failed", "error", err)
		return 0
	}
	sem := make(chan struct{}, webhookConcurrency)
	var wg sync.WaitGroup
	for _, row := range rows {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			d.deliver(ctx, row)
		}()
	}
	wg.Wait()
	return len(rows)
}

// lease pushes the next attempt of up to one batch of due rows out by
// the lease length, and returns those rows.
func (d *WebhookDispatcher) lease(ctx context.Context) ([]webhookRow, error) {
	rows, err := d.pool.Query(ctx, `
		UPDATE varroa.webhook_deliveries
		SET next_attempt_at = now() + make_interval(secs => $2), updated_at = now()
		WHERE delivery_id IN (
			SELECT delivery_id FROM varroa.webhook_deliveries
			WHERE state = 'pending' AND next_attempt_at <= now()
			ORDER BY next_attempt_at
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)
		RETURNING delivery_id, run_id, cluster, tenant, body, attempts, delivery_key
	`, webhookBatchSize, webhookLease.Seconds())
	if err != nil {
		return nil, fmt.Errorf("lease webhook deliveries: %w", err)
	}
	defer rows.Close()
	var out []webhookRow
	for rows.Next() {
		var r webhookRow
		if err := rows.Scan(&r.deliveryID, &r.runID, &r.cluster, &r.tenant, &r.body, &r.attempts, &r.key); err != nil {
			return nil, fmt.Errorf("scan leased webhook delivery: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read leased webhook deliveries: %w", err)
	}
	return out, nil
}

// webhookTarget is the receiver of a tenant as stored now.
type webhookTarget struct {
	URL string `json:"url"`
	Key string `json:"key"`
}

// webhookDecision is the current state of one delivery and its tenant, read in one snapshot.
type webhookDecision struct {
	state       string
	incarnation string // the delivery row's stored incarnation now
	target      webhookTarget
	hasWebhook  bool // the placement row exists with a non-NULL webhook and the same incarnation
}

// currentDecision reads one delivery and its tenant in one statement. It
// answers false when the delivery row is gone.
func (d *WebhookDispatcher) currentDecision(ctx context.Context, deliveryID uuid.UUID) (webhookDecision, bool, error) {
	var (
		dec      webhookDecision
		placeInc *string
		raw      []byte
	)
	err := d.pool.QueryRow(ctx, `
		SELECT d.state, d.incarnation, p.incarnation, p.notification_webhook
		FROM varroa.webhook_deliveries d
		LEFT JOIN varroa.tenant_placements p
		  ON p.cluster = d.cluster AND p.tenant = d.tenant
		WHERE d.delivery_id = $1
	`, deliveryID).Scan(&dec.state, &dec.incarnation, &placeInc, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return webhookDecision{}, false, nil
	}
	if err != nil {
		return webhookDecision{}, false, fmt.Errorf("read webhook delivery decision: %w", err)
	}
	if placeInc == nil || raw == nil || *placeInc != dec.incarnation {
		return dec, true, nil
	}
	if err := json.Unmarshal(raw, &dec.target); err != nil {
		return webhookDecision{}, false, fmt.Errorf("decode tenant webhook: %w", err)
	}
	dec.hasWebhook = true
	return dec, true, nil
}

// dropWebhookDelivery drops a pending delivery only while its stored
// incarnation still equals readIncarnation. It reports whether it dropped
// the row.
func (d *WebhookDispatcher) dropWebhookDelivery(ctx context.Context, deliveryID uuid.UUID, readIncarnation, reason string) (bool, error) {
	tag, err := d.pool.Exec(ctx, `
		UPDATE varroa.webhook_deliveries
		SET state='dropped', last_status=NULL, last_error=$3, updated_at=now()
		WHERE delivery_id=$1 AND state='pending' AND incarnation=$2
	`, deliveryID, readIncarnation, reason)
	if err != nil {
		return false, fmt.Errorf("drop webhook delivery: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// deliver sends one leased row and records the outcome.
func (d *WebhookDispatcher) deliver(ctx context.Context, row webhookRow) {
	dec, found, err := d.currentDecision(ctx, row.deliveryID)
	if err != nil {
		d.logger.Warn("webhook delivery read failed", "delivery", row.deliveryID, "error", err)
		return
	}
	if !found || dec.state != "pending" {
		return
	}
	// The decision reads the delivery's stored incarnation, never the
	// leased copy. A fence restamp can change it after the lease. A
	// replaced Tenant object has a new incarnation, and its receiver must
	// not get a delivery that the old object's run produced.
	if !dec.hasWebhook {
		dropped, err := d.dropWebhookDelivery(ctx, row.deliveryID, dec.incarnation, "tenant webhook removed or the tenant was replaced")
		if err != nil {
			d.logger.Warn("webhook drop failed", "delivery", row.deliveryID, "error", err)
			return
		}
		if dropped {
			d.metrics.add(ctx, webhookOutcomeDropped)
		} else {
			d.logger.Debug("webhook drop skipped, delivery changed", "delivery", row.deliveryID)
		}
		return
	}
	target := dec.target

	ts := d.now().Unix()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.URL, bytes.NewReader(row.body))
	if err != nil {
		d.fail(ctx, row, 0, "build request: "+err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Varroa-Signature", SignWebhook([]byte(target.Key), ts, row.body))
	req.Header.Set("X-Varroa-Timestamp", strconv.FormatInt(ts, 10))
	req.Header.Set("X-Varroa-Delivery", row.deliveryID.String())
	req.Header.Set("X-Varroa-Event", webhookEventFor(row.key))

	resp, err := d.client.Do(req)
	if err != nil {
		d.fail(ctx, row, 0, err.Error())
		return
	}
	defer func() { _ = resp.Body.Close() }()
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, webhookResponseLimit))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		d.succeed(ctx, row, resp.StatusCode)
		return
	}
	d.fail(ctx, row, resp.StatusCode, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, snippet))
}

// succeed marks a row delivered.
func (d *WebhookDispatcher) succeed(ctx context.Context, row webhookRow, status int) {
	if _, err := d.pool.Exec(ctx, `
		UPDATE varroa.webhook_deliveries
		SET state = 'delivered', attempts = attempts + 1, last_status = $2,
		    last_error = NULL, updated_at = now()
		WHERE delivery_id = $1
	`, row.deliveryID, status); err != nil {
		d.logger.Warn("webhook delivered mark failed", "delivery", row.deliveryID, "error", err)
	}
	d.metrics.add(ctx, webhookOutcomeDelivered)
}

// fail records one failed attempt. It schedules the next attempt, or, on
// the last allowed attempt, marks the row failed and writes an activity
// event.
func (d *WebhookDispatcher) fail(ctx context.Context, row webhookRow, status int, errText string) {
	errText = capWebhookError(errText)
	attempts := row.attempts + 1
	if attempts >= webhookMaxAttempts {
		d.setState(ctx, row, "failed", attempts, status, errText)
		d.metrics.add(ctx, webhookOutcomeFailed)
		d.recordFailure(ctx, row, attempts, status)
		return
	}
	wait := webhookBackoffAfter(attempts)
	if _, err := d.pool.Exec(ctx, `
		UPDATE varroa.webhook_deliveries
		SET attempts = $2, last_status = $3, last_error = $4,
		    next_attempt_at = now() + make_interval(secs => $5), updated_at = now()
		WHERE delivery_id = $1
	`, row.deliveryID, attempts, nullableStatus(status), errText, wait.Seconds()); err != nil {
		d.logger.Warn("webhook retry mark failed", "delivery", row.deliveryID, "error", err)
	}
	d.metrics.add(ctx, webhookOutcomeRetry)
}

// setState moves a row to a terminal state and stores its attempt count.
func (d *WebhookDispatcher) setState(ctx context.Context, row webhookRow, state string, attempts, status int, errText string) {
	if _, err := d.pool.Exec(ctx, `
		UPDATE varroa.webhook_deliveries
		SET state = $2, attempts = $3, last_status = $4, last_error = $5,
		    updated_at = now()
		WHERE delivery_id = $1
	`, row.deliveryID, state, attempts, nullableStatus(status), errText); err != nil {
		d.logger.Warn("webhook state mark failed", "delivery", row.deliveryID, "state", state, "error", err)
	}
}

// recordFailure writes the tenant.webhook_failed activity event for a
// delivery that ran out of attempts. The event names the run's cell and
// job. A missing partition is created once, and the insert is retried.
// A reader of the tenant job reads the event, so its message holds only
// webhookFailureMessage. The last error stays in the delivery row.
func (d *WebhookDispatcher) recordFailure(ctx context.Context, row webhookRow, attempts, status int) {
	var (
		namespace, cell, jobPath, result string
		buildNumber                      *int64
	)
	err := d.pool.QueryRow(ctx, `
		SELECT namespace, cell, job_path, COALESCE(result, ''), build_number
		FROM varroa.runs WHERE run_id = $1
		ORDER BY created_at DESC LIMIT 1
	`, row.runID).Scan(&namespace, &cell, &jobPath, &result, &buildNumber)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		d.logger.Warn("webhook failure run read failed", "delivery", row.deliveryID, "error", err)
	}

	e := activity.Event{
		Timestamp:  d.now().UTC(),
		Type:       webhookActivityType,
		Source:     "recorder",
		Severity:   "error",
		Cluster:    row.cluster,
		Namespace:  namespace,
		Controller: cell,
		ItemPath:   jobPath,
		Result:     result,
		Tenant:     activity.PipelinesTenant(row.tenant),
		Message:    webhookFailureMessage(row.tenant, attempts, row.deliveryID.String(), status),
	}
	if buildNumber != nil {
		e.BuildNumber = *buildNumber
	}
	var out activityOutbox
	insertErr := insertActivityForPublish(ctx, d.pool, e, &out)
	if isNoActivityPartition(insertErr) {
		if perr := ensureActivityPartitionForTime(ctx, d.pool, e.Timestamp); perr != nil {
			d.logger.Warn("create activity partition failed", "error", perr)
			return
		}
		insertErr = insertActivityForPublish(ctx, d.pool, e, &out)
	}
	if insertErr != nil {
		d.logger.Warn("webhook failure activity insert failed", "delivery", row.deliveryID, "error", insertErr)
		return
	}
	publishActivityAfterCommit(d.activityPub, &out)
}

// webhookFailureMessage is the fixed message of a tenant.webhook_failed
// event: the tenant, the attempt count, the delivery, and the HTTP status of
// the last attempt. A zero status means that no HTTP response arrived. The
// message never copies the transport error or the response body: a transport
// error can hold the receiver URL with its query, and a body is text of the
// receiver.
func webhookFailureMessage(tenant string, attempts int, deliveryID string, status int) string {
	outcome := "no HTTP response"
	if status != 0 {
		outcome = fmt.Sprintf("HTTP %d", status)
	}
	return fmt.Sprintf("completion webhook for tenant %s failed after %d attempts (delivery %s): %s",
		tenant, attempts, deliveryID, outcome)
}

// nullableStatus returns nil for a zero HTTP status, so the column stores
// SQL NULL when no response arrived.
func nullableStatus(status int) any {
	if status == 0 {
		return nil
	}
	return status
}

// capWebhookError trims a delivery error to the stored limit and removes
// bytes that are not valid UTF-8.
func capWebhookError(s string) string {
	if len(s) > webhookErrorLimit {
		s = s[:webhookErrorLimit]
	}
	return strings.ToValidUTF8(s, "")
}
