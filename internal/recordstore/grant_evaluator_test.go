package recordstore

import (
	"context"
	"database/sql"
	"testing"

	"github.com/jackc/pgx/v5"
)

// seedGrantPlacement inserts one varroa.tenant_placements row with an
// explicit namespace, cell, generation, and policy, for a GrantEvaluator
// test that needs full control over every compared field.
func seedGrantPlacement(t *testing.T, db *sql.DB, cluster, tenant, namespace, cell string, generation int64, policyJSON string) {
	t.Helper()
	if _, err := db.Exec(`
		INSERT INTO varroa.tenant_placements (cluster, tenant, namespace, cell, generation, policy)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb)
	`, cluster, tenant, namespace, cell, generation, policyJSON); err != nil {
		t.Fatalf("seed tenant placement: %v", err)
	}
}

// TestCheckPlacementOrders covers the placement-fencing capability's five
// orders across the four call-site paths, including the path distinction
// on order 1. The member order runs before the generation order, and the
// generation order answers the retryable NOT_READY.
func TestCheckPlacementOrders(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	evaluator := NewGrantEvaluator(pool)
	ctx := context.Background()

	seedGrantPlacement(t, db, "core", "acme", "ns-a", "cell-a", 3, "{}")
	seedGrantPlacement(t, db, "core", "zero-gen", "ns-zero", "cell-zero", 0, "{}")

	baseline := func(path GrantPath) PlacementInput {
		return PlacementInput{
			Path:                path,
			Cluster:             "core",
			Namespace:           "ns-a",
			Cell:                "cell-a",
			Tenant:              "acme",
			PlacementGeneration: 3,
		}
	}

	tests := []struct {
		name      string
		in        PlacementInput
		wantAllow bool
		wantCode  string
	}{
		{
			name:      "order 1: a claim with no placement row continues",
			in:        PlacementInput{Path: GrantPathClaim, Cluster: "core", Tenant: "ghost"},
			wantAllow: true,
		},
		{
			name:      "order 1: a request with no placement row is vetoed",
			in:        PlacementInput{Path: GrantPathRequest, Cluster: "core", Tenant: "ghost"},
			wantAllow: false,
			wantCode:  ReasonCrossTenant,
		},
		{
			name:      "order 1: a lock with no placement row is vetoed",
			in:        PlacementInput{Path: GrantPathLock, Cluster: "core", Tenant: "ghost"},
			wantAllow: false,
			wantCode:  ReasonCrossTenant,
		},
		{
			name:      "order 1: a fan-out with no placement row is a retryable skip",
			in:        PlacementInput{Path: GrantPathFanout, Cluster: "core", Tenant: "ghost"},
			wantAllow: false,
			wantCode:  ReasonNotReady,
		},
		{
			name: "a single-tenant controller with no row at all is never fenced",
			in: PlacementInput{
				Path: GrantPathClaim, Cluster: "core", Namespace: "ns-zero", Cell: "cell-zero",
				Tenant: "no-row-at-all", PlacementGeneration: 0,
			},
			wantAllow: true,
		},
		{
			name: "order 2: a generation-zero row on both sides allows",
			in: PlacementInput{
				Path: GrantPathRequest, Cluster: "core", Namespace: "ns-zero", Cell: "cell-zero",
				Tenant: "zero-gen", PlacementGeneration: 0,
			},
			wantAllow: true,
		},
		{
			name:      "order 5: the claim path allows a matching row",
			in:        baseline(GrantPathClaim),
			wantAllow: true,
		},
		{
			name:      "order 5: the request path allows a matching row",
			in:        baseline(GrantPathRequest),
			wantAllow: true,
		},
		{
			name: "order 4: the claim path holds a stale generation",
			in: func() PlacementInput {
				p := baseline(GrantPathClaim)
				p.PlacementGeneration = 2
				return p
			}(),
			wantAllow: false,
			wantCode:  ReasonNotReady,
		},
		{
			name: "order 4: the lock path holds a stale generation",
			in: func() PlacementInput {
				p := baseline(GrantPathLock)
				p.PlacementGeneration = 2
				return p
			}(),
			wantAllow: false,
			wantCode:  ReasonNotReady,
		},
		{
			name: "order 3: the request path vetoes a cell of no member",
			in: func() PlacementInput {
				p := baseline(GrantPathRequest)
				p.Cell = "cell-b"
				return p
			}(),
			wantAllow: false,
			wantCode:  ReasonFenced,
		},
		{
			name: "order 3: the claim path vetoes a namespace of no member",
			in: func() PlacementInput {
				p := baseline(GrantPathClaim)
				p.Namespace = "ns-b"
				return p
			}(),
			wantAllow: false,
			wantCode:  ReasonFenced,
		},
		{
			name: "the fan-out path ignores generation and cell once placed",
			in: func() PlacementInput {
				p := baseline(GrantPathFanout)
				p.PlacementGeneration = 999
				p.Cell = "wrong-cell"
				return p
			}(),
			wantAllow: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := evaluator.CheckPlacement(ctx, tc.in)
			if err != nil {
				t.Fatalf("CheckPlacement: %v", err)
			}
			if got.Allow != tc.wantAllow {
				t.Fatalf("Allow = %v, want %v (result %+v)", got.Allow, tc.wantAllow, got)
			}
			if !tc.wantAllow && got.ReasonCode != tc.wantCode {
				t.Fatalf("ReasonCode = %q, want %q", got.ReasonCode, tc.wantCode)
			}
		})
	}
}

