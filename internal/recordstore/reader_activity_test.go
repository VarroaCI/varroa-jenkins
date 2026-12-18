package recordstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
)

// seedActivityEvents inserts every event through the same ingest path the
// recorder uses (NewActivityIngester.Insert), computing each row's
// event_key with EventKey, and returns the pool for querying.
func seedActivityEvents(t *testing.T, events []activity.Event) *pgxpool.Pool {
	t.Helper()
	pool, _ := setupLedgerPool(t)
	ing := NewActivityIngester(pool)
	ctx := context.Background()
	for i := range events {
		events[i].Normalize()
		key := activity.EventKey(events[i])
		inserted, err := ing.Insert(ctx, events[i], key)
		if err != nil {
			t.Fatalf("insert event %d: %v", i, err)
		}
		if !inserted {
			t.Fatalf("event %d collided with an earlier event_key", i)
		}
	}
	return pool
}

// assertActivityTenant asserts every activity row of typ stores tenant in
// the tenant column and in the payload, and that one such row exists.
func assertActivityTenant(t *testing.T, db *sql.DB, typ, tenant string) {
	t.Helper()
	var rows, matching int
	if err := db.QueryRow(`
		SELECT count(*), count(*) FILTER (WHERE tenant = $2 AND COALESCE(payload->>'tenant', '') = $2)
		FROM varroa.activity WHERE type = $1
	`, typ, tenant).Scan(&rows, &matching); err != nil {
		t.Fatalf("read %s tenant: %v", typ, err)
	}
	if rows == 0 || matching != rows {
		t.Fatalf("%s rows = %d, rows with tenant %q = %d, want every row", typ, rows, tenant, matching)
	}
}

// TestListActivity_FilterMapping covers each of the nine ActivityQuery
// filters from D4's mapping table, including the Controller field's two
// accepted forms.
func TestListActivity_FilterMapping(t *testing.T) {
	t.Parallel()

	base := time.Now().UTC().Truncate(time.Second)
	events := []activity.Event{
		{Timestamp: base, Cluster: "c1", Namespace: "ns1", Controller: "ctrl1", Source: "user", Severity: "info", Actor: "alice", Type: "login", Message: "alice logged in"},
		{Timestamp: base.Add(1 * time.Second), Cluster: "c2", Namespace: "ns2", Controller: "ctrl2", Source: "operator", Severity: "warning", Actor: "bob", Type: "reconcile.triggered", Message: "reconcile"},
		{Timestamp: base.Add(2 * time.Second), Cluster: "c1", Namespace: "", Controller: "", Source: "api", Severity: "error", Actor: "", Type: "settings.updated", Message: "global"},
	}
	pool := seedActivityEvents(t, events)
	r := NewReader(pool)
	ctx := context.Background()

	tests := []struct {
		name  string
		q     ActivityQuery
		wantN int
		check func(t *testing.T, items []activity.Event)
	}{
		{"Cluster", ActivityQuery{Cluster: "c1", Scope: activity.Scope{All: true}}, 2, nil},
		{"Controller bare name", ActivityQuery{Controller: "ctrl1", Scope: activity.Scope{All: true}}, 1, nil},
		{"Controller ns/name form", ActivityQuery{Controller: "ns1/ctrl1", Scope: activity.Scope{All: true}}, 1, nil},
		{"Namespace", ActivityQuery{Namespace: "ns2", Scope: activity.Scope{All: true}}, 1, nil},
		{"Source", ActivityQuery{Source: "operator", Scope: activity.Scope{All: true}}, 1, nil},
		{"Severity", ActivityQuery{Severity: "error", Scope: activity.Scope{All: true}}, 1, nil},
		{"Actor", ActivityQuery{Actor: "bob", Scope: activity.Scope{All: true}}, 1, nil},
		{"Type", ActivityQuery{Type: "login", Scope: activity.Scope{All: true}}, 1, nil},
		{"Start", ActivityQuery{Start: tPtr(base.Add(1 * time.Second)), End: tPtr(base.Add(10 * time.Second)), Scope: activity.Scope{All: true}}, 2, nil},
		{"End", ActivityQuery{Start: tPtr(base.Add(-10 * time.Second)), End: tPtr(base.Add(1 * time.Second)), Scope: activity.Scope{All: true}}, 1, nil},
		{"Start only", ActivityQuery{Start: tPtr(base.Add(time.Second)), Scope: activity.Scope{All: true}}, 2, nil},
		{"End only", ActivityQuery{End: tPtr(base.Add(time.Second)), Scope: activity.Scope{All: true}}, 1, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			page, err := r.ListActivity(ctx, tt.q)
			if err != nil {
				t.Fatalf("ListActivity: %v", err)
			}
			if len(page.Items) != tt.wantN {
				t.Fatalf("got %d items, want %d: %+v", len(page.Items), tt.wantN, page.Items)
			}
			if tt.check != nil {
				tt.check(t, page.Items)
			}
		})
	}
}

