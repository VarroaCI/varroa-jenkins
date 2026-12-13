package recordstore

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/rbac/jobglob"
)

// insertTaggedActivity writes one activity row through the consumer insert
// path and returns its message.
func insertTaggedActivity(t *testing.T, pool *pgxpool.Pool, cluster, tenant, message string, at time.Time) string {
	t.Helper()
	e := activity.Event{
		Timestamp: at, Cluster: cluster, Namespace: "cells", Controller: "cell-a",
		Source: "recorder", Type: activity.BuildFailedType, Tenant: tenant,
		ItemPath: tenant + "/app", Message: message,
	}
	e.Normalize()
	if _, err := NewActivityIngester(pool).Insert(context.Background(), e, activity.EventKey(e)); err != nil {
		t.Fatalf("insert activity row %q: %v", message, err)
	}
	return message
}

// activityTenantOf returns the tenant column and the payload tenant of the
// activity row with message.
func activityTenantOf(t *testing.T, db *sql.DB, message string) (string, string) {
	t.Helper()
	var column, payload string
	if err := db.QueryRow(`
		SELECT tenant, COALESCE(payload->>'tenant', '') FROM varroa.activity WHERE message = $1
	`, message).Scan(&column, &payload); err != nil {
		t.Fatalf("read activity row %q: %v", message, err)
	}
	return column, payload
}

// assertActivityTag asserts the tenant column and the payload tenant of the
// row with message both equal want.
func assertActivityTag(t *testing.T, db *sql.DB, message, want string) {
	t.Helper()
	if column, payload := activityTenantOf(t, db, message); column != want || payload != want {
		t.Fatalf("row %q: tenant column %q, payload tenant %q, want %q in both", message, column, payload, want)
	}
}

// TestADeletedTenantPurgeClearsTheActivityTenant asserts a teardown purge for
// a deleted Tenant clears the tenant of that tenant's activity rows on its
// cluster, and leaves the rows of another tenant and of another cluster.
func TestADeletedTenantPurgeClearsTheActivityTenant(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	conn := newTestSyncConn(t)
	now := time.Now().UTC().Truncate(time.Second)

	sendTenantSync(t, pool, conn, announceIncarnation(6, "pod-1", "uid-a"))
	own := insertTaggedActivity(t, pool, testCluster, testTenant, "own row", now)
	other := insertTaggedActivity(t, pool, testCluster, "billing", "other tenant row", now.Add(time.Second))
	remote := insertTaggedActivity(t, pool, "member-b", testTenant, "other cluster row", now.Add(2*time.Second))

	if err := purgeTenant(t.Context(), slog.Default(), pool, TenantPurgeRequest{
		Cluster: testCluster, Tenant: testTenant, PlacementGeneration: 6, Incarnation: "uid-a",
		TenantDeleted: true,
	}); err != nil {
		t.Fatalf("teardown purge: %v", err)
	}

	assertActivityTag(t, db, own, "")
	assertActivityTag(t, db, other, "billing")
	assertActivityTag(t, db, remote, testTenant)
}

// TestATenantPurgeWithoutDeletionKeepsTheActivityTenant asserts a teardown
// purge for a Tenant that only drops spec.pipelines keeps the tenant of its
// activity rows: the Tenant keeps its uid and its members.
func TestATenantPurgeWithoutDeletionKeepsTheActivityTenant(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	conn := newTestSyncConn(t)

	sendTenantSync(t, pool, conn, announceIncarnation(6, "pod-1", "uid-a"))
	own := insertTaggedActivity(t, pool, testCluster, testTenant, "own row", time.Now().UTC())

	if err := purgeTenant(t.Context(), slog.Default(), pool, TenantPurgeRequest{
		Cluster: testCluster, Tenant: testTenant, PlacementGeneration: 6, Incarnation: "uid-a",
	}); err != nil {
		t.Fatalf("teardown purge: %v", err)
	}

	assertActivityTag(t, db, own, testTenant)
}