// TestCheckOrders covers the tenant-export-grant capability's eight
// grant orders on both resource kinds.
func TestCheckOrders(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	evaluator := NewGrantEvaluator(pool)
	ctx := context.Background()

	// The caller's own cell hosts tenant "alpha".
	seedGrantPlacement(t, db, "core", "alpha", "ns-caller", "cell-caller", 0, "{}")
	// Tenant "beta" exports the job "api" and the lock glob "deploy-*" to
	// "alpha".
	seedGrantPlacement(t, db, "core", "beta", "ns-target", "cell-target", 0,
		`{"exports":[{"job":"api","callers":["alpha"]},{"locks":["deploy-*"],"callers":["alpha"]}]}`)

	callerPlacement := PlacementInput{
		Path: GrantPathRequest, Cluster: "core", Namespace: "ns-caller",
		Cell: "cell-caller", Tenant: "alpha", PlacementGeneration: 0,
	}

	tests := []struct {
		name      string
		in        GrantInput
		wantAllow bool
		wantCode  string
	}{
		{
			name: "order 6: an ordinary build costs no grant lookup",
			in: GrantInput{
				PlacementInput: callerPlacement,
				CallerTenant:   "",
				TargetTenant:   "no-such-tenant-anywhere",
				ResourceKind:   GrantResourceJob,
				Resource:       "beta/api",
			},
			wantAllow: true,
		},
		{
			name: "order 7: a same-tenant call needs no grant",
			in: GrantInput{
				PlacementInput: callerPlacement,
				CallerTenant:   "alpha",
				TargetTenant:   "alpha",
				ResourceKind:   GrantResourceJob,
				Resource:       "alpha/anything",
			},
			wantAllow: true,
		},
		{
			name: "order 8: a job with no sanctioned scheme is refused despite a grant",
			in: GrantInput{
				PlacementInput:  callerPlacement,
				CallerTenant:    "alpha",
				TargetTenant:    "beta",
				ResourceKind:    GrantResourceJob,
				Resource:        "beta/api",
				IntentKeyScheme: IntentSchemeManual,
			},
			wantAllow: false,
			wantCode:  ReasonCrossTenant,
		},
		{
			name: "order 8: a retry scheme is accepted",
			in: GrantInput{
				PlacementInput:  callerPlacement,
				CallerTenant:    "alpha",
				TargetTenant:    "beta",
				ResourceKind:    GrantResourceJob,
				Resource:        "beta/api",
				IntentKeyScheme: IntentSchemeRetry,
			},
			wantAllow: true,
		},
		{
			name: "order 8 does not apply to a lock",
			in: GrantInput{
				PlacementInput: callerPlacement,
				CallerTenant:   "alpha",
				TargetTenant:   "beta",
				ResourceKind:   GrantResourceLock,
				Resource:       "deploy-prod",
			},
			wantAllow: true,
		},
		{
			name: "order 11: a job outside every export pattern is refused",
			in: GrantInput{
				PlacementInput:  callerPlacement,
				CallerTenant:    "alpha",
				TargetTenant:    "beta",
				ResourceKind:    GrantResourceJob,
				Resource:        "beta/web",
				IntentKeyScheme: IntentSchemeUpstream,
			},
			wantAllow: false,
			wantCode:  ReasonCrossTenant,
		},
		{
			name: "order 11: a lock outside every export glob is refused",
			in: GrantInput{
				PlacementInput: callerPlacement,
				CallerTenant:   "alpha",
				TargetTenant:   "beta",
				ResourceKind:   GrantResourceLock,
				Resource:       "staging-db",
			},
			wantAllow: false,
			wantCode:  ReasonCrossTenant,
		},
		{
			name: "order 12: an unlisted caller is refused for a job",
			in: GrantInput{
				PlacementInput:  callerPlacement,
				CallerTenant:    "payments",
				TargetTenant:    "beta",
				ResourceKind:    GrantResourceJob,
				Resource:        "beta/api",
				IntentKeyScheme: IntentSchemeUpstream,
			},
			wantAllow: false,
			wantCode:  ReasonCrossTenant,
		},
		{
			name: "order 13: a granted job caller passes",
			in: GrantInput{
				PlacementInput:  callerPlacement,
				CallerTenant:    "alpha",
				TargetTenant:    "beta",
				ResourceKind:    GrantResourceJob,
				Resource:        "beta/api",
				IntentKeyScheme: IntentSchemeUpstream,
			},
			wantAllow: true,
		},
		{
			name: "order 13: a granted lock caller passes",
			in: GrantInput{
				PlacementInput: callerPlacement,
				CallerTenant:   "alpha",
				TargetTenant:   "beta",
				ResourceKind:   GrantResourceLock,
				Resource:       "deploy-prod",
			},
			wantAllow: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := evaluator.Check(ctx, tc.in)
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			if got.Allow != tc.wantAllow {
				t.Fatalf("Allow = %v, want %v (result %+v)", got.Allow, tc.wantAllow, got)
			}
			if !tc.wantAllow && got.ReasonCode != tc.wantCode {
				t.Fatalf("ReasonCode = %q, want %q", got.ReasonCode, tc.wantCode)
			}
		})
	}
}

