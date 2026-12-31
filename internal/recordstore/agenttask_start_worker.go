package recordstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

const (
	// taskAskTimeout bounds the wait for one answer. The agent runner can read the
	// forge before it answers.
	taskAskTimeout = 25 * time.Second
	// taskAskLease is longer than taskAskTimeout, so one row has at most one ask in
	// flight.
	taskAskLease = 40 * time.Second
)

// TaskStartWorker asks varroa-agent for the task run of each reservation until
// the deadline of the reservation. Each replica of the recorder runs one.
type TaskStartWorker struct {
	TaskWorkerDeps
	taskSlots
	request    taskRequester
	askTimeout time.Duration
}

// NewTaskStartWorker returns a worker that sends nothing before Run.
func NewTaskStartWorker(deps TaskWorkerDeps) *TaskStartWorker {
	w := &TaskStartWorker{
		TaskWorkerDeps: deps, taskSlots: newTaskSlots(),
		request: deps.requester(), askTimeout: taskAskTimeout,
	}
	w.next = w.nextAsk
	return w
}

// Run sends the due asks until ctx ends.
func (w *TaskStartWorker) Run(ctx context.Context) { w.run(ctx) }

// taskAsk is one reservation with the lease of this worker.
type taskAsk struct {
	key   taskRowKey
	owner taskRowOwner
	// token proves that a refusal answers the newest ask of the row.
	token uuid.UUID

	taskTenant    string
	taskTenantUID string
	taskName      string
	request       taskRequest
	evidence      taskEvidence
	deadline      time.Time
}

// nextAsk takes the lease of one reservation.
func (w *TaskStartWorker) nextAsk(ctx context.Context) taskJob {
	ctx, cancel := context.WithTimeout(ctx, taskStoreTimeout)
	defer cancel()
	ask, err := w.lease(ctx)
	if err != nil {
		if ctx.Err() == nil {
			w.logger().Warn("agent task start: take a reservation failed", "error", err)
		}
		return nil
	}
	if ask == nil {
		return nil
	}
	return func(ctx context.Context) { w.ask(ctx, *ask) }
}

// lease takes one pending row before its deadline. It answers nil when no row is
// due. A row that never had an ask comes first, so rows with no answer cannot
// hold back a new one.
func (w *TaskStartWorker) lease(ctx context.Context) (*taskAsk, error) {
	ask := taskAsk{token: uuid.New()}
	var request, evidence []byte
	err := w.Pool.QueryRow(ctx, `
		WITH due AS (
			SELECT run_id, step_id, attempt FROM varroa.run_agent_tasks
			 WHERE admission = '`+taskAdmissionPending+`' AND session_id IS NULL AND cluster = $1
			   AND ask_deadline > clock_timestamp()
			   AND (ask_leased_until IS NULL OR ask_leased_until <= clock_timestamp())
			 ORDER BY ask_leased_until NULLS FIRST, ask_deadline
			 LIMIT 1
			   FOR UPDATE SKIP LOCKED)
		UPDATE varroa.run_agent_tasks t
		   SET ask_token = $2, ask_leased_until = clock_timestamp() + $3::bigint * interval '1 millisecond'
		  FROM due
		 WHERE t.run_id = due.run_id AND t.step_id = due.step_id AND t.attempt = due.attempt
		RETURNING t.run_id, t.step_id, t.attempt, t.cluster, t.tenant, t.job_path,
		          t.task_tenant, t.task_tenant_uid, t.task_name, t.request, t.evidence, t.ask_deadline
	`, w.Cluster, ask.token, taskAskLease.Milliseconds()).Scan(
		&ask.key.runID, &ask.key.stepID, &ask.key.attempt, &ask.owner.cluster, &ask.owner.tenant, &ask.owner.jobPath,
		&ask.taskTenant, &ask.taskTenantUID, &ask.taskName, &request, &evidence, &ask.deadline)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("take the lease of a reservation: %w", err)
	}
	ask.owner.runID = ask.key.runID
	// The error of a decoder can hold a part of the value, so it stays out.
	if json.Unmarshal(request, &ask.request) != nil || json.Unmarshal(evidence, &ask.evidence) != nil {
		return nil, fmt.Errorf("decode the reservation of run %s", ask.key.runID)
	}
	return &ask, nil
}

