package recordstore

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// taskRowLimit is the most link rows of one run. A marker row and each
	// attempt count.
	taskRowLimit = 200
	// taskAskWindow is the time that a reservation has to become a task run.
	taskAskWindow = 2 * time.Minute
)

// taskStart answers a task_start. A key with no link row is a new start, and it
// passes each check before it reserves its row. The commit is the admission
// point. A key with a row is a repeat, and it gets the answer of that row at any
// later time.
//
// It sends no request. Another worker asks for the task run after the commit.
func taskStart(ctx context.Context, pool *pgxpool.Pool, deps AgentTaskDeps, req CrossTenantRequest) (CrossTenantResponse, error) {
	if refusal := taskRequestRefusal(deps, req); refusal != nil {
		return *refusal, nil
	}
	var (
		resp   CrossTenantResponse
		intent *intentRow
	)
	reserved := false
	err := inTaskTx(ctx, pool, pgx.TxOptions{}, func(tx pgx.Tx) (bool, error) {
		facts, refusal, err := taskCaller(ctx, tx, req)
		if err != nil {
			return false, err
		}
		if refusal != nil {
			resp = *refusal
			return false, nil
		}
		intent = facts.intent
		if facts.row != nil {
			resp, err = repeatedTaskStart(ctx, tx, deps, req, facts.row)
			return false, err
		}
		if refusal, err = reserveTaskRow(ctx, tx, req, facts); err != nil {
			return false, err
		}
		if refusal != nil {
			resp = *refusal
			return false, nil
		}
		resp.Task = &TaskAnswer{Admission: taskAdmissionPending, Task: req.Task, Tenant: req.CallerTenant}
		reserved = true
		return true, nil
	})
	if err != nil {
		return CrossTenantResponse{}, err
	}
	if reserved {
		notifyTaskRow(deps.Runs, taskOwnerOf(intent))
		if deps.OnReservation != nil {
			deps.OnReservation()
		}
	}
	return resp, nil
}

// repeatedTaskStart answers a start whose key has a row. It compares the request
// alone and never the evidence. A marker row holds no request, so its answer
// needs no comparison.
func repeatedTaskStart(ctx context.Context, tx pgx.Tx, deps AgentTaskDeps, req CrossTenantRequest, row *taskLinkRow) (CrossTenantResponse, error) {
	if row.request != nil {
		want, refusal := newTaskRequest(req)
		if refusal != nil {
			return *refusal, nil
		}
		if !row.request.equal(want) {
			return *taskRefusal(ReasonConflict, "this step started a task run with another request"), nil
		}
	}
	answer, err := taskAnswer(ctx, tx, deps, row)
	if err != nil {
		return CrossTenantResponse{}, err
	}
	return CrossTenantResponse{Task: answer}, nil
}