func tPtr(t time.Time) *time.Time { return &t }

// TestListActivity_ExcludeRoutineSignIns proves the SQL exclusion drops each
// routine local sign-in and keeps a break-glass sign-in, a failed sign-in,
// and every other event.
func TestListActivity_ExcludeRoutineSignIns(t *testing.T) {
	t.Parallel()

	base := time.Now().UTC().Truncate(time.Second)
	events := []activity.Event{
		{Timestamp: base, Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "user", Type: "auth.local.login", Severity: "info", Message: "routine"},
		{Timestamp: base.Add(time.Second), Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "user", Type: "auth.local.login", Severity: "warning", Message: "break-glass"},
		{Timestamp: base.Add(2 * time.Second), Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "user", Type: "auth.local.login_failed", Severity: "warning", Message: "failed"},
		{Timestamp: base.Add(3 * time.Second), Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "api", Type: "settings.updated", Severity: "info", Message: "settings"},
		{Timestamp: base.Add(4 * time.Second), Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "user", Type: "auth.local.login", Severity: "error", Message: "error sign-in"},
	}
	pool := seedActivityEvents(t, events)
	r := NewReader(pool)
	ctx := context.Background()

	all, err := r.ListActivity(ctx, ActivityQuery{Scope: activity.Scope{All: true}})
	if err != nil {
		t.Fatalf("ListActivity without the flag: %v", err)
	}
	if len(all.Items) != 5 {
		t.Fatalf("without the flag: got %d items, want 5", len(all.Items))
	}

	page, err := r.ListActivity(ctx, ActivityQuery{ExcludeRoutineSignIns: true, Scope: activity.Scope{All: true}})
	if err != nil {
		t.Fatalf("ListActivity with the flag: %v", err)
	}
	if len(page.Items) != 4 {
		t.Fatalf("with the flag: got %d items, want 4: %+v", len(page.Items), page.Items)
	}
	for _, e := range page.Items {
		if e.Message == "routine" {
			t.Fatalf("routine sign-in reached the page: %+v", e)
		}
	}
}

// TestActivityFilterKey_ExcludeRoutineSignIns proves the cursor fingerprint
// holds the flag only when it is set. A cursor from the unflagged query must
// not resume the flagged one, and an unset flag leaves the key unchanged.
func TestActivityFilterKey_ExcludeRoutineSignIns(t *testing.T) {
	t.Parallel()

	unset := ActivityQuery{Scope: activity.Scope{All: true}}
	set := unset
	set.ExcludeRoutineSignIns = true

	if activityFilterKey(unset) == activityFilterKey(set) {
		t.Fatal("the flagged and unflagged queries share a cursor fingerprint")
	}
	// Nine empty filter fields, then the scope: true|false|[] for All.
	wantUnset := strings.Repeat("\x1f", 9) + "true|false|[]"
	if got := activityFilterKey(unset); got != wantUnset {
		t.Fatalf("unset flag changed the key: got %q, want %q", got, wantUnset)
	}
}

