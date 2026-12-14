package recordstore

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

// storedTenantCreatedAt reads tenant_created_at of the testCluster row of
// testTenant. A NULL column answers the zero time.
func storedTenantCreatedAt(t *testing.T, db *sql.DB) time.Time {
	t.Helper()
	var created sql.NullTime
	if err := db.QueryRow(`
		SELECT tenant_created_at FROM varroa.tenant_placements WHERE cluster = $1 AND tenant = $2
	`, testCluster, testTenant).Scan(&created); err != nil {
		t.Fatalf("read tenant_created_at: %v", err)
	}
	if !created.Valid {
		return time.Time{}
	}
	return created.Time.UTC()
}

// TestTenantSyncAnnounce_StoresTheTenantCreationTime asserts the announce
// stores the reported creation time, keeps it over an announce that reports
// none, and clears it on a take-over that reports none.
func TestTenantSyncAnnounce_StoresTheTenantCreationTime(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	conn := newTestSyncConn(t)
	first := fenceTenantCreatedAt
	second := fenceTenantCreatedAt.Add(48 * time.Hour)

	req := announceIncarnation(1, "pod-1", "uid-old")
	req.TenantCreatedAt = &first
	sendTenantSync(t, pool, conn, req)
	if got := storedTenantCreatedAt(t, db); !got.Equal(first) {
		t.Fatalf("stored after the first announce = %v, want %v", got, first)
	}

	sendTenantSync(t, pool, conn, announceIncarnation(1, "pod-1", "uid-old"))
	if got := storedTenantCreatedAt(t, db); !got.Equal(first) {
		t.Fatalf("stored after an announce with no time = %v, want %v", got, first)
	}

	sendTenantSync(t, pool, conn, announceIncarnation(1, "pod-2", "uid-new"))
	if got := storedTenantCreatedAt(t, db); !got.IsZero() {
		t.Fatalf("stored after a take-over with no time = %v, want NULL", got)
	}

	req = announceIncarnation(1, "pod-2", "uid-new")
	req.TenantCreatedAt = &second
	sendTenantSync(t, pool, conn, req)
	if got := storedTenantCreatedAt(t, db); !got.Equal(second) {
		t.Fatalf("stored after the new object reports its time = %v, want %v", got, second)
	}
}

// TestLiveTenantCreatedAt_AnswersTheNewestLiveRowOutsideTheCluster asserts
// the BFF read skips the excluded cluster, a torn-down row, and a row with
// no creation time, and answers the newest value of the remaining rows.
func TestLiveTenantCreatedAt_AnswersTheNewestLiveRowOutsideTheCluster(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	seedLivePlacementCreatedAt(t, db, testCluster, "local-only", `{}`, fenceTenantCreatedAt)
	seedLivePlacementCreatedAt(t, db, "member-b", "payments", `{}`, fenceTenantCreatedAt)
	seedLivePlacementCreatedAt(t, db, "member-c", "payments", `{}`, fenceTenantCreatedAt.Add(time.Hour))
	seedLivePlacementCreatedAt(t, db, "member-b", "unknown", `{}`, time.Time{})
	if _, err := db.Exec(`
		INSERT INTO varroa.tenant_placements (cluster, tenant, namespace, cell, generation, tenant_created_at)
		VALUES ('member-b', 'gone', 'ns', 'cell', 0, $1)
	`, fenceTenantCreatedAt); err != nil {
		t.Fatalf("seed torn-down row: %v", err)
	}

	got, err := NewReader(pool).LiveTenantCreatedAt(context.Background(), testCluster)
	if err != nil {
		t.Fatalf("LiveTenantCreatedAt: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("answer = %v, want only payments", got)
	}
	if want := fenceTenantCreatedAt.Add(time.Hour); !got["payments"].Equal(want) {
		t.Fatalf("payments = %v, want %v", got["payments"], want)
	}
}

// TestKeptTenantCreatedAt covers the store rule of the announce.
func TestKeptTenantCreatedAt(t *testing.T) {
	t.Parallel()

	stored := fenceTenantCreatedAt
	reported := fenceTenantCreatedAt.Add(time.Hour)
	var zero time.Time
	cases := []struct {
		name     string
		stored   *time.Time
		reported *time.Time
		takeOver bool
		want     *time.Time
	}{
		{"a reported value wins", &stored, &reported, false, &reported},
		{"a reported value wins on a take-over", &stored, &reported, true, &reported},
		{"no report keeps the stored value", &stored, nil, false, &stored},
		{"a zero report keeps the stored value", &stored, &zero, false, &stored},
		{"a take-over with no report clears the value", &stored, nil, true, nil},
		{"no value stays no value", nil, nil, false, nil},
	}
	for _, tc := range cases {
		got := keptTenantCreatedAt(tc.stored, tc.reported, tc.takeOver)
		switch {
		case tc.want == nil && got != nil:
			t.Errorf("%s: got %v, want nil", tc.name, *got)
		case tc.want != nil && (got == nil || !got.Equal(*tc.want)):
			t.Errorf("%s: got %v, want %v", tc.name, got, *tc.want)
		}
	}
}
