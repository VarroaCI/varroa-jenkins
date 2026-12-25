package recordstore

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// crossTenantBuildSeqPattern matches design.md D6's build-kind seq
// segment: a lowercase "s" and a 1-based ordinal with no leading zero.
var crossTenantBuildSeqPattern = regexp.MustCompile(`^s[1-9][0-9]*$`)

// handleCrossTenantBuild implements the build kind: design.md D6's
// identity reservation. req.JobPath arrives folder relative to
// req.TargetTenant, the documented wire form; this handler rejects a
// malformed seq, then qualifies the job path once, before the grant
// check and before the published action carries it. It runs the
// request-path grant, then reserves the run identifier against the
// ledger. It calls no identifier-deriving function; C4 withdrew it. It
// writes no run_intents row of its own: the target cell's claim gate
// creates the one row, so this responder only reads run_intents, writes
// an upstream_origins row for a verified caller run, and publishes a
// trigger_run action.
//
// While the home slot of the job holds no cell, a build whose key has no
// run answers NOT_READY. It publishes nothing and writes nothing. The
// caller then repeats the same request, and the repeat carries the
// parameters again. A PENDING answer always means that the recorder
// published an action.
//
// A repeat with no run publishes a second action only after the home of the
// job moved away from the controller of the first one. The first command
// waits for its controller, also while that controller sleeps. Both actions
// carry one run identifier, so the target runs one build.
//
// The kind also serves an intra-tenant forward, whose caller tenant
// equals its target tenant. Such a request carries its own intent key,
// and the responder then derives none. A forward also keeps the caller's
// run identifier: the API answered that identifier to its caller, and
// the intent key names it. A new identifier leaves the answered run
// QUEUED until the claim expiry. A forward also answers NOT_READY, and
// publishes nothing, while the home is the calling cell. The claimer then
// retries, and never drops the build.
//
// A cell names both the caller run and the key of each claim, so a key
// alone proves no target. A caller run of another tenant answers
// INVALID_KEY before the key is read. The ledger read names the target
// tenant and its cluster, so a row of another tenant changes no answer. A
// derived key belongs to one job: an origin row of another target, or a
// stored row of another job, answers INVALID_KEY. The refusal is permanent:
// a PENDING answer would make the step wait for a run that never appears.
func handleCrossTenantBuild(ctx context.Context, deps CrossTenantDeps, req CrossTenantRequest) (CrossTenantResponse, error) {
	if !crossTenantBuildSeqPattern.MatchString(req.Seq) {
		return CrossTenantResponse{Code: CodeInternal,
			Error: fmt.Sprintf("seq %q must match s<n>, a 1-based ordinal", req.Seq)}, nil
	}

	suppliedKey, resp, ok := crossTenantSuppliedKey(req)
	if !ok {
		return resp, nil
	}
	forward := suppliedKey != ""
	var forwardRunID uuid.UUID
	if forward {
		id, _, err := parseRunUUIDv7(req.CallerRunID)
		if err != nil {
			return CrossTenantResponse{ReasonCode: ReasonInvalidKey,
				Message: fmt.Sprintf("caller_run_id of a forward: %v", err)}, nil
		}
		forwardRunID = id
	}

	qualifiedJobPath := qualifyCrossTenantJobPath(req.TargetTenant, req.JobPath)

	grant, err := deps.Evaluator.Check(ctx, GrantInput{
		PlacementInput: PlacementInput{
			Path:                GrantPathRequest,
			Cluster:             req.Cluster,
			Namespace:           req.Namespace,
			Cell:                req.Cell,
			Tenant:              req.CallerTenant,
			PlacementGeneration: req.PlacementGeneration,
		},
		CallerTenant:    req.CallerTenant,
		TargetTenant:    req.TargetTenant,
		ResourceKind:    GrantResourceJob,
		Resource:        qualifiedJobPath,
		IntentKeyScheme: IntentSchemeUpstream,
	})
	if err != nil {
		return CrossTenantResponse{}, err
	}
	if !grant.Allow {
		return CrossTenantResponse{ReasonCode: grant.ReasonCode, Message: grant.Message}, nil
	}

	callerProven := false
	if !forward {
		matches, foreign, err := callerRunMatches(ctx, deps.Pool, req.CallerRunID, req.Cluster, req.CallerTenant, req.CallerJobPath)
		if err != nil {
			return CrossTenantResponse{}, err
		}
		if foreign {
			return CrossTenantResponse{ReasonCode: ReasonInvalidKey,
				Message: fmt.Sprintf("the caller run %s is not a run of tenant %s", req.CallerRunID, req.CallerTenant)}, nil
		}
		callerProven = matches
	}

	intentKey := suppliedKey
	if intentKey == "" {
		intentKey = fmt.Sprintf("%s:%s:%s", IntentSchemeUpstream, req.CallerRunID, req.Seq)
	}
	target, err := resolveCrossTenantTargetPlacement(ctx, deps.Pool, req.Cluster, req.TargetTenant, qualifiedJobPath)
	if err != nil {
		return CrossTenantResponse{}, err
	}
	// The run of an earlier call stays on the cluster of that call's action,
	// also after the target tenant moves to another cluster.
	intentCluster := target.cluster
	var origin upstreamOrigin
	originFound := false
	if !forward {
		origin, originFound, err = readUpstreamOrigin(ctx, deps.Pool, intentKey)
		if err != nil {
			return CrossTenantResponse{}, err
		}
		if originFound {
			if origin.tenant != req.TargetTenant || origin.jobPath != qualifiedJobPath {
				return crossTenantKeyRefusal(intentKey), nil
			}
			intentCluster = origin.cluster
		}
	}
	intent, found, err := deps.Reader.GetIntentByKey(ctx, intentCluster, req.TargetTenant, intentKey)
	if err != nil {
		return CrossTenantResponse{}, err
	}
	if found {
		// A forward tests no job, because its job can be renamed between the
		// claim and a repeated forward.
		if !forward && intent.JobPath != qualifiedJobPath {
			return crossTenantKeyRefusal(intentKey), nil
		}
		rec, recFound, err := readCrossTenantRunRecord(ctx, deps.Pool, intent.RunID)
		if err != nil {
			return CrossTenantResponse{}, err
		}
		resp := CrossTenantResponse{RunID: intent.RunID}
		if recFound {
			resp.State = crossTenantRunState(rec)
			resp.Result = rec.result
			resp.BuildNumber = rec.buildNumber
		} else {
			resp.State = CrossTenantStateQueued
		}
		return resp, nil
	}
	if originFound {
		// A refused trigger and a cancelled queued run hold no intent. Such a
		// run is the answer of this call, so the call starts no other run.
		endedRunID, rec, ended, err := readCrossTenantRunOfKey(ctx, deps.Pool, origin.intentKeyOwner, intentKey)
		if err != nil {
			return CrossTenantResponse{}, err
		}
		if ended {
			return crossTenantRunAnswer(endedRunID, rec), nil
		}
	}

	runID := forwardRunID
	switch {
	case originFound && origin.runID != nil:
		runID = *origin.runID
	case !forward:
		runID, err = uuid.NewV7()
		if err != nil {
			return CrossTenantResponse{}, fmt.Errorf("mint reserved run id: %w", err)
		}
	}

	if target.cell == "" {
		// A PENDING answer would lose the build. A waiting step then only
		// reads the status, and the caller of a forward cancels its own
		// queue item on any answer with no reason code.
		return CrossTenantResponse{ReasonCode: ReasonNotReady,
			Message: fmt.Sprintf("the home slot of job %s holds no cell", qualifiedJobPath)}, nil
	}
	if forward && target.cluster == req.Cluster && target.namespace == req.Namespace && target.cell == req.Cell {
		// The caller's home map is newer than the recorder's. A trigger
		// back to the calling cell would run the same run id there again.
		return CrossTenantResponse{ReasonCode: ReasonNotReady,
			Message: fmt.Sprintf("the home of job %s is the calling cell %s", qualifiedJobPath, req.Cell)}, nil
	}
	if originFound && origin.sentTo(target.cluster, target.namespace, target.cell) {
		// The first command still waits for this controller.
		return CrossTenantResponse{State: CrossTenantStatePending}, nil
	}
	definitions, err := readActionParameterDefinitions(ctx, deps.Pool, target.cluster, req.TargetTenant, qualifiedJobPath, req.Params)
	if err != nil {
		return CrossTenantResponse{}, err
	}
	actor := crossTenantActorPrefix + req.CallerTenant
	if callerProven {
		// The origin row names only a producer run that the ledger granted
		// to the caller's own tenant and job. An unproven caller run still
		// publishes the build. Its child run gets no upstream link, and the
		// status read by intent key has no origin row to test the run with.
		// The write precedes the action, because the caller polls by intent
		// key after the pending answer.
		runID, err = recordUpstreamOrigin(ctx, deps.Pool, upstreamTrigger{
			intentKey: intentKey, cluster: target.cluster, tenant: req.TargetTenant, jobPath: qualifiedJobPath,
			runID: runID, actor: actor,
		})
		if err != nil {
			return CrossTenantResponse{}, err
		}
	}
	action := LedgerAction{
		Kind:                 LedgerActionTriggerRun,
		Cluster:              target.cluster,
		Namespace:            target.namespace,
		Controller:           target.cell,
		Actor:                actor,
		ParameterDefinitions: definitions,
		RunID:                runID.String(),
		IntentKey:            intentKey,
		JobPath:              qualifiedJobPath,
		Parameters:           req.Params,
	}
	if err := PublishLedgerAction(deps.Conn, action); err != nil {
		return CrossTenantResponse{}, err
	}
	if forward {
		return CrossTenantResponse{RunID: runID.String(), State: CrossTenantStatePending}, nil
	}
	if err := storeUpstreamAddress(ctx, deps.Pool, intentKey, target.namespace, target.cell); err != nil {
		// The build is on its way. The next status poll reads no address and
		// makes the step repeat the call under the same run.
		slog.Warn("store build trigger address failed", "intent_key", intentKey, "error", err)
	}
	return CrossTenantResponse{State: CrossTenantStatePending}, nil
}