// TestListActivity_ScopePushdown proves the Scope field is pushed into
// SQL: a Namespaces-scoped query never returns a row outside it, and never
// returns a global (empty-controller) row unless Global is also set.
func TestListActivity_ScopePushdown(t *testing.T) {
	t.Parallel()

	base := time.Now().UTC().Truncate(time.Second)
	events := []activity.Event{
		{Timestamp: base, Cluster: "c1", Namespace: "ns-a", Controller: "ctrl-a", Source: "user", Type: "t"},
		{Timestamp: base.Add(time.Second), Cluster: "c1", Namespace: "ns-b", Controller: "ctrl-b", Source: "user", Type: "t"},
		{Timestamp: base.Add(2 * time.Second), Cluster: "c1", Namespace: "", Controller: "", Source: "user", Type: "t"},
	}
	pool := seedActivityEvents(t, events)
	r := NewReader(pool)
	ctx := context.Background()

	page, err := r.ListActivity(ctx, ActivityQuery{Scope: activity.Scope{Namespaces: []string{"ns-a"}}})
	if err != nil {
		t.Fatalf("ListActivity: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Namespace != "ns-a" {
		t.Fatalf("expected only the ns-a row, got %+v", page.Items)
	}

	page, err = r.ListActivity(ctx, ActivityQuery{Scope: activity.Scope{Namespaces: []string{"ns-a"}, Global: true}})
	if err != nil {
		t.Fatalf("ListActivity: %v", err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("expected the ns-a row plus the global row, got %d: %+v", len(page.Items), page.Items)
	}

	page, err = r.ListActivity(ctx, ActivityQuery{Scope: activity.Scope{}})
	if err != nil {
		t.Fatalf("ListActivity: %v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("expected the zero-value Scope to admit nothing, got %d: %+v", len(page.Items), page.Items)
	}
}

// TestListActivity_KeysetPaging_NoGapNoRepeat pages 300 seeded rows in
// both the default read and an explicit range, and asserts every row is
// returned exactly once.
func TestListActivity_KeysetPaging_NoGapNoRepeat(t *testing.T) {
	t.Parallel()

	const n = 300
	base := time.Now().UTC().Truncate(time.Second)
	events := make([]activity.Event, n)
	for i := 0; i < n; i++ {
		events[i] = activity.Event{
			Timestamp:  base.Add(time.Duration(i) * time.Second),
			Cluster:    "core",
			Namespace:  "ns",
			Controller: "ctrl",
			Source:     "user",
			Type:       "t",
			Message:    "seed",
		}
	}
	pool := seedActivityEvents(t, events)
	r := NewReader(pool)
	ctx := context.Background()

	// Backward (default, newest-first): page with a size that does not
	// evenly divide n, so the last page is partial.
	seen := make(map[string]int)
	q := ActivityQuery{Cluster: "core", Limit: 37, Scope: activity.Scope{All: true}}
	for pages := 0; ; pages++ {
		if pages > 20 {
			t.Fatal("too many pages; keyset paging is not terminating")
		}
		page, err := r.ListActivity(ctx, q)
		if err != nil {
			t.Fatalf("ListActivity backward page %d: %v", pages, err)
		}
		for _, e := range page.Items {
			seen[activity.EventKey(e)]++
		}
		if !page.HasMore {
			break
		}
		q.Cursor = page.NextCursor
	}
	if len(seen) != n {
		t.Fatalf("default paging: saw %d distinct events, want %d", len(seen), n)
	}
	for k, c := range seen {
		if c != 1 {
			t.Fatalf("default paging: event %s seen %d times, want 1", k, c)
		}
	}

	// Range (explicit range covering every seeded row), newest-first.
	seen = make(map[string]int)
	start := base.Add(-time.Hour)
	end := base.Add(time.Duration(n+1) * time.Second)
	q = ActivityQuery{Cluster: "core", Limit: 41, Start: &start, End: &end, Scope: activity.Scope{All: true}}
	for pages := 0; ; pages++ {
		if pages > 20 {
			t.Fatal("too many pages; keyset paging is not terminating")
		}
		page, err := r.ListActivity(ctx, q)
		if err != nil {
			t.Fatalf("ListActivity range page %d: %v", pages, err)
		}
		for _, e := range page.Items {
			seen[activity.EventKey(e)]++
		}
		if !page.HasMore {
			break
		}
		q.Cursor = page.NextCursor
	}
	if len(seen) != n {
		t.Fatalf("range paging: saw %d distinct events, want %d", len(seen), n)
	}
	for k, c := range seen {
		if c != 1 {
			t.Fatalf("range paging: event %s seen %d times, want 1", k, c)
		}
	}
}

// TestListActivity_KeysetPaging_TiedTimestamps seeds several rows that
// share one ts and pages them with a limit small enough that the page
// boundary falls inside that tie group, for the default read and an
// explicit range. (ts,
// event_key) keyset paging must still return every row exactly once: the
// event_key tiebreaker, not ts alone, decides where a page cuts.
func TestListActivity_KeysetPaging_TiedTimestamps(t *testing.T) {
	t.Parallel()

	const n = 20
	base := time.Now().UTC().Truncate(time.Second)
	events := make([]activity.Event, n)
	for i := 0; i < n; i++ {
		events[i] = activity.Event{
			Timestamp:  base,
			Cluster:    "core",
			Namespace:  "ns",
			Controller: "ctrl",
			Source:     "user",
			Type:       "t",
			Message:    fmt.Sprintf("tie-%d", i),
		}
	}
	pool := seedActivityEvents(t, events)
	r := NewReader(pool)
	ctx := context.Background()

	// Backward (default, newest-first): every row shares one ts, so any
	// limit under n forces the boundary inside the tie group.
	seen := make(map[string]int)
	q := ActivityQuery{Cluster: "core", Limit: 7, Scope: activity.Scope{All: true}}
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatal("too many pages; keyset paging is not terminating")
		}
		page, err := r.ListActivity(ctx, q)
		if err != nil {
			t.Fatalf("ListActivity backward page %d: %v", pages, err)
		}
		for _, e := range page.Items {
			seen[activity.EventKey(e)]++
		}
		if !page.HasMore {
			break
		}
		q.Cursor = page.NextCursor
	}
	if len(seen) != n {
		t.Fatalf("default paging: saw %d distinct events, want %d", len(seen), n)
	}
	for k, c := range seen {
		if c != 1 {
			t.Fatalf("default paging: event %s seen %d times, want 1", k, c)
		}
	}

	// Range (explicit range covering the tied timestamp), newest-first.
	seen = make(map[string]int)
	start := base.Add(-time.Second)
	end := base.Add(time.Second)
	q = ActivityQuery{Cluster: "core", Limit: 9, Start: &start, End: &end, Scope: activity.Scope{All: true}}
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatal("too many pages; keyset paging is not terminating")
		}
		page, err := r.ListActivity(ctx, q)
		if err != nil {
			t.Fatalf("ListActivity range page %d: %v", pages, err)
		}
		for _, e := range page.Items {
			seen[activity.EventKey(e)]++
		}
		if !page.HasMore {
			break
		}
		q.Cursor = page.NextCursor
	}
	if len(seen) != n {
		t.Fatalf("range paging: saw %d distinct events, want %d", len(seen), n)
	}
	for k, c := range seen {
		if c != 1 {
			t.Fatalf("range paging: event %s seen %d times, want 1", k, c)
		}
	}
}

