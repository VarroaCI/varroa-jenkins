package recordstore

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

const (
	identityJob    = "app"
	identityBranch = testJobPath + "/main"
)

// identityRequest is the request of the test cell for a run of the branch item
// path, whose SCM head is ref.
func identityRequest(path, ref string, runID uuid.UUID) identity.Request {
	return identity.Request{Namespace: testNamespace, Cell: "cell-a", CellInstance: "pod-a", Subject: identity.Subject{
		Purpose: identity.PurposeBuild, Tenant: testTenant, ItemPath: path, Job: identityJob,
		RefType: identity.RefBranch, Ref: ref, Fork: "false", Repository: "https://git.example.org/acme/app.git",
		Script: identity.ScriptRepository, RunID: runID.String(),
	}}
}

// itemRequest is the lookup of the test cell for an item with no known run.
func itemRequest(path, ref string) identity.Request {
	req := identityRequest(path, ref, uuid.Nil)
	req.Subject.Purpose, req.Subject.RunID, req.Subject.Script = identity.PurposeJob, "", ""
	return req
}

// seedIdentityRun grants a run of req, writes its start mark and its first event,
// and returns its identifier.
func seedIdentityRun(t *testing.T, pool *pgxpool.Pool, db *sql.DB, req ClaimRequest) uuid.UUID {
	t.Helper()
	runID := seedIdentityIntent(t, pool, db, req)
	env := newTestEnvelope(t, runID, req.IntentKey, KindRunStarted, RunStartedPayload{})
	env.JobPath, env.Tenant, env.Cluster = req.JobPath, req.Tenant, req.Cluster
	env.Namespace, env.Cell, env.CellInstance = req.Namespace, req.Cell, req.CellInstance
	mustApply(t, NewIngester(pool, nil, nil), env)
	return runID
}

// seedIdentityIntent grants a run of req and writes its start mark.
func seedIdentityIntent(t *testing.T, pool *pgxpool.Pool, db *sql.DB, req ClaimRequest) uuid.UUID {
	t.Helper()
	runID := uuid.MustParse(mustGrant(t, NewLedger(pool, nil), req).RunID)
	if _, err := db.Exec(`UPDATE varroa.run_intents SET start_marked_at = now() WHERE run_id = $1`, runID); err != nil {
		t.Fatal(err)
	}
	return runID
}

func branchClaim(intentKey string) ClaimRequest {
	req := newTestClaimRequest(intentKey, 0)
	req.JobPath = identityBranch
	return req
}

// endRun writes the end of a run. reason is the interrupted reason, or "".
func endRun(t *testing.T, db *sql.DB, runID uuid.UUID, result, reason string) {
	t.Helper()
	res, err := db.Exec(`UPDATE varroa.runs SET status = 'COMPLETED', result = $2, ended_at = now(),
		payload = COALESCE(payload, '{}'::jsonb) || jsonb_build_object('interrupted_reason', $3::text) WHERE run_id = $1`, runID, result, reason)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("%d runs rows of %s, want 1", n, runID)
	}
}