// TestCheckOrder12UnionOfOverlappingExportEntries asserts order 12 grants
// a caller listed on any matching entry, not only the first one a
// broader glob also matches.
func TestCheckOrder12UnionOfOverlappingExportEntries(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	evaluator := NewGrantEvaluator(pool)
	ctx := context.Background()

	seedGrantPlacement(t, db, "core", "payments", "ns-caller", "cell-caller", 0, "{}")
	// "beta" exports "release/*" to "search" and, in a second, more
	// specific entry, "release/prod" to "payments". Both entries match
	// "release/prod".
	seedGrantPlacement(t, db, "core", "beta", "ns-target", "cell-target", 0,
		`{"exports":[{"job":"release/*","callers":["search"]},{"job":"release/prod","callers":["payments"]}]}`)

	got, err := evaluator.Check(ctx, GrantInput{
		PlacementInput: PlacementInput{
			Path: GrantPathRequest, Cluster: "core", Namespace: "ns-caller",
			Cell: "cell-caller", Tenant: "payments", PlacementGeneration: 0,
		},
		CallerTenant:    "payments",
		TargetTenant:    "beta",
		ResourceKind:    GrantResourceJob,
		Resource:        "beta/release/prod",
		IntentKeyScheme: IntentSchemeUpstream,
	})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !got.Allow {
		t.Fatalf("Allow = false, want true (result %+v): payments is granted through the second matching entry", got)
	}
}

// TestCheckNoSuchTargetTenant asserts order 9: a target tenant with no
// placement row anywhere is refused, naming the tenant.
func TestCheckNoSuchTargetTenant(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	evaluator := NewGrantEvaluator(pool)
	ctx := context.Background()

	seedGrantPlacement(t, db, "core", "alpha", "ns-caller", "cell-caller", 0, "{}")

	got, err := evaluator.Check(ctx, GrantInput{
		PlacementInput: PlacementInput{
			Path: GrantPathRequest, Cluster: "core", Namespace: "ns-caller",
			Cell: "cell-caller", Tenant: "alpha", PlacementGeneration: 0,
		},
		CallerTenant:    "alpha",
		TargetTenant:    "ghost",
		ResourceKind:    GrantResourceJob,
		Resource:        "ghost/api",
		IntentKeyScheme: IntentSchemeUpstream,
	})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if got.Allow {
		t.Fatal("want a veto for a target tenant that does not exist, got granted")
	}
	if got.ReasonCode != ReasonCrossTenant {
		t.Fatalf("ReasonCode = %q, want %q", got.ReasonCode, ReasonCrossTenant)
	}
}