// reserveTaskRow runs the checks of a new start and inserts its row. The lock of
// the intent orders the starts of one run, so the count of rows is exact.
func reserveTaskRow(ctx context.Context, tx pgx.Tx, req CrossTenantRequest, facts callerFacts) (*CrossTenantResponse, error) {
	in := facts.intent
	if !facts.placed {
		return taskRefusal(ReasonNotReady, "no placement row for tenant %s", in.tenant), nil
	}
	placement := decideCurrentPlacement(facts.placement.members, facts.placement.generation, PlacementInput{
		Cluster: req.Cluster, Namespace: req.Namespace, Cell: req.Cell, Tenant: in.tenant,
		PlacementGeneration: req.PlacementGeneration,
	})
	if !placement.Allow {
		return taskRefusal(placement.ReasonCode, "%s", placement.Message), nil
	}
	prov, refusal, err := taskStartClass(ctx, tx, in)
	if err != nil || refusal != nil {
		return refusal, err
	}
	if !runHoldsCheckpoint(facts, req) {
		return taskRefusal(ReasonNotReady, "the stored state of run %s does not hold this step yet", in.runID), nil
	}
	below, err := belowTaskRowLimit(ctx, tx, in)
	if err != nil {
		return nil, err
	}
	if !below {
		return taskRefusal(ReasonCapped, "run %s has %d task steps, which is the limit", in.runID, taskRowLimit), nil
	}
	request, refusal, err := taskRequestJSON(req)
	if err != nil || refusal != nil {
		return refusal, err
	}
	evidence, err := taskEvidenceJSON(prov, facts.run.branch)
	if err != nil {
		return nil, err
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO varroa.run_agent_tasks (
			run_id, run_created_at, step_id, attempt, cluster, tenant, job_path, stage_id,
			request, evidence, task_tenant, task_name, task_tenant_uid,
			admission, ask_deadline, start_mode, waited, created_at, updated_at)
		SELECT $1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10::jsonb, $6, $11, $12,
		       '`+taskAdmissionPending+`', at + $13::bigint * interval '1 millisecond', $14, $14 = '`+taskStartModeWaited+`', at, at
		  FROM (SELECT clock_timestamp() AS at) AS clock
	`, in.runID, in.createdAt, req.StepID, req.Attempt, in.cluster, in.tenant, in.jobPath, req.StageID,
		string(request), string(evidence), req.Task, in.incarnation, taskAskWindow.Milliseconds(), taskStartMode(req)); err != nil {
		return nil, fmt.Errorf("reserve the row of a task run: %w", err)
	}
	return nil, nil
}

// belowTaskRowLimit reports whether the run of intent can get one more row. The
// caller holds the intent lock.
func belowTaskRowLimit(ctx context.Context, tx pgx.Tx, intent *intentRow) (bool, error) {
	var rows int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM varroa.run_agent_tasks WHERE run_id = $1`, intent.runID).Scan(&rows); err != nil {
		return false, fmt.Errorf("count the link rows of a run: %w", err)
	}
	return rows < taskRowLimit, nil
}

// taskStartMode gives the start mode of a new row. An absent wait is true.
func taskStartMode(req CrossTenantRequest) string {
	if req.Wait != nil && !*req.Wait {
		return taskStartModeStarted
	}
	return taskStartModeWaited
}

// newTaskRequest gives the request of req.
func newTaskRequest(req CrossTenantRequest) (taskRequest, *CrossTenantResponse) {
	inputs, refusal := taskInputs(req.Inputs)
	if refusal != nil {
		return taskRequest{}, refusal
	}
	return taskRequest{Task: req.Task, Inputs: inputs, Wait: taskStartMode(req) == taskStartModeWaited}, nil
}

func (r taskRequest) equal(o taskRequest) bool {
	return r.Task == o.Task && r.Wait == o.Wait && maps.Equal(r.Inputs, o.Inputs)
}

// taskRequestJSON is the value of the column request.
func taskRequestJSON(req CrossTenantRequest) ([]byte, *CrossTenantResponse, error) {
	request, refusal := newTaskRequest(req)
	if refusal != nil {
		return nil, refusal, nil
	}
	out, err := json.Marshal(request)
	if err != nil {
		return nil, nil, fmt.Errorf("encode the request of a task run: %w", err)
	}
	return out, nil, nil
}

// taskEvidence is what the recorder knew about the build at the admission. The
// column evidence keeps it, and it never changes.
type taskEvidence struct {
	Class   string               `json:"class"`
	Branch  string               `json:"branch,omitempty"`
	Trusted *taskTrustedRevision `json:"trusted_revision,omitempty"`
}

// taskTrustedRevision is the revision that the job itself names.
type taskTrustedRevision struct {
	Repository string `json:"repository"`
	Ref        string `json:"ref"`
	Commit     string `json:"commit"`
}

// taskEvidenceJSON is the value of the column evidence.
func taskEvidenceJSON(prov Provenance, branch string) ([]byte, error) {
	evidence := taskEvidence{Class: prov.Class, Branch: branch}
	if prov.Trusted != nil {
		trusted := taskTrustedRevision(*prov.Trusted)
		evidence.Trusted = &trusted
	}
	out, err := json.Marshal(evidence)
	if err != nil {
		return nil, fmt.Errorf("encode the evidence of a task run: %w", err)
	}
	return out, nil
}
