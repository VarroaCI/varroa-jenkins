package recordstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

// identityRefusal is a request that never gets an identity. Its text is for the
// log, and it holds no value of the request.
type identityRefusal string

func (r identityRefusal) Error() string { return string(r) }

// identityPurposes lists the purposes of each identity subject.
var identityPurposes = map[string][]identity.Purpose{
	bus.IdentityKindCell:      {identity.PurposeBuild, identity.PurposeReplay, identity.PurposeJob, identity.PurposeProject},
	bus.IdentityKindOperator:  {identity.PurposeForge, identity.PurposeAgentTask},
	bus.IdentityKindAssistant: {identity.PurposeAssistant},
}

// IdentityFactReader checks an identity request against the ledger and the
// placement, and answers the facts that the recorder signs. Each lookup uses one
// connection at a time, and slots gives the lookups half of the pool, or one
// connection. The ledger claims and the ingest then find the other connections.
type IdentityFactReader struct {
	pool  *pgxpool.Pool
	slots chan struct{}
}

// NewIdentityFactReader returns a reader over pool.
func NewIdentityFactReader(pool *pgxpool.Pool) *IdentityFactReader {
	slots := 1
	if pool != nil {
		slots = max(1, int(pool.Config().MaxConns)/2)
	}
	return &IdentityFactReader{pool: pool, slots: make(chan struct{}, slots)}
}

// Facts answers the facts of one request. cluster and kind come from the subject
// of the request. An identityRefusal says that the request never gets an identity.
// Each other error is a failure of the store.
//
// The purpose of the answer comes from the ledger: a request for build or replay
// gets the one that the script mark gives.
func (r *IdentityFactReader) Facts(ctx context.Context, cluster, kind string, req identity.Request) (identity.Facts, error) {
	s := req.Subject
	if !slices.Contains(identityPurposes[kind], s.Purpose) {
		return identity.Facts{}, identityRefusal("the subject does not give this purpose")
	}
	if err := errors.Join(s.Check(), identity.CheckStrings(cluster, req.Namespace, req.Cell, req.CellInstance)); err != nil {
		return identity.Facts{}, identityRefusal(err.Error())
	}
	facts := identity.Facts{Cluster: cluster, Subject: s}
	if kind != bus.IdentityKindCell {
		return facts, nil
	}
	if s.Script == identity.ScriptReplaced {
		return identity.Facts{}, identityRefusal("only the ledger can say that a script is replaced")
	}
	if !itemMatchesJob(s) {
		return identity.Facts{}, identityRefusal("the item path does not match the tenant and the job")
	}
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	case <-ctx.Done():
		return identity.Facts{}, ctx.Err()
	}
	var replaced bool
	var err error
	switch s.Purpose {
	case identity.PurposeBuild, identity.PurposeReplay:
		facts.Subject.Purpose = identity.PurposeBuild
		replaced, err = r.runFacts(ctx, req, &facts)
	default:
		replaced, err = r.itemFacts(ctx, req, &facts)
	}
	if err != nil {
		return identity.Facts{}, err
	}
	if replaced {
		facts.Subject.Purpose, facts.Subject.Script = identity.PurposeReplay, identity.ScriptReplaced
		facts.ReplayedRef = facts.Subject.Ref
		facts.Subject.Ref, facts.Subject.RefType = "", ""
	}
	return facts, nil
}

// itemMatchesJob compares the item path with the tenant and the job, byte for
// byte. The item of a ref is one segment below its project.
func itemMatchesJob(s identity.Subject) bool {
	if s.Tenant == "" || s.Job == "" {
		return false
	}
	rest, ok := strings.CutPrefix(s.ItemPath, s.Tenant+"/"+s.Job)
	if !ok {
		return false
	}
	if s.Purpose == identity.PurposeProject || s.Ref == "" {
		return rest == ""
	}
	branch, ok := strings.CutPrefix(rest, "/")
	return ok && branch != "" && !strings.Contains(branch, "/")
}

// liveRunSQL matches an intent row ri whose build runs. A run with no runs row
// yet is live after its start mark. A heartbeat-lost run is live, because the
// mark says only that its cell was silent.
const liveRunSQL = `ri.start_marked_at IS NOT NULL
	AND (runs.run_id IS NULL OR runs.status NOT IN ('COMPLETED', 'DUPLICATE') OR ` + heartbeatLostRunSQL + `)`

// joinRunSQL joins the runs row of an intent row ri. Both hold the time of the
// grant, so the join reads one partition.
const joinRunSQL = `LEFT JOIN varroa.runs ON runs.run_id = ri.run_id AND runs.created_at = ri.created_at`