// TestListActivity_RangeReadsNewestFirst seeds five rows one second apart
// and pages an explicit range. The first page must hold the newest rows.
func TestListActivity_RangeReadsNewestFirst(t *testing.T) {
	t.Parallel()

	base := time.Now().UTC().Truncate(time.Second)
	events := make([]activity.Event, 5)
	for i := range events {
		events[i] = activity.Event{
			Timestamp: base.Add(time.Duration(i) * time.Second),
			Cluster:   "core", Namespace: "ns", Controller: "ctrl", Source: "operator", Type: "t",
			Message: fmt.Sprintf("row %d", i),
		}
	}
	r := NewReader(seedActivityEvents(t, events), 30)
	ctx := context.Background()
	all := activity.Scope{All: true}
	msgs := func(p ActivityPage) []string {
		out := make([]string, 0, len(p.Items))
		for _, e := range p.Items {
			out = append(out, e.Message)
		}
		return out
	}
	wantPage := func(t *testing.T, got []string, want ...string) {
		t.Helper()
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("page = %v, want %v", got, want)
		}
	}

	start := base.Add(-time.Minute)
	q := ActivityQuery{Limit: 2, Start: &start, Scope: all}
	p1, err := r.ListActivity(ctx, q)
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	wantPage(t, msgs(p1), "row 4", "row 3")
	q.Cursor = p1.NextCursor
	p2, err := r.ListActivity(ctx, q)
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	wantPage(t, msgs(p2), "row 2", "row 1")
	q.Cursor = p2.NextCursor
	p3, err := r.ListActivity(ctx, q)
	if err != nil {
		t.Fatalf("page 3: %v", err)
	}
	wantPage(t, msgs(p3), "row 0")
	if p3.HasMore {
		t.Fatalf("page 3 HasMore = true, want false")
	}

	end := base.Add(3 * time.Second)
	q = ActivityQuery{Limit: 2, Start: &start, End: &end, Scope: all}
	p1, err = r.ListActivity(ctx, q)
	if err != nil {
		t.Fatalf("bounded page 1: %v", err)
	}
	wantPage(t, msgs(p1), "row 2", "row 1")
	q.Cursor = p1.NextCursor
	p2, err = r.ListActivity(ctx, q)
	if err != nil {
		t.Fatalf("bounded page 2: %v", err)
	}
	wantPage(t, msgs(p2), "row 0")
}