// crossTenantKeyRefusal is the answer for an intent key that names another
// target than the call, or that names no single run. The message names the
// key alone, never the tenant, the job, or the identifier of a stored run.
func crossTenantKeyRefusal(intentKey string) CrossTenantResponse {
	return CrossTenantResponse{ReasonCode: ReasonInvalidKey,
		Message: fmt.Sprintf("the intent key %s names a run that this call did not start", intentKey)}
}

// crossTenantSuppliedKey answers the intent key the caller supplied on a
// build request, and the refusal to send when the request may not carry
// one. An empty key with ok true means the responder derives its own.
//
// The responder reads a supplied key only from the caller's own tenant.
// An intra-tenant forward must preserve the claimer's key, so a cron fire
// on two members reaches one ledger row. A cross-tenant caller may not
// supply one: the grant's intent-key-scheme order tests a key the
// recorder derived, and a caller-supplied key would meet that order under
// the caller's control.
func crossTenantSuppliedKey(req CrossTenantRequest) (string, CrossTenantResponse, bool) {
	if req.IntentKey == "" {
		return "", CrossTenantResponse{}, true
	}
	if req.CallerTenant != req.TargetTenant {
		return "", CrossTenantResponse{Code: CodeInternal,
			Error: "intent_key is allowed only when the caller tenant equals the target tenant"}, false
	}
	scheme, err := ParseIntentKey(req.IntentKey)
	if err != nil {
		return "", CrossTenantResponse{ReasonCode: ReasonInvalidKey, Message: err.Error()}, false
	}
	// A replay or a restart carries actions a forward cannot send. The
	// home would run a full build under that key, so the responder refuses
	// the key. The caller's pinned item never forwards.
	if scheme == IntentSchemeReplay || scheme == IntentSchemeRestart {
		return "", CrossTenantResponse{ReasonCode: ReasonInvalidKey,
			Message: "a replay or a restart key cannot forward"}, false
	}
	return req.IntentKey, CrossTenantResponse{}, true
}