// startAsk builds the ask from the stored row alone, so each ask of one
// reservation holds the same values.
func (a taskAsk) startAsk() pipeapi.StartAsk {
	out := pipeapi.StartAsk{
		Trigger: pipeapi.TriggerPipeline, Cause: pipeapi.CausePipeline,
		Tenant: a.taskTenant, TenantUID: types.UID(a.taskTenantUID), Task: a.taskName,
		Caller: pipeapi.Caller{
			Cluster: a.owner.cluster, Tenant: a.owner.tenant, JobPath: a.owner.jobPath,
			RunID: a.key.runID.String(), StepID: a.key.stepID, Attempt: a.key.attempt,
			Wait: pipeapi.WaitStarted,
		},
		BuildClass: a.evidence.Class, SourceBranch: a.evidence.Branch,
		Deadline: a.deadline.UTC(),
	}
	if a.request.Wait {
		out.Caller.Wait = pipeapi.WaitWaited
	}
	if len(a.request.Inputs) > 0 {
		out.Inputs = make(map[string]any, len(a.request.Inputs))
		for name, value := range a.request.Inputs {
			out.Inputs[name] = value
		}
	}
	if trusted := a.evidence.Trusted; trusted != nil {
		out.Trusted = &pipeapi.Revision{Repository: trusted.Repository, Ref: trusted.Ref, Commit: trusted.Commit}
	}
	return out
}

// ask sends one ask and applies its answer. With no usable answer, the row does
// not change, and the next lease asks again with the same key.
func (w *TaskStartWorker) ask(ctx context.Context, a taskAsk) {
	log := w.logger().With("runID", a.key.runID, "step", a.key.stepID, "attempt", a.key.attempt)
	data, err := json.Marshal(a.startAsk())
	if err != nil {
		log.Error("agent task start: encode the ask failed")
		return
	}
	raw, err := w.request(ctx, bus.AgentTasksPipelineStartSubject, data, w.askTimeout)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("agent task start: the agent runner gave no answer", "error", err)
		}
		return
	}
	var reply pipeapi.StartReply
	if json.Unmarshal(raw, &reply) != nil {
		log.Warn("agent task start: the answer is not readable")
		return
	}
	storeCtx, cancel := context.WithTimeout(ctx, taskStoreTimeout)
	defer cancel()
	changed, err := w.apply(storeCtx, a, reply)
	if err != nil {
		log.Warn("agent task start: store the answer failed", "error", err)
		return
	}
	if changed {
		notifyTaskRow(w.Runs, a.owner)
	}
}

// apply stores one answer. changed is false when the row already had its outcome.
func (w *TaskStartWorker) apply(ctx context.Context, a taskAsk, reply pipeapi.StartReply) (changed bool, err error) {
	switch reply.Outcome {
	case pipeapi.OutcomeCreated, pipeapi.OutcomeSkipped, pipeapi.OutcomeExisting:
		session, err := uuid.Parse(reply.SessionID)
		if err != nil {
			return false, errors.New("the answer names no task run")
		}
		err = inTaskTx(ctx, w.Pool, pgx.TxOptions{}, func(tx pgx.Tx) (bool, error) {
			changed, err = linkTaskSession(ctx, tx, a.key, session)
			return changed, err
		})
		return changed && err == nil, err
	case pipeapi.OutcomeRefused:
		switch reply.Reason {
		case pipeapi.ReasonTaskNotAvailable, pipeapi.ReasonFollowUpNotAllowed, pipeapi.ReasonExpired:
		default:
			return false, errors.New("the answer has an unknown reason")
		}
		return w.refuse(ctx, a, reply.Reason)
	}
	return false, errors.New("the answer has an unknown outcome")
}

// refuse stores a refusal only while the row waits for this ask. So an old
// refusal never wins against a later ask or against a session.
func (w *TaskStartWorker) refuse(ctx context.Context, a taskAsk, reason string) (bool, error) {
	tag, err := w.Pool.Exec(ctx, `
		UPDATE varroa.run_agent_tasks
		   SET admission = '`+taskAdmissionRefused+`', admission_reason = $4, updated_at = clock_timestamp()
		 WHERE run_id = $1 AND step_id = $2 AND attempt = $3
		   AND admission = '`+taskAdmissionPending+`' AND session_id IS NULL AND ask_token = $5
	`, a.key.runID, a.key.stepID, a.key.attempt, reason, a.token)
	if err != nil {
		return false, fmt.Errorf("store the refusal of a task run: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}