func placeTenant(t *testing.T, db *sql.DB, tenant, cell, instance string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO varroa.tenant_placements (cluster, tenant, namespace, cell, generation, cell_instance, cell_alive)
		VALUES ($1, $2, $3, $4, 1, $5, true)`, testCluster, tenant, testNamespace, cell, instance); err != nil {
		t.Fatal(err)
	}
}

// cellFacts asks for the facts of a cell request and builds the claims, as the
// signer does.
func cellFacts(t *testing.T, pool *pgxpool.Pool, req identity.Request) (identity.Claims, error) {
	t.Helper()
	facts, err := NewIdentityFactReader(pool).Facts(context.Background(), testCluster, bus.IdentityKindCell, req)
	if err != nil {
		return identity.Claims{}, err
	}
	claims, err := identity.BuildClaims(facts)
	if err != nil {
		t.Fatalf("the facts have no claims: %v", err)
	}
	return claims, nil
}

func wantClaims(t *testing.T, pool *pgxpool.Pool, req identity.Request) identity.Claims {
	t.Helper()
	claims, err := cellFacts(t, pool, req)
	if err != nil {
		t.Fatalf("no identity: %v", err)
	}
	return claims
}

func wantRefused(t *testing.T, pool *pgxpool.Pool, what string, req identity.Request) {
	t.Helper()
	var refusal identityRefusal
	if _, err := cellFacts(t, pool, req); !errors.As(err, &refusal) {
		t.Errorf("%s: %v, want a refusal", what, err)
	}
}

// TestIdentityLookupsLeaveConnections pins that the lookups never hold the whole
// pool. The pool connects to nothing, so it needs no database.
func TestIdentityLookupsLeaveConnections(t *testing.T) {
	t.Parallel()
	for conns, want := range map[string]int{"1": 1, "4": 2, "9": 4} {
		pool, err := pgxpool.New(context.Background(), "postgres://127.0.0.1:1/none?pool_max_conns="+conns)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		reader := NewIdentityFactReader(pool)
		if cap(reader.slots) != want {
			t.Errorf("%d lookups at a time with %s connections, want %d", cap(reader.slots), conns, want)
		}
		for range want {
			reader.slots <- struct{}{}
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := reader.Facts(ctx, testCluster, bus.IdentityKindCell, identityRequest(identityBranch, "main", uuid.New())); !errors.Is(err, context.Canceled) {
			t.Errorf("a lookup over the bound does not wait for a slot: %v", err)
		}
		if n := pool.Stat().AcquireCount() + pool.Stat().CanceledAcquireCount(); n != 0 {
			t.Errorf("a lookup over the bound asks the pool %d times", n)
		}
	}
}

func TestIdentityOtherTenant(t *testing.T) {
	t.Parallel()
	pool, db := setupLedgerPool(t)
	placeTenant(t, db, testTenant, "cell-a", "pod-a")
	placeTenant(t, db, "billing", "cell-b", "pod-b")
	own := seedIdentityRun(t, pool, db, branchClaim("manual:own"))
	if got := wantClaims(t, pool, identityRequest(identityBranch, "main", own)); got.Tenant != testTenant || got.UpstreamTenant != testTenant || got.RunID != own.String() {
		t.Errorf("claims %+v", got)
	}

	other := branchClaim("manual:billing")
	other.Tenant, other.JobPath, other.Cell, other.CellInstance = "billing", "billing/app/main", "cell-b", "pod-b"
	foreign := seedIdentityRun(t, pool, db, other)

	asOther := func(req identity.Request) identity.Request {
		req.Subject.Tenant, req.Subject.ItemPath = "billing", "billing/app/main"
		return req
	}
	wantRefused(t, pool, "an item of a tenant on another cell", asOther(itemRequest(identityBranch, "main")))
	wantRefused(t, pool, "a run of another tenant", asOther(identityRequest(identityBranch, "main", foreign)))
	wantRefused(t, pool, "the own run with another tenant", asOther(identityRequest(identityBranch, "main", own)))
	wantRefused(t, pool, "the run of another tenant with the own tenant", identityRequest(identityBranch, "main", foreign))
	mixed := itemRequest(identityBranch, "main")
	mixed.Subject.ItemPath = "billing/app/main"
	wantRefused(t, pool, "an item path of another tenant", mixed)
	none := itemRequest("nobody/app/main", "main")
	none.Subject.Tenant = "nobody"
	wantRefused(t, pool, "a tenant with no placement", none)
}

func TestIdentityOtherCell(t *testing.T) {
	t.Parallel()
	pool, db := setupLedgerPool(t)
	placeTenant(t, db, testTenant, "cell-a", "pod-a")
	run := seedIdentityRun(t, pool, db, branchClaim("manual:cell"))
	good := identityRequest(identityBranch, "main", run)
	wantClaims(t, pool, good)

	for what, edit := range map[string]func(*identity.Request){
		"another instance":         func(r *identity.Request) { r.CellInstance = "pod-b" },
		"no instance":              func(r *identity.Request) { r.CellInstance = "" },
		"another cell":             func(r *identity.Request) { r.Cell = "cell-b" },
		"another namespace":        func(r *identity.Request) { r.Namespace = "other" },
		"another branch item":      func(r *identity.Request) { r.Subject.ItemPath = testJobPath + "/dev" },
		"another job":              func(r *identity.Request) { r.Subject.Job = "other" },
		"no job":                   func(r *identity.Request) { r.Subject.Job = "" },
		"another run":              func(r *identity.Request) { r.Subject.RunID = newTestUUIDv7String() },
		"no run":                   func(r *identity.Request) { r.Subject.RunID = "x" },
		"a claimed replaced mark":  func(r *identity.Request) { r.Subject.Script = identity.ScriptReplaced },
		"a purpose of another one": func(r *identity.Request) { r.Subject.Purpose = identity.PurposeForge },
		"a NUL byte":               func(r *identity.Request) { r.Cell = "cell-a\x00" },
	} {
		req := good
		edit(&req)
		wantRefused(t, pool, what, req)
	}
	facts := NewIdentityFactReader(pool)
	if _, err := facts.Facts(context.Background(), "member-b", bus.IdentityKindCell, good); err == nil {
		t.Error("another cluster gets the identity")
	}

	granted := uuid.MustParse(mustGrant(t, NewLedger(pool, nil), branchClaim("manual:granted")).RunID)
	wantRefused(t, pool, "a run with no start mark", identityRequest(identityBranch, "main", granted))
	marked := seedIdentityIntent(t, pool, db, branchClaim("manual:marked"))
	wantClaims(t, pool, identityRequest(identityBranch, "main", marked))

	endRun(t, db, run, "SUCCESS", "")
	wantRefused(t, pool, "a run that ended", good)
}

func TestIdentityAfterTakeover(t *testing.T) {
	t.Parallel()
	pool, db := setupLedgerPool(t)
	runID := seedMeshRunningRun(t, pool, db)
	if _, err := db.Exec(`UPDATE varroa.run_intents SET start_marked_at = now() WHERE run_id = $1`, runID); err != nil {
		t.Fatal(err)
	}
	seedMeshPlacement(t, db, "pod-live", "pod-live")
	old := identityRequest(testJobPath, "", runID)
	old.CellInstance = meshDeadInstance
	old.Subject.Ref, old.Subject.RefType = "", ""
	wantClaims(t, pool, old)

	metrics, err := NewInterruptedMetrics(noop.NewMeterProvider())
	if err != nil {
		t.Fatal(err)
	}
	actions, err := NewActionMetrics(noop.NewMeterProvider())
	if err != nil {
		t.Fatal(err)
	}
	if got := runTakeover(t, pool, newTestActionConn(t), metrics, actions); got != 1 {
		t.Fatalf("%d moves, want 1", got)
	}
	wantRefused(t, pool, "the earlier cell", old)
	moved := old
	moved.Cell, moved.CellInstance = meshTargetCell, "pod-live"
	if got := wantClaims(t, pool, moved); got.RunID != runID.String() || got.Purpose != identity.PurposeBuild {
		t.Errorf("claims %+v", got)
	}
}

func TestIdentityOfHeartbeatLostRun(t *testing.T) {
	t.Parallel()
	pool, db := setupLedgerPool(t)
	run := seedIdentityRun(t, pool, db, branchClaim("manual:silent"))
	req := identityRequest(identityBranch, "main", run)
	endRun(t, db, run, "INTERRUPTED", ReasonHeartbeatLost)
	wantClaims(t, pool, req)
	req.CellInstance = "pod-new"
	wantRefused(t, pool, "a new pod", req)
	req.CellInstance = "pod-a"
	for _, reason := range []string{ReasonStartLost, ReasonCellLost, ""} {
		endRun(t, db, run, "INTERRUPTED", reason)
		wantRefused(t, pool, "the reason "+reason, req)
	}
}

func TestIdentityBranchNames(t *testing.T) {
	t.Parallel()
	pool, db := setupLedgerPool(t)
	for ref, item := range map[string]string{"feature/x": "feature%2Fx", "a%2Fb": "a%252Fb", "ü": "ü"} {
		claim := branchClaim("manual:" + item)
		claim.JobPath = testJobPath + "/" + item
		run := seedIdentityRun(t, pool, db, claim)
		if got := wantClaims(t, pool, identityRequest(claim.JobPath, ref, run)); got.Ref != ref || got.Job != identityJob {
			t.Errorf("the branch %s: ref %q, job %q", ref, got.Ref, got.Job)
		}
		if item != ref {
			wantRefused(t, pool, "the decoded path of "+ref, identityRequest(testJobPath+"/"+ref, ref, run))
		}
	}
}

func TestIdentityReplay(t *testing.T) {
	t.Parallel()
	pool, db := setupLedgerPool(t)
	wantReplay := func(what string, run uuid.UUID, replayed bool) {
		t.Helper()
		got := wantClaims(t, pool, identityRequest(identityBranch, "main", run))
		if !replayed {
			if got.Purpose != identity.PurposeBuild || got.Ref != "main" || got.Script != identity.ScriptRepository || got.ReplayedRef != "" {
				t.Errorf("%s: claims %+v, want a build", what, got)
			}
			return
		}
		if got.Purpose != identity.PurposeReplay || got.Script != identity.ScriptReplaced || got.ReplayedRef != "main" || got.Ref != "" || got.RefType != "" {
			t.Errorf("%s: claims %+v, want a replay", what, got)
		}
	}
	// unmark removes the mark, as a recorder of an earlier version writes it.
	unmark := func(run uuid.UUID) {
		t.Helper()
		if _, err := db.Exec(`UPDATE varroa.run_intents SET script_replaced = false WHERE run_id = $1`, run); err != nil {
			t.Fatal(err)
		}
	}
	child := func(scheme string, source uuid.UUID) uuid.UUID {
		t.Helper()
		key := scheme + ":" + source.String()
		if scheme != "retry" {
			key += ":" + newTestUUIDv7String()
		}
		return seedIdentityIntent(t, pool, db, branchClaim(key))
	}

	normal := seedIdentityIntent(t, pool, db, branchClaim("manual:normal"))
	wantReplay("a build", normal, false)
	page := branchClaim("manual:page")
	page.ScriptReplaced = true
	wantReplay("a replay in the Jenkins page", seedIdentityIntent(t, pool, db, page), true)

	replay := child("replay", normal)
	wantReplay("a replay", replay, true)
	unmark(replay)
	wantReplay("a replay with no mark", replay, true)

	restart := child("restart", replay)
	unmark(restart)
	again := child("restart", restart)
	unmark(again)
	wantReplay("a restart of a restart of a replay, with no mark", again, true)
	wantReplay("a restart of a build", child("restart", normal), false)
	wantReplay("a retry of a replay", child("retry", replay), false)

	lost := child("restart", uuid.Must(uuid.NewV7()))
	unmark(lost)
	wantReplay("a restart with a lost source", lost, true)

	last := normal
	for range maxRunSources {
		last = child("restart", last)
	}
	wantReplay("a restart with eight sources", last, false)
	ninth := child("restart", last)
	unmark(ninth)
	wantReplay("a restart with nine sources", ninth, true)
}

func TestItemReadDuringHeartbeatLostReplay(t *testing.T) {
	t.Parallel()
	pool, db := setupLedgerPool(t)
	placeTenant(t, db, testTenant, "cell-a", "pod-a")
	item := itemRequest(identityBranch, "main")
	if got := wantClaims(t, pool, item); got.Purpose != identity.PurposeJob || got.Ref != "main" || got.RunID != "" || got.UpstreamTenant != "" {
		t.Errorf("claims with no replay: %+v", got)
	}

	source := seedIdentityIntent(t, pool, db, branchClaim("manual:source"))
	replay := seedIdentityRun(t, pool, db, branchClaim("replay:"+source.String()+":"+newTestUUIDv7String()))
	wantReplay := func(what string) {
		t.Helper()
		got := wantClaims(t, pool, item)
		if got.Purpose != identity.PurposeReplay || got.ReplayedRef != "main" || got.Script != identity.ScriptReplaced || got.RunID != "" || got.UpstreamTenant != "" {
			t.Errorf("%s: claims %+v, want a replay with no run", what, got)
		}
	}
	wantReplay("a live replay")

	// The rule is for one item, and not for its project.
	other := itemRequest(testJobPath+"/dev", "dev")
	if got := wantClaims(t, pool, other); got.Purpose != identity.PurposeJob {
		t.Errorf("another branch: purpose %s", got.Purpose)
	}
	project := itemRequest(testJobPath, "")
	project.Subject.Purpose, project.Subject.RefType = identity.PurposeProject, ""
	if got := wantClaims(t, pool, project); got.Purpose != identity.PurposeProject {
		t.Errorf("the project: purpose %s", got.Purpose)
	}

	endRun(t, db, replay, "INTERRUPTED", ReasonHeartbeatLost)
	wantReplay("a silent replay in the live pod")
	item.CellInstance = "pod-new"
	if got := wantClaims(t, pool, item); got.Purpose != identity.PurposeJob {
		t.Errorf("a replay of an old pod: purpose %s", got.Purpose)
	}
	item.CellInstance = "pod-a"
	endRun(t, db, replay, "SUCCESS", "")
	if got := wantClaims(t, pool, item); got.Purpose != identity.PurposeJob {
		t.Errorf("a replay that ended: purpose %s", got.Purpose)
	}
}

func TestItemReadOfFinishedRun(t *testing.T) {
	t.Parallel()
	pool, db := setupLedgerPool(t)
	placeTenant(t, db, testTenant, "cell-a", "pod-a")
	finished := seedIdentityRun(t, pool, db, branchClaim("manual:finished"))
	endRun(t, db, finished, "SUCCESS", "")
	replay := seedIdentityRun(t, pool, db, branchClaim("replay:"+finished.String()+":"+newTestUUIDv7String()))

	poll := itemRequest(identityBranch, "main")
	poll.Subject.RunID = finished.String()
	if got := wantClaims(t, pool, poll); got.Purpose != identity.PurposeJob || got.RunID != "" {
		t.Errorf("a poll: claims %+v, want a job with no run", got)
	}
	// A lookup cannot name another run to avoid the rule.
	otherItem := branchClaim("manual:dev")
	otherItem.JobPath = testJobPath + "/dev"
	dev := seedIdentityRun(t, pool, db, otherItem)
	endRun(t, db, dev, "SUCCESS", "")
	for what, id := range map[string]string{
		"a live run": replay.String(), "an unknown run": newTestUUIDv7String(), "no identifier": "x", "a run of another item": dev.String(),
	} {
		poll.Subject.RunID = id
		if got := wantClaims(t, pool, poll); got.Purpose != identity.PurposeReplay {
			t.Errorf("%s: purpose %s, want replay", what, got.Purpose)
		}
	}
}