// TestListActivity_RetentionEdge proves a read with a retention window
// returns no row older than the window, and that a range start before the
// window reads from the window edge.
func TestListActivity_RetentionEdge(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	events := []activity.Event{
		{Timestamp: now.Add(-49 * time.Hour), Cluster: "core", Namespace: "ns", Controller: "ctrl", Source: "operator", Type: "t", Message: "past"},
		{Timestamp: now.Add(-47 * time.Hour), Cluster: "core", Namespace: "ns", Controller: "ctrl", Source: "operator", Type: "t", Message: "inside"},
		{Timestamp: now.Add(-time.Hour), Cluster: "core", Namespace: "ns", Controller: "ctrl", Source: "operator", Type: "t", Message: "recent"},
	}
	r := NewReader(seedActivityEvents(t, events), 2)
	ctx := context.Background()
	all := activity.Scope{All: true}
	msgs := func(p ActivityPage) string {
		out := make([]string, 0, len(p.Items))
		for _, e := range p.Items {
			out = append(out, e.Message)
		}
		return fmt.Sprint(out)
	}

	t.Run("default read", func(t *testing.T) {
		p, err := r.ListActivity(ctx, ActivityQuery{Limit: 10, Scope: all})
		if err != nil {
			t.Fatalf("ListActivity: %v", err)
		}
		if got := msgs(p); got != "[recent inside]" {
			t.Fatalf("items = %s, want [recent inside]", got)
		}
	})

	t.Run("start before the edge reads from the edge", func(t *testing.T) {
		start := now.Add(-72 * time.Hour)
		p, err := r.ListActivity(ctx, ActivityQuery{Limit: 10, Start: &start, Scope: all})
		if err != nil {
			t.Fatalf("ListActivity: %v", err)
		}
		if got := msgs(p); got != "[recent inside]" {
			t.Fatalf("items = %s, want [recent inside]", got)
		}
	})

	t.Run("range ending before the edge is empty", func(t *testing.T) {
		start, end := now.Add(-72*time.Hour), now.Add(-50*time.Hour)
		p, err := r.ListActivity(ctx, ActivityQuery{Limit: 10, Start: &start, End: &end, Scope: all})
		if err != nil {
			t.Fatalf("ListActivity: %v", err)
		}
		if len(p.Items) != 0 || p.HasMore {
			t.Fatalf("items = %d, HasMore %v; want empty page", len(p.Items), p.HasMore)
		}
	})

	t.Run("cursor pages across the edge start", func(t *testing.T) {
		start := now.Add(-72 * time.Hour)
		q := ActivityQuery{Limit: 1, Start: &start, Scope: all}
		p1, err := r.ListActivity(ctx, q)
		if err != nil {
			t.Fatalf("page 1: %v", err)
		}
		if got := msgs(p1); got != "[recent]" || p1.NextCursor == "" {
			t.Fatalf("page 1 = %s cursor %q, want [recent] with a cursor", got, p1.NextCursor)
		}
		q.Cursor = p1.NextCursor
		p2, err := r.ListActivity(ctx, q)
		if err != nil {
			t.Fatalf("page 2: %v", err)
		}
		if got := msgs(p2); got != "[inside]" || p2.HasMore {
			t.Fatalf("page 2 = %s HasMore %v, want [inside] and no more", got, p2.HasMore)
		}
	})
}

// TestListActivity_CursorErrors covers the two cursor error sentinels
// D4 names: a filter mismatch and a cursor older than the retention
// window.
func TestListActivity_CursorErrors(t *testing.T) {
	t.Parallel()

	base := time.Now().UTC().Truncate(time.Second)
	events := []activity.Event{
		{Timestamp: base, Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "user", Type: "t"},
	}
	pool := seedActivityEvents(t, events)
	ctx := context.Background()

	t.Run("filter mismatch", func(t *testing.T) {
		r := NewReader(pool)
		qA := ActivityQuery{Cluster: "c1", Limit: 1, Scope: activity.Scope{All: true}}
		page, err := r.ListActivity(ctx, qA)
		if err != nil {
			t.Fatalf("seed page: %v", err)
		}
		// Force a cursor to exist by requesting a page smaller than the
		// data: fabricate one from the returned item so this test does not
		// depend on HasMore with only one seeded row.
		cur := encodeActivityCursor(activityCursor{Filters: activityFilterKey(qA), TS: page.Items[0].Timestamp, EventKey: activity.EventKey(page.Items[0])})
		qB := ActivityQuery{Cluster: "c2", Limit: 1, Cursor: cur, Scope: activity.Scope{All: true}}
		if _, err := r.ListActivity(ctx, qB); !errors.Is(err, activity.ErrInvalidCursor) {
			t.Fatalf("got err = %v, want ErrInvalidCursor", err)
		}
	})

	t.Run("expired cursor", func(t *testing.T) {
		r := NewReader(pool, 1) // 1-day retention
		q := ActivityQuery{Cluster: "c1", Limit: 1, Scope: activity.Scope{All: true}}
		oldCursor := encodeActivityCursor(activityCursor{
			Filters: activityFilterKey(q),
			TS:      time.Now().Add(-48 * time.Hour), EventKey: "does-not-matter",
		})
		q.Cursor = oldCursor
		if _, err := r.ListActivity(ctx, q); !errors.Is(err, activity.ErrCursorExpired) {
			t.Fatalf("got err = %v, want ErrCursorExpired", err)
		}
	})
}