// TestATakeOverClearsTheActivityTenant asserts the announce of a new
// incarnation clears the tenant of the activity rows written before it, and
// that a repeat announce of the same incarnation clears nothing.
func TestATakeOverClearsTheActivityTenant(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	conn := newTestSyncConn(t)
	now := time.Now().UTC().Truncate(time.Second)

	sendTenantSync(t, pool, conn, announceIncarnation(6, "pod-1", "uid-old"))
	before := insertTaggedActivity(t, pool, testCluster, testTenant, "row of uid-old", now)
	sendTenantSync(t, pool, conn, announceIncarnation(6, "pod-1", "uid-old"))
	assertActivityTag(t, db, before, testTenant)

	sendTenantSync(t, pool, conn, announceIncarnation(1, "pod-2", "uid-new"))
	assertActivityTag(t, db, before, "")

	after := insertTaggedActivity(t, pool, testCluster, testTenant, "row of uid-new", now.Add(time.Second))
	sendTenantSync(t, pool, conn, announceIncarnation(1, "pod-2", "uid-new"))
	assertActivityTag(t, db, after, testTenant)
}

// TestWebhookFailureEventHoldsNoRawError asserts the tenant.webhook_failed
// event holds the HTTP status or a fixed text, never the response body or
// the transport error, and that the delivery row keeps the raw error.
func TestWebhookFailureEventHoldsNoRawError(t *testing.T) {
	t.Parallel()

	answering := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("receiver-private-body"))
	}))
	t.Cleanup(answering.Close)
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closed.URL + "/hook?token=url-private-token"
	closed.Close()

	for _, tc := range []struct {
		name, url, wantMessage, hidden string
	}{
		{"response with a body", answering.URL, "HTTP 502", "receiver-private-body"},
		{"transport error", closedURL, "no HTTP response", "url-private-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pool, db := setupLedgerPool(t)
			runID := seedWebhookRun(t, pool, db, "manual:webhook-raw-"+uuid.NewString(), tc.url)
			d := newTestDispatcher(pool, answering, time.Now())
			for i := 0; i < webhookMaxAttempts; i++ {
				if _, err := db.Exec(`UPDATE varroa.webhook_deliveries SET next_attempt_at = now() - interval '1 second' WHERE run_id = $1`, runID); err != nil {
					t.Fatalf("make row due: %v", err)
				}
				d.round(context.Background())
			}

			var message, lastError string
			if err := db.QueryRow(`SELECT message FROM varroa.activity WHERE type = $1`, webhookActivityType).Scan(&message); err != nil {
				t.Fatalf("read the failure event: %v", err)
			}
			if err := db.QueryRow(`SELECT COALESCE(last_error, '') FROM varroa.webhook_deliveries WHERE run_id = $1`, runID).Scan(&lastError); err != nil {
				t.Fatalf("read the delivery row: %v", err)
			}
			if !strings.HasSuffix(message, ": "+tc.wantMessage) || strings.Contains(message, tc.hidden) {
				t.Fatalf("event message = %q, want the suffix %q and no %q", message, tc.wantMessage, tc.hidden)
			}
			if !strings.Contains(lastError, tc.hidden) {
				t.Fatalf("delivery last_error = %q, want it to keep %q", lastError, tc.hidden)
			}
		})
	}
}

// TestLockWaitEventNamesNoHolder asserts the wait event of a payments run on
// a lock that billing owns and holds names the waiter's job and the lock
// name, carries tenant payments, and names no job or run of the holder.
func TestLockWaitEventNamesNoHolder(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	ctx := context.Background()
	now := time.Now().UTC()
	name := "billing/deploy-" + uuid.NewString()[:8]
	holderRun := uuid.NewString()
	insertLockRowForTenant(t, db, name, holderRun, "billing", "billing/release", "held", now.Add(-20*time.Minute), now.Add(time.Hour))
	insertLockRowForTenant(t, db, name, uuid.NewString(), "payments", "payments/app", "waiting", now.Add(-16*time.Minute), now.Add(time.Hour))

	if _, err := publishLockWaitsExceeded(ctx, pool, nil, now, nil); err != nil {
		t.Fatalf("lock wait round: %v", err)
	}
	var tenant, itemPath, message string
	if err := db.QueryRow(`
		SELECT tenant, item_path, message FROM varroa.activity WHERE type = 'fleetlock.wait_exceeded' AND reason = $1
	`, name).Scan(&tenant, &itemPath, &message); err != nil {
		t.Fatalf("read the wait event: %v", err)
	}
	if tenant != "payments" || itemPath != "payments/app" || !strings.Contains(message, name) {
		t.Fatalf("event tenant %q, item path %q, message %q; want payments, payments/app, and the lock name", tenant, itemPath, message)
	}
	for _, holder := range []string{"billing/release", holderRun} {
		if strings.Contains(message, holder) {
			t.Fatalf("event message %q names the holder %q", message, holder)
		}
	}
}