// crossTenantTargetPlacement is the subset of a target tenant's
// tenant_placements row the trigger_run publisher needs to route the
// action.
type crossTenantTargetPlacement struct {
	cluster   string
	namespace string
	cell      string
}

// resolveCrossTenantTargetPlacement answers target's tenant_placements
// row, preferring callerCluster's own row when one exists there, and
// the lone fleet-wide row otherwise. GrantEvaluator.Check has already
// vetoed the ambiguous case, where two or more rows exist and neither
// is the caller's own, before this function ever runs, so exactly one
// candidate is always resolvable here. This mirrors
// GrantEvaluator.resolveTargetPolicy's own resolution, duplicated
// because that method is unexported in a file this batch does not
// touch.
//
// The namespace and the cell name the member that holds targetJobPath's
// home slot, so a trigger for a job homed on slot 1 reaches slot 1's
// holder. An empty targetJobPath resolves slot 0, which is what a lock
// call carries: a fleet lock belongs to the tenant and not to one job.
func resolveCrossTenantTargetPlacement(ctx context.Context, pool *pgxpool.Pool, callerCluster, target,
	targetJobPath string) (crossTenantTargetPlacement, error) {
	rows, err := pool.Query(ctx, `
		SELECT cluster, namespace, cell, cell_instance, rehydrated_instance, pending_jobs,
		       members, job_homes
		FROM varroa.tenant_placements WHERE tenant = $1
	`, target)
	if err != nil {
		return crossTenantTargetPlacement{}, fmt.Errorf("select tenant placements for %s: %w", target, err)
	}
	defer rows.Close()

	var (
		all     []crossTenantTargetPlacement
		matched crossTenantTargetPlacement
		found   bool
	)
	for rows.Next() {
		p, err := scanCrossTenantTargetPlacement(rows, targetJobPath)
		if err != nil {
			return crossTenantTargetPlacement{}, fmt.Errorf("scan tenant placement for %s: %w", target, err)
		}
		all = append(all, p)
		if p.cluster == callerCluster {
			matched, found = p, true
		}
	}
	if err := rows.Err(); err != nil {
		return crossTenantTargetPlacement{}, fmt.Errorf("select tenant placements for %s: %w", target, err)
	}

	if found {
		return matched, nil
	}
	if len(all) == 0 {
		return crossTenantTargetPlacement{}, fmt.Errorf("no tenant placement for %s", target)
	}
	return all[0], nil
}