// TestActivityRetentionDays proves ActivityRetentionDays reports the day
// count NewReader was constructed with, and still runs checkSchema.
func TestActivityRetentionDays(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)

	r := NewReader(pool, 30)
	days, err := r.ActivityRetentionDays(context.Background())
	if err != nil {
		t.Fatalf("ActivityRetentionDays: %v", err)
	}
	if days != 30 {
		t.Fatalf("days = %d, want 30", days)
	}

	rZero := NewReader(pool)
	days, err = rZero.ActivityRetentionDays(context.Background())
	if err != nil {
		t.Fatalf("ActivityRetentionDays: %v", err)
	}
	if days != 0 {
		t.Fatalf("days = %d, want 0 when NewReader is given none", days)
	}
}

// TestListActivityExcludeBuildEvents asserts the SQL exclusion drops the build
// events and the run requests that repeat a run row, and keeps every
// other event.
func TestListActivityExcludeBuildEvents(t *testing.T) {
	t.Parallel()

	base := time.Now().UTC().Truncate(time.Second)
	events := []activity.Event{
		{Timestamp: base, Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "mite", Type: activity.BuildStartedType, Severity: "info", Message: "started"},
		{Timestamp: base.Add(time.Second), Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "mite", Type: activity.BuildCompletedType, Severity: "info", Message: "completed"},
		{Timestamp: base.Add(2 * time.Second), Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "recorder", Type: activity.BuildFailedType, Severity: "error", Message: "failed"},
		{Timestamp: base.Add(3 * time.Second), Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "recorder", Type: "build.interrupted", Severity: "warning", Message: "interrupted"},
		{Timestamp: base.Add(4 * time.Second), Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "api", Type: "settings.updated", Severity: "info", Message: "settings"},
		// These run requests name no controller. The exclusion reads the type alone.
		{Timestamp: base.Add(5 * time.Second), Cluster: "c1", Source: "mcp", Type: activity.RunRequestedType, Severity: "info", Message: "run"},
		{Timestamp: base.Add(6 * time.Second), Cluster: "c1", Source: "mcp", Type: activity.RunReplayRequestedType, Severity: "info", Message: "replay"},
		{Timestamp: base.Add(7 * time.Second), Cluster: "c1", Source: "mcp", Type: activity.RunRestartRequestedType, Severity: "info", Message: "restart"},
		{Timestamp: base.Add(8 * time.Second), Cluster: "c1", Source: "mcp", Type: "pipeline.branch_scan_requested", Severity: "info", Message: "scan"},
	}
	pool := seedActivityEvents(t, events)
	r := NewReader(pool)
	ctx := context.Background()

	page, err := r.ListActivity(ctx, ActivityQuery{ExcludeBuildEvents: true, Scope: activity.Scope{All: true}})
	if err != nil {
		t.Fatalf("ListActivity with the flag: %v", err)
	}
	got := map[string]bool{}
	for _, e := range page.Items {
		got[e.Message] = true
	}
	if len(page.Items) != 3 || !got["interrupted"] || !got["settings"] || !got["scan"] {
		t.Fatalf("with the flag: %+v, want only the interrupted, settings, and scan events", page.Items)
	}
}