// runFacts checks the row of the run, and adds the run and its starter to facts.
// It reports whether the run has a replaced script.
//
// The placement generation is not a part of the match: a move of the run to
// another cell changes the owner and keeps the generation. The instance is the
// UID of the pod, so it already stops the earlier cell.
func (r *IdentityFactReader) runFacts(ctx context.Context, req identity.Request, facts *identity.Facts) (bool, error) {
	runID, err := uuid.Parse(req.Subject.RunID)
	if err != nil {
		return false, identityRefusal("the run has no valid identifier")
	}
	var one int
	err = r.pool.QueryRow(ctx, `
		SELECT 1 FROM varroa.run_intents ri `+joinRunSQL+`
		 WHERE ri.run_id = $1 AND ri.cluster = $2 AND ri.tenant = $3 AND ri.job_path = $4
		   AND ri.namespace = $5 AND ri.cell = $6 AND ri.cell_instance = $7 AND `+liveRunSQL,
		runID, facts.Cluster, req.Subject.Tenant, req.Subject.ItemPath,
		req.Namespace, req.Cell, req.CellInstance).Scan(&one)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, identityRefusal("the ledger has no live run of this cell with these facts")
	case err != nil:
		return false, fmt.Errorf("read the run of an identity request: %w", err)
	}
	replaced, err := scriptMarked(ctx, r.pool, runID)
	if err != nil {
		return false, err
	}
	facts.Subject.RunID = runID.String()
	facts.UpstreamTenant, err = upstreamTenantOf(ctx, r.pool, runID)
	return replaced, err
}

// itemFacts checks that the tenant is placed on the cell. It reports whether a
// replaced script can be behind the lookup of a job. A lookup that names a
// finished run of the item is a poll, and no script runs in a poll.
func (r *IdentityFactReader) itemFacts(ctx context.Context, req identity.Request, facts *identity.Facts) (bool, error) {
	s := req.Subject
	facts.Subject.RunID, facts.Subject.Script = "", ""
	placed, exists, err := readTenantPlacementMembers(ctx, r.pool, facts.Cluster, s.Tenant)
	if err != nil {
		return false, err
	}
	if _, ok := memberForCell(placed, req.Namespace, req.Cell); !exists || !ok {
		return false, identityRefusal("the tenant is not placed on this cell")
	}
	if s.Purpose != identity.PurposeJob {
		return false, nil
	}
	if s.RunID != "" {
		finished, err := runFinished(ctx, r.pool, facts.Cluster, s)
		if err != nil || finished {
			return false, err
		}
	}
	return replacedScriptLives(ctx, r.pool, facts.Cluster, req.CellInstance, s.ItemPath)
}

// runFinished reports whether the run that s names is a run of the same item that
// has ended. Each other run answers false, so the test for a replaced script then
// applies.
func runFinished(ctx context.Context, db livenessQuerier, cluster string, s identity.Subject) (bool, error) {
	runID, err := uuid.Parse(s.RunID)
	if err != nil {
		return false, nil //nolint:nilerr // A text that names no run names no finished run.
	}
	var finished bool
	err = db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM varroa.run_intents ri `+joinRunSQL+`
		 WHERE ri.run_id = $1 AND ri.cluster = $2 AND ri.tenant = $3 AND ri.job_path = $4
		   AND runs.status IN ('COMPLETED', 'DUPLICATE') AND NOT `+heartbeatLostRunSQL+`)`,
		runID, cluster, s.Tenant, s.ItemPath).Scan(&finished)
	if err != nil {
		return false, fmt.Errorf("read the finished run of an identity request: %w", err)
	}
	return finished, nil
}

// replacedScriptLives reports whether a live run of jobPath in the pod
// cellInstance has a replaced script. A run of an earlier pod never counts,
// because its script ended with the pod. The first segment of jobPath is the
// tenant.
func replacedScriptLives(ctx context.Context, db identityRows, cluster, cellInstance, jobPath string) (bool, error) {
	tenant, _, _ := strings.Cut(jobPath, "/")
	rows, err := db.Query(ctx, `
		SELECT ri.run_id FROM varroa.run_intents ri `+joinRunSQL+`
		 WHERE ri.cluster = $1 AND ri.tenant = $2 AND ri.job_path = $3 AND ri.cell_instance = $4
		   AND (ri.script_replaced OR ri.intent_key LIKE 'replay:%' OR ri.intent_key LIKE 'restart:%')
		   AND `+liveRunSQL+`
		 ORDER BY ri.script_replaced DESC`, cluster, tenant, jobPath, cellInstance)
	if err != nil {
		return false, fmt.Errorf("read the live replays of an item: %w", err)
	}
	candidates, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return false, fmt.Errorf("read the live replays of an item: %w", err)
	}
	for _, runID := range candidates {
		if marked, err := scriptMarked(ctx, db, runID); err != nil || marked {
			return marked, err
		}
	}
	return false, nil
}

// identityRows is the part of a pool that replacedScriptLives uses.
type identityRows interface {
	livenessQuerier
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}