// TestCheckAmbiguousTargetTenant asserts order 10: a target tenant name
// that exists in two clusters, and not in the caller's own, is refused
// rather than guessed.
func TestCheckAmbiguousTargetTenant(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	evaluator := NewGrantEvaluator(pool)
	ctx := context.Background()

	seedGrantPlacement(t, db, "core-x", "gamma", "ns-x", "cell-x", 0, "{}")
	seedGrantPlacement(t, db, "core-y", "gamma", "ns-y", "cell-y", 0, "{}")

	got, err := evaluator.Check(ctx, GrantInput{
		PlacementInput: PlacementInput{
			// The claim path never vetoes on a missing row, so the
			// caller's own cluster needs no placement row of its own
			// for this test to reach the grant orders.
			Path: GrantPathClaim, Cluster: "core-caller", Tenant: "gamma", PlacementGeneration: 0,
		},
		CallerTenant:    "alpha",
		TargetTenant:    "gamma",
		ResourceKind:    GrantResourceJob,
		Resource:        "gamma/api",
		IntentKeyScheme: IntentSchemeUpstream,
	})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if got.Allow {
		t.Fatal("want a veto for an ambiguous target tenant, got granted")
	}
	if got.ReasonCode != ReasonCrossTenant {
		t.Fatalf("ReasonCode = %q, want %q", got.ReasonCode, ReasonCrossTenant)
	}
}

// taskGrantInput is the question of a build of alpha about a task of beta.
func taskGrantInput(target, task string) GrantInput {
	return GrantInput{
		PlacementInput: PlacementInput{
			Path: GrantPathRequest, Cluster: "core", Namespace: "ns-alpha", Cell: "cell-alpha", Tenant: "alpha", PlacementGeneration: 3,
		},
		CallerTenant: "alpha", TargetTenant: target, ResourceKind: GrantResourceTask, Resource: task,
	}
}

// alphaPlacement is the placement that taskGrantInput names.
func alphaPlacement(t *testing.T) tenantPlacementFenceRow {
	t.Helper()
	row := tenantPlacementFenceRow{namespace: "ns-alpha", cell: "cell-alpha", generation: 3}
	var err error
	if row.members, err = decodePlacementMembers(nil, nil, placementScalars{cell: "cell-alpha", namespace: "ns-alpha"}); err != nil {
		t.Fatal(err)
	}
	return row
}