// TestListActivityKeepsRefusedTriggerEvents asserts that the Overview query
// keeps the activity event of a refused trigger. The run groups read leaves
// out a run that started no build, so this event is its only Overview row.
func TestListActivityKeepsRefusedTriggerEvents(t *testing.T) {
	t.Parallel()

	base := time.Now().UTC().Truncate(time.Second)
	events := []activity.Event{
		{Timestamp: base, Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "operator", Type: "command.failed", Actor: "alice", Reason: "trigger_build", Severity: "warning", Message: "person refusal"},
		{Timestamp: base.Add(1 * time.Second), Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "operator", Type: "command.failed", Actor: "varroa-recorder", Reason: "trigger_build", Severity: "warning", Message: "cron refusal"},
		{Timestamp: base.Add(2 * time.Second), Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "recorder", Type: "build.claim_vetoed", Severity: "warning", Message: "vetoed"},
		{Timestamp: base.Add(3 * time.Second), Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "mite", Type: activity.BuildStartedType, Severity: "info", Message: "started"},
		{Timestamp: base.Add(4 * time.Second), Cluster: "c1", Source: "mcp", Type: activity.RunRequestedType, Severity: "info", Message: "run"},
		{Timestamp: base.Add(5 * time.Second), Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "mite", Type: "connected", Severity: "info", Message: "connected"},
	}
	pool := seedActivityEvents(t, events)
	r := NewReader(pool)
	ctx := context.Background()

	page, err := r.ListActivity(ctx, ActivityQuery{ExcludeRoutineSignIns: true, ExcludeBuildEvents: true, ExcludeRoutineEvents: true, Scope: activity.Scope{All: true}})
	if err != nil {
		t.Fatalf("ListActivity: %v", err)
	}
	got := map[string]bool{}
	for _, e := range page.Items {
		got[e.Message] = true
	}
	if len(page.Items) != 3 || !got["person refusal"] || !got["cron refusal"] || !got["vetoed"] {
		t.Fatalf("Overview query: %+v, want only the person refusal, cron refusal, and vetoed events", page.Items)
	}
}

// TestListActivityExcludeRoutineEvents asserts the SQL exclusion keeps exactly
// the events that the Go rule activity.IsRoutineEvent does not match.
func TestListActivityExcludeRoutineEvents(t *testing.T) {
	t.Parallel()

	base := time.Now().UTC().Truncate(time.Second)
	events := []activity.Event{
		{Timestamp: base, Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "mite", Type: "connected", Severity: "info", Message: "connected"},
		{Timestamp: base.Add(1 * time.Second), Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "operator", Type: "phase", Severity: "info", Message: "phase"},
		{Timestamp: base.Add(2 * time.Second), Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "operator", Type: "provisioning.completed", Severity: "info", Message: "provisioning"},
		{Timestamp: base.Add(3 * time.Second), Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "mite", Type: "item.created", Actor: "varroa-mite", Severity: "info", Message: "mite item"},
		{Timestamp: base.Add(4 * time.Second), Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "jenkins", Type: "item.created", Actor: "", Severity: "info", Message: "system item"},
		{Timestamp: base.Add(5 * time.Second), Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "jenkins", Type: "item.created", Actor: "nathan", Severity: "info", Message: "person item"},
		{Timestamp: base.Add(6 * time.Second), Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "operator", Type: "provisioning.failed", Severity: "error", Message: "failed"},
		{Timestamp: base.Add(7 * time.Second), Cluster: "c1", Namespace: "ns", Controller: "ctrl", Source: "operator", Type: "cell.rolled", Severity: "info", Message: "rolled"},
	}
	pool := seedActivityEvents(t, events)
	r := NewReader(pool)
	ctx := context.Background()

	page, err := r.ListActivity(ctx, ActivityQuery{ExcludeRoutineEvents: true, Scope: activity.Scope{All: true}})
	if err != nil {
		t.Fatalf("ListActivity with the flag: %v", err)
	}
	got := map[string]bool{}
	for _, e := range page.Items {
		got[e.Message] = true
	}
	want := map[string]bool{"person item": true, "failed": true, "rolled": true}
	if len(page.Items) != len(want) {
		t.Fatalf("with the flag: %+v, want exactly the person item, failed, and rolled events", page.Items)
	}
	for m := range want {
		if !got[m] {
			t.Fatalf("with the flag: %q is missing from %+v", m, page.Items)
		}
	}
}

// TestActivityFilterKey_ExcludeRoutineEvents proves the cursor fingerprint
// holds the routine exclusion only when it is set.
func TestActivityFilterKey_ExcludeRoutineEvents(t *testing.T) {
	t.Parallel()

	unset := ActivityQuery{Scope: activity.Scope{All: true}}
	set := unset
	set.ExcludeRoutineEvents = true

	if activityFilterKey(unset) == activityFilterKey(set) {
		t.Fatal("the flagged and unflagged queries share a cursor fingerprint")
	}
	if !strings.Contains(activityFilterKey(set), "excludeRoutineEvents") {
		t.Fatalf("the flagged key %q does not name the exclusion", activityFilterKey(set))
	}
	if strings.Contains(activityFilterKey(unset), "excludeRoutineEvents") {
		t.Fatalf("the unset flag changed the key: %q", activityFilterKey(unset))
	}
}