// TestListActivity_TenantJobsPushdown asserts a TenantJobs arm admits only
// the rows of the jobs its patterns match, so a page of a narrowed reader
// holds its readable row although newer rows of other jobs exist.
func TestListActivity_TenantJobsPushdown(t *testing.T) {
	t.Parallel()

	base := time.Now().UTC().Truncate(time.Second)
	events := []activity.Event{{Timestamp: base, Cluster: "c1", Namespace: "cells", Controller: "cell-1", Source: "recorder",
		Type: activity.BuildFailedType, Tenant: "payments", ItemPath: "payments/app", Message: "readable"}}
	for i := 1; i <= 5; i++ {
		events = append(events, activity.Event{Timestamp: base.Add(time.Duration(i) * time.Second), Cluster: "c1", Namespace: "cells",
			Controller: "cell-1", Source: "recorder", Type: activity.BuildFailedType, Tenant: "payments",
			ItemPath: "payments/deploy", Message: fmt.Sprintf("other job %d", i)})
	}
	pool := seedActivityEvents(t, events)

	page, err := NewReader(pool).ListActivity(context.Background(), ActivityQuery{Limit: 2, Scope: activity.Scope{
		TenantJobs: []activity.TenantJobs{{Tenant: "payments", Patterns: []string{"^payments/(?:app)$"}}},
	}})
	if err != nil {
		t.Fatalf("ListActivity: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Message != "readable" || page.HasMore {
		t.Fatalf("page = %+v, want only the readable row and no more", page)
	}
}

// TestSearchRecords_ActivityTenantJobs asserts the activity search admits the
// readable row of a narrowed reader although 25 newer rows of another job of
// the same tenant match the same query.
func TestSearchRecords_ActivityTenantJobs(t *testing.T) {
	t.Parallel()

	base := time.Now().UTC().Truncate(time.Second)
	events := []activity.Event{{Timestamp: base, Cluster: searchTestCluster, Namespace: "cells", Controller: "cell-1", Source: "recorder",
		Type: activity.BuildFailedType, Tenant: "payments", ItemPath: "payments/app", Message: "jobcheck readable"}}
	for i := 1; i <= searchFetchLimit; i++ {
		events = append(events, activity.Event{Timestamp: base.Add(time.Duration(i) * time.Second), Cluster: searchTestCluster,
			Namespace: "cells", Controller: "cell-1", Source: "recorder", Type: activity.BuildFailedType, Tenant: "payments",
			ItemPath: "payments/deploy", Message: fmt.Sprintf("jobcheck other %d", i)})
	}
	pool := seedActivityEvents(t, events)

	got, err := NewReader(pool).SearchRecords(context.Background(), SearchQuery{Query: "jobcheck", Scope: activity.Scope{
		TenantJobs: []activity.TenantJobs{{Tenant: "payments", Patterns: []string{"^payments/(?:app)$"}}},
	}})
	if err != nil {
		t.Fatalf("SearchRecords: %v", err)
	}
	if len(got.Activity) != 1 || got.Activity[0].Message != "jobcheck readable" {
		t.Fatalf("activity = %+v, want only the readable row", got.Activity)
	}
}

// starGlobPatterns are the patterns that Authorizer.PipelineReadJobPatterns
// answers for the glob "*" on tenant payments. The glob matches the empty
// folder-relative path, so the second pattern admits the folder itself.
func starGlobPatterns() []string {
	return []string{"^payments/(?:" + jobglob.RegexpBody("*") + ")$", "^payments$"}
}

// TestSearchRecords_ActivityGlobSkipsTheTenantFolder asserts the activity
// search of a reader with the glob "*" returns its readable job event,
// although 25 newer tenant folder events match the same query. Only a grant
// with no job glob reads a folder event, so the TenantJobs arm leaves it out.
func TestSearchRecords_ActivityGlobSkipsTheTenantFolder(t *testing.T) {
	t.Parallel()

	base := time.Now().UTC().Truncate(time.Second)
	events := []activity.Event{{Timestamp: base, Cluster: searchTestCluster, Namespace: "cells", Controller: "cell-1", Source: "recorder",
		Type: activity.BuildFailedType, Tenant: "payments", ItemPath: "payments/app", Message: "foldercheck readable"}}
	for i := 1; i <= searchFetchLimit; i++ {
		events = append(events, activity.Event{Timestamp: base.Add(time.Duration(i) * time.Second), Cluster: searchTestCluster,
			Namespace: "cells", Controller: "cell-1", Source: "operator", Type: "tenant.placement_moved", Tenant: "payments",
			ItemPath: "payments", Message: fmt.Sprintf("foldercheck moved %d", i)})
	}
	pool := seedActivityEvents(t, events)

	got, err := NewReader(pool).SearchRecords(context.Background(), SearchQuery{Query: "foldercheck", Scope: activity.Scope{
		TenantJobs: []activity.TenantJobs{{Tenant: "payments", Patterns: starGlobPatterns()}},
	}})
	if err != nil {
		t.Fatalf("SearchRecords: %v", err)
	}
	if len(got.Activity) != 1 || got.Activity[0].Message != "foldercheck readable" {
		t.Fatalf("activity = %+v, want only the readable job event", got.Activity)
	}
}

// TestListActivity_TenantArmRowRules asserts the tenant arms leave out a row
// from before the Since time of its tenant, a row with no item path, and a
// row whose item path is outside the tenant folder, and that the namespace
// arm of a reader of the cell still admits each of them.
func TestListActivity_TenantArmRowRules(t *testing.T) {
	t.Parallel()

	since := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	row := func(at time.Time, itemPath, message string) activity.Event {
		return activity.Event{Timestamp: at, Cluster: "c1", Namespace: "cells", Controller: "cell-1", Source: "recorder",
			Type: activity.BuildFailedType, Tenant: "payments", ItemPath: itemPath, Message: message}
	}
	pool := seedActivityEvents(t, []activity.Event{
		row(since.Add(-time.Minute), "payments/app", "earlier object"),
		row(since.Add(time.Minute), "payments/app", "present object"),
		row(since.Add(2*time.Minute), "payments", "folder"),
		row(since.Add(3*time.Minute), "", "no item path"),
		row(since.Add(4*time.Minute), "billing/app", "outside the folder"),
	})
	r := NewReader(pool)
	read := func(scope activity.Scope) string {
		t.Helper()
		page, err := r.ListActivity(context.Background(), ActivityQuery{Scope: scope})
		if err != nil {
			t.Fatalf("ListActivity(%+v): %v", scope, err)
		}
		messages := make([]string, 0, len(page.Items))
		for _, e := range page.Items {
			messages = append(messages, e.Message)
		}
		return strings.Join(messages, ",")
	}

	tenantScope := activity.Scope{Tenants: []string{"payments"}, Since: []activity.TenantSince{{Tenant: "payments", At: since}}}
	if got := read(tenantScope); got != "folder,present object" {
		t.Fatalf("tenant scope rows = %q, want the folder and the present object rows", got)
	}
	if got := read(activity.Scope{Namespaces: []string{"cells"}}); got != "outside the folder,no item path,folder,present object,earlier object" {
		t.Fatalf("cell reader rows = %q, want every row", got)
	}
}

// TestListActivity_FenceCoversTheCreationSecond asserts the SQL arm, with the
// Since value of activity.TenantFence, leaves out a row recorded later in the
// creation second of the present Tenant object. An older object of the same
// name can record such a row, because the creation time has whole seconds.
func TestListActivity_FenceCoversTheCreationSecond(t *testing.T) {
	t.Parallel()

	created := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	row := func(at time.Time, message string) activity.Event {
		return activity.Event{Timestamp: at, Cluster: "c1", Namespace: "cells", Controller: "cell-1", Source: "recorder",
			Type: activity.BuildFailedType, Tenant: "payments", ItemPath: "payments/app", Message: message}
	}
	pool := seedActivityEvents(t, []activity.Event{
		row(created.Add(100*time.Millisecond), "inside the creation second"),
		row(created.Add(time.Second), "after the creation second"),
	})

	page, err := NewReader(pool).ListActivity(context.Background(), ActivityQuery{Scope: activity.Scope{
		Tenants: []string{"payments"},
		Since:   []activity.TenantSince{{Tenant: "payments", At: activity.TenantFence(created)}},
	}})
	if err != nil {
		t.Fatalf("ListActivity: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Message != "after the creation second" {
		t.Fatalf("page = %+v, want only the row after the creation second", page.Items)
	}
}