// scanCrossTenantTargetPlacement reads one placement row and resolves the
// member that holds targetJobPath's home slot.
func scanCrossTenantTargetPlacement(row pgx.Row, targetJobPath string) (crossTenantTargetPlacement, error) {
	var (
		cluster     string
		namespace   string
		cell        string
		instance    string
		rehydrated  string
		pendingRaw  json.RawMessage
		membersRaw  json.RawMessage
		jobHomesRaw json.RawMessage
	)
	if err := row.Scan(&cluster, &namespace, &cell, &instance, &rehydrated, &pendingRaw,
		&membersRaw, &jobHomesRaw); err != nil {
		return crossTenantTargetPlacement{}, err
	}
	var pending []string
	if len(pendingRaw) > 0 {
		if err := json.Unmarshal(pendingRaw, &pending); err != nil {
			return crossTenantTargetPlacement{}, fmt.Errorf("decode pending jobs: %w", err)
		}
	}
	decoded, err := decodePlacementMembers(membersRaw, jobHomesRaw, placementScalars{
		cell: cell, namespace: namespace, cellInstance: instance,
		rehydratedInstance: rehydrated, pendingJobs: pending,
	})
	if err != nil {
		return crossTenantTargetPlacement{}, err
	}
	home := memberForJob(decoded, targetJobPath)
	return crossTenantTargetPlacement{cluster: cluster, namespace: home.Namespace, cell: home.Cell}, nil
}