// TestListActivity_TenantScopePushdown asserts the tenant part of the scope:
// a listed tenant admits its own rows of a shared cell, AllTenants admits
// every row that names a tenant, and neither admits a cell row that names
// no tenant. It also asserts the ingest stores the tenant column.
func TestListActivity_TenantScopePushdown(t *testing.T) {
	t.Parallel()

	base := time.Now().UTC().Truncate(time.Second)
	events := []activity.Event{
		{Timestamp: base, Cluster: "c1", Namespace: "cells", Controller: "cell-1", Source: "recorder", Type: "build.failed", Tenant: "payments", ItemPath: "payments/app", Message: "own"},
		{Timestamp: base.Add(time.Second), Cluster: "c1", Namespace: "cells", Controller: "cell-1", Source: "recorder", Type: "build.failed", Tenant: "billing", ItemPath: "billing/app", Message: "other"},
		{Timestamp: base.Add(2 * time.Second), Cluster: "c1", Namespace: "cells", Controller: "cell-1", Source: "mite", Type: "connected", Message: "cell"},
		{Timestamp: base.Add(3 * time.Second), Cluster: "c1", Namespace: "ns-a", Controller: "ctrl-a", Source: "mite", Type: "connected", Message: "ns-a"},
	}
	pool := seedActivityEvents(t, events)
	r := NewReader(pool)
	ctx := context.Background()

	var stored int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM varroa.activity WHERE tenant = 'payments' AND payload->>'tenant' = 'payments'`).Scan(&stored); err != nil {
		t.Fatalf("read tenant column: %v", err)
	}
	if stored != 1 {
		t.Fatalf("rows with tenant payments = %d, want 1", stored)
	}

	messages := func(scope activity.Scope) []string {
		t.Helper()
		page, err := r.ListActivity(ctx, ActivityQuery{Scope: scope})
		if err != nil {
			t.Fatalf("ListActivity(%+v): %v", scope, err)
		}
		out := make([]string, 0, len(page.Items))
		for _, e := range page.Items {
			out = append(out, e.Message)
		}
		return out
	}
	for _, tt := range []struct {
		scope activity.Scope
		want  string
	}{
		{activity.Scope{Tenants: []string{"payments"}}, "own"},
		{activity.Scope{AllTenants: true}, "other,own"},
		{activity.Scope{Namespaces: []string{"ns-a"}, Tenants: []string{"payments"}}, "ns-a,own"},
		{activity.Scope{Tenants: []string{"shipping"}}, ""},
	} {
		if got := strings.Join(messages(tt.scope), ","); got != tt.want {
			t.Errorf("scope %+v: rows = %q, want %q", tt.scope, got, tt.want)
		}
	}
}

// TestActivityFilterKey_TenantScope asserts a cursor of one tenant scope
// does not resume another, and a scope with no tenant part keeps its key.
func TestActivityFilterKey_TenantScope(t *testing.T) {
	plain := activityFilterKey(ActivityQuery{Scope: activity.Scope{Namespaces: []string{"ns-a"}}})
	if !strings.HasSuffix(plain, "false|false|[ns-a]") {
		t.Fatalf("key %q gained a part for a scope with no tenant part", plain)
	}
	payments := activityFilterKey(ActivityQuery{Scope: activity.Scope{Tenants: []string{"payments"}}})
	billing := activityFilterKey(ActivityQuery{Scope: activity.Scope{Tenants: []string{"billing"}}})
	all := activityFilterKey(ActivityQuery{Scope: activity.Scope{AllTenants: true}})
	if payments == billing || payments == all || billing == all {
		t.Fatalf("tenant scopes share a key: %q %q %q", payments, billing, all)
	}
	app := activityFilterKey(ActivityQuery{Scope: activity.Scope{TenantJobs: []activity.TenantJobs{{Tenant: "payments", Patterns: []string{"^payments/(?:app)$"}}}}})
	deploy := activityFilterKey(ActivityQuery{Scope: activity.Scope{TenantJobs: []activity.TenantJobs{{Tenant: "payments", Patterns: []string{"^payments/(?:deploy)$"}}}}})
	if app == deploy || app == payments || app == plain {
		t.Fatalf("job-pattern scopes share a key: %q %q", app, deploy)
	}
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	sinceA := activityFilterKey(ActivityQuery{Scope: activity.Scope{Tenants: []string{"payments"}, Since: []activity.TenantSince{{Tenant: "payments", At: at}}}})
	sinceB := activityFilterKey(ActivityQuery{Scope: activity.Scope{Tenants: []string{"payments"}, Since: []activity.TenantSince{{Tenant: "payments", At: at.Add(time.Hour)}}}})
	if sinceA != sinceB || sinceA != payments {
		t.Fatalf("a Since time changed the key: %q %q %q", sinceA, sinceB, payments)
	}
}