// TestGrantEvaluatorTask asks Check and CheckTx the same questions about tasks.
func TestGrantEvaluatorTask(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	evaluator := NewGrantEvaluator(pool)
	ctx := context.Background()
	seedGrantPlacement(t, db, "core", "alpha", "ns-alpha", "cell-alpha", 3, "{}")
	seedGrantPlacement(t, db, "core", "beta", "ns-beta", "cell-beta", 1, `{"exports":[
		{"tasks":["review","scan"],"callers":["alpha"]}, {"tasks":["re*","**"],"callers":["alpha"]},
		{"job":"fix","callers":["alpha"]}, {"locks":["lock-only"],"callers":["alpha"]},
		{"tasks":["private"],"callers":["payments"]}]}`)
	seedGrantPlacement(t, db, "member-b", "edge", "ns-edge", "cell-edge", 1, `{"exports":[{"tasks":["review"],"callers":["alpha"]}]}`)
	for _, tenant := range []string{"beta", "edge"} {
		if _, err := db.Exec(`UPDATE varroa.tenant_placements SET incarnation = $1 WHERE tenant = $2`, "uid-"+tenant, tenant); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name string
		in   GrantInput
		// deny is the reason of the metric. An empty text is a grant.
		deny string
	}{
		{"A granted task passes", taskGrantInput("beta", "review"), ""},
		{"the second name of an entry passes", taskGrantInput("beta", "scan"), ""},
		{"a lone export of a member cluster passes", taskGrantInput("edge", "review"), ""},
		{"A pattern grants no task", taskGrantInput("beta", "report"), denialReasonNoTaskExport},
		{"A task outside every export is refused", taskGrantInput("beta", "other"), denialReasonNoTaskExport},
		{"A job export gives no task", taskGrantInput("beta", "fix"), denialReasonNoTaskExport},
		{"a lock export gives no task", taskGrantInput("beta", "lock-only"), denialReasonNoTaskExport},
		{"A caller that is not named is refused", taskGrantInput("beta", "private"), denialReasonCallerNotListed},
		{"a tenant that does not exist", taskGrantInput("ghost", "review"), denialReasonNoTarget},
		{"a task export gives no job", func() GrantInput {
			in := taskGrantInput("beta", "beta/review")
			in.ResourceKind, in.IntentKeyScheme = GrantResourceJob, IntentSchemeUpstream
			return in
		}(), denialReasonNoJobExport},
		{"a task export gives no lock", func() GrantInput {
			in := taskGrantInput("beta", "review")
			in.ResourceKind = GrantResourceLock
			return in
		}(), denialReasonNoLockExport},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := evaluator.Check(ctx, tc.in)
			if err != nil {
				t.Fatal(err)
			}
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			placement, placed, err := readTenantPlacementForShare(ctx, tx, "core", "alpha")
			if err != nil {
				t.Fatal(err)
			}
			inTx, facts, err := evaluator.CheckTx(ctx, tx, GrantTxInput{GrantInput: tc.in, placement: placement, placed: placed})
			if err != nil || inTx != got {
				t.Fatalf("CheckTx = %+v, %v; Check = %+v", inTx, err, got)
			}
			if got.Allow != (tc.deny == "") || !got.Allow && (got.ReasonCode != ReasonCrossTenant || crossTenantGrantDenialReason(got.Message) != tc.deny) {
				t.Errorf("result = %+v, want the denial %q", got, tc.deny)
			}
			if want := "uid-" + tc.in.TargetTenant; got.Allow && facts.TenantUID != want {
				t.Errorf("Tenant UID = %q, want %q", facts.TenantUID, want)
			}
		})
	}
	t.Run("CheckTx keeps the orders of the placement", func(t *testing.T) {
		in := taskGrantInput("beta", "review")
		in.PlacementGeneration = 2
		row := alphaPlacement(t)
		// Each veto comes before the first read, so a nil transaction is enough.
		if got, _, err := evaluator.CheckTx(ctx, nil, GrantTxInput{GrantInput: in, placement: row, placed: true}); err != nil || got.ReasonCode != ReasonNotReady {
			t.Errorf("a stale placement = %+v, %v; want NOT_READY", got, err)
		}
		if got, _, err := evaluator.CheckTx(ctx, nil, GrantTxInput{GrantInput: in}); err != nil || got.ReasonCode != ReasonCrossTenant {
			t.Errorf("no placement = %+v, %v; want CROSS_TENANT", got, err)
		}
	})
}

// changingTx runs after when a statement of the transaction has its snapshot.
type changingTx struct {
	pgx.Tx
	reads int
	after func(n int)
}

func (c *changingTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	rows, err := c.Tx.Query(ctx, sql, args...)
	c.reads++
	c.after(c.reads)
	return rows, err
}

func (c *changingTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	row := c.Tx.QueryRow(ctx, sql, args...)
	c.reads++
	c.after(c.reads)
	return row
}

// TestCheckTxReadsOnce changes the export and the Tenant object after each read of
// the transaction. The answer never has the policy of one object and the UID of the
// other one.
func TestCheckTxReadsOnce(t *testing.T) {
	t.Parallel()

	pool, db := setupLedgerPool(t)
	ctx := context.Background()
	seedGrantPlacement(t, db, "core", "beta", "ns-beta", "cell-beta", 1, "{}")
	const granted = `{"exports":[{"tasks":["review"],"callers":["alpha"]}]}`
	set := func(uid, policy string) {
		if _, err := db.Exec(`UPDATE varroa.tenant_placements SET incarnation = $1, policy = $2::jsonb WHERE tenant = 'beta'`, uid, policy); err != nil {
			t.Error(err)
		}
	}
	in := taskGrantInput("beta", "review")
	row := alphaPlacement(t)
	for _, tc := range []struct {
		name          string
		before, after string
		allow         bool
	}{
		{"the export ends", granted, "{}", true},
		{"the export starts", "{}", granted, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set("uid-before", tc.before)
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			changing := &changingTx{Tx: tx, after: func(int) { set("uid-after", tc.after) }}
			got, facts, err := NewGrantEvaluator(nil).CheckTx(ctx, changing, GrantTxInput{GrantInput: in, placement: row, placed: true})
			if err != nil || got.Allow != tc.allow || facts.TenantUID != "uid-before" || changing.reads != 1 {
				t.Errorf("result = %+v of %q, %v after %d reads; want allow %t of uid-before after 1 read",
					got, facts.TenantUID, err, changing.reads, tc.allow)
			}
		})
	}
}
