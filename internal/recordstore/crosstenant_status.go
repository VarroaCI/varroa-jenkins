package recordstore

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// handleCrossTenantStatus implements the status kind. The request names
// exactly one of run_id or intent_key. It resolves the identifier to a
// run_intents row, reads that row's tenant and job path, then runs the
// request-path grant against them: the grant needs the job path to
// evaluate the export glob. A run that failed to trigger holds no
// run_intents row, so the identifier then resolves to its TRIGGER_FAILED
// runs row, and the same grant runs against that row's tenant and job
// path.
//
// Each tenant of each cluster can hold the same key, and a cell names the key
// of each claim. A read by intent key therefore reads the run of the tenant
// and cluster that the origin row of the key names. The run of another owner
// changes no answer. The read tests no job path. Jenkins finds a job by more
// than one spelling of its path, and the claim stores the path of the job
// itself. A key with no origin row answers the run of its only owner, and
// INVALID_KEY when it has two owners.
//
// A run that the run fence of its own tenant refuses (crossTenantRunFenced)
// answers as a missing one: pending for an intent key, NOT_FOUND for a run
// identifier.
//
// A key with no run answers NOT_READY in place of pending when the home of
// the target job moved away from the controller of the trigger
// (upstreamTriggerLost). The caller then sends its build call again, because
// the recorder stores no parameters of that call.
func handleCrossTenantStatus(ctx context.Context, deps CrossTenantDeps, req CrossTenantRequest) (CrossTenantResponse, error) {
	if (req.RunID == "") == (req.IntentKey == "") {
		return CrossTenantResponse{Code: CodeInternal,
			Error: "a status request must name exactly one of run_id or intent_key"}, nil
	}

	var (
		runID string
		rec   crossTenantRunRecord
		found bool
		err   error
	)
	if req.IntentKey != "" {
		var owner intentKeyOwner
		var ownerFound, ambiguous bool
		owner, ownerFound, ambiguous, err = resolveStatusKeyOwner(ctx, deps.Pool, req.IntentKey)
		if ambiguous {
			return crossTenantKeyRefusal(req.IntentKey), nil
		}
		if err == nil && ownerFound {
			runID, rec, found, err = readCrossTenantRunOfKey(ctx, deps.Pool, owner, req.IntentKey)
		}
	} else {
		runID = req.RunID
		rec, found, err = readCrossTenantRunRecord(ctx, deps.Pool, runID)
	}
	if err != nil {
		return CrossTenantResponse{}, err
	}
	if !found && req.IntentKey != "" {
		lost, err := upstreamTriggerLost(ctx, deps.Pool, req.IntentKey)
		if err != nil {
			return CrossTenantResponse{}, err
		}
		if lost {
			return CrossTenantResponse{ReasonCode: ReasonNotReady,
				Message: "the target job left the cell of its trigger before a build started"}, nil
		}
	}
	if found {
		fenced, err := crossTenantRunFenced(ctx, deps.Pool, rec)
		if err != nil {
			return CrossTenantResponse{}, err
		}
		found = !fenced
	}
	if !found {
		if req.IntentKey != "" {
			return CrossTenantResponse{State: CrossTenantStatePending}, nil
		}
		return CrossTenantResponse{Code: CodeNotFound, Error: fmt.Sprintf("unknown run_id %q", runID)}, nil
	}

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
		TargetTenant:    rec.tenant,
		ResourceKind:    GrantResourceJob,
		Resource:        rec.jobPath,
		IntentKeyScheme: IntentSchemeUpstream,
	})
	if err != nil {
		return CrossTenantResponse{}, err
	}
	if !grant.Allow {
		return CrossTenantResponse{ReasonCode: grant.ReasonCode, Message: grant.Message}, nil
	}

	return crossTenantRunAnswer(runID, rec), nil
}

// crossTenantRunAnswer is the reply that reports one stored run.
func crossTenantRunAnswer(runID string, rec crossTenantRunRecord) CrossTenantResponse {
	return CrossTenantResponse{
		RunID:             runID,
		State:             crossTenantRunState(rec),
		Result:            rec.result,
		BuildNumber:       rec.buildNumber,
		JobPath:           rec.jobPath,
		URL:               crossTenantRunURL(rec.tenant, rec.jobPath, runID),
		TriggerReasonCode: rec.triggerReasonCode,
		TriggerError:      rec.triggerError,
	}
}

// resolveStatusKeyOwner answers the owner whose run a status read by
// intentKey reports. The origin row of the key names it. A caller run that
// the recorder could not prove has no origin row, and the only owner of the
// key then answers. ambiguous reports two owners and no origin row.
func resolveStatusKeyOwner(ctx context.Context, pool *pgxpool.Pool, intentKey string) (owner intentKeyOwner, found, ambiguous bool, err error) {
	origin, found, err := readUpstreamOrigin(ctx, pool, intentKey)
	if err != nil || found {
		return origin.intentKeyOwner, found, false, err
	}
	owners, err := readIntentKeyOwners(ctx, pool, intentKey)
	if err != nil || len(owners) == 0 {
		return intentKeyOwner{}, false, false, err
	}
	return owners[0], true, len(owners) > 1, nil
}

// handleCrossTenantLastSuccessful implements the last_successful kind.
// It names a target tenant and a job path directly, with no run
// identifier. req.JobPath arrives folder relative to targetTenant, the
// documented wire form; this handler qualifies it once, before the
// grant check and before the run lookup, to match the qualified form
// runs.job_path stores. The run lookup reads no run that the run fence of
// the target tenant refuses, so an earlier tenant object of the same name
// never answers.
func handleCrossTenantLastSuccessful(ctx context.Context, deps CrossTenantDeps, req CrossTenantRequest) (CrossTenantResponse, error) {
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

	target, err := resolveCrossTenantTargetPlacement(ctx, deps.Pool, req.Cluster, req.TargetTenant, qualifiedJobPath)
	if err != nil {
		return CrossTenantResponse{}, err
	}

	fence, err := crossTenantRunFence(ctx, deps.Pool, req.TargetTenant)
	if err != nil {
		return CrossTenantResponse{}, err
	}
	run, found, err := readCrossTenantLastSuccessfulRun(ctx, deps.Pool, target.cluster, req.TargetTenant, qualifiedJobPath, fence)
	if err != nil {
		return CrossTenantResponse{}, err
	}
	if !found {
		return CrossTenantResponse{}, nil
	}

	return CrossTenantResponse{
		RunID:       run.runID,
		BuildNumber: run.buildNumber,
		Result:      run.result,
		StartedAt:   run.startedAt,
		EndedAt:     run.endedAt,
		URL:         crossTenantRunURL(req.TargetTenant, qualifiedJobPath, run.runID),
	}, nil
}
