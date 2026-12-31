package recordstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

const (
	// taskCancelTimeout bounds the wait for one answer.
	taskCancelTimeout = 5 * time.Second
	// taskCancelFastRetry is the time between two requests of one row in the first
	// taskCancelFastWindow of its cancel, and taskCancelSlowRetry is the time after
	// it. A person can hold an approval for 2 minutes.
	taskCancelFastRetry  = 5 * time.Second
	taskCancelSlowRetry  = 30 * time.Second
	taskCancelFastWindow = time.Minute
	// taskOrphanQueue bounds the sessions that one pass gives to the worker. The
	// next pass finds each other one again.
	taskOrphanQueue = 256
)

// TaskCancelWorker sends the cancel of each task run until the run has ended. It
// also writes the audit event of each run that a build cancelled. Each replica of
// the recorder runs one.
type TaskCancelWorker struct {
	TaskWorkerDeps
	taskSlots
	request       taskRequester
	cancelTimeout time.Duration
	orphans       chan taskOrphan
	// orphanFirst gives the sessions with no row and the due rows turns, so none
	// of the two can hold back the other.
	orphanFirst bool
}

// NewTaskCancelWorker returns a worker that sends nothing before Run.
func NewTaskCancelWorker(deps TaskWorkerDeps) *TaskCancelWorker {
	w := &TaskCancelWorker{
		TaskWorkerDeps: deps, taskSlots: newTaskSlots(),
		request: deps.requester(), cancelTimeout: taskCancelTimeout,
		orphans: make(chan taskOrphan, taskOrphanQueue),
	}
	w.next, w.onNudge = w.nextCancel, w.writeOwedAudits
	return w
}

// Run sends the due cancels until ctx ends.
func (w *TaskCancelWorker) Run(ctx context.Context) { w.run(ctx) }

// cancelOrphan asks for the cancel of a session whose run is gone. No row keeps
// this duty: the round finds the session at each pass until it has ended.
func (w *TaskCancelWorker) cancelOrphan(o taskOrphan) {
	select {
	case w.orphans <- o:
	default:
	}
}

// taskCancelAsk is one cancel to send. tenant and runID name the run that cancels.
type taskCancelAsk struct {
	session uuid.UUID
	reason  string
	tenant  string
	runID   uuid.UUID
}

func (w *TaskCancelWorker) nextCancel(ctx context.Context) taskJob {
	w.orphanFirst = !w.orphanFirst
	if w.orphanFirst {
		if job := w.nextOrphan(); job != nil {
			return job
		}
	}
	storeCtx, cancel := context.WithTimeout(ctx, taskStoreTimeout)
	defer cancel()
	ask, err := w.takeDue(storeCtx)
	switch {
	case err != nil:
		if ctx.Err() == nil {
			w.logger().Warn("agent task cancel: take a request failed", "error", err)
		}
	case ask != nil:
		return func(ctx context.Context) { w.send(ctx, *ask) }
	}
	return w.nextOrphan()
}

func (w *TaskCancelWorker) nextOrphan() taskJob {
	select {
	case o := <-w.orphans:
		return func(ctx context.Context) {
			w.send(ctx, taskCancelAsk{session: o.session, reason: taskCancelLateStart, tenant: o.tenant, runID: o.key.runID})
		}
	default:
		return nil
	}
}

// takeDue takes the oldest due request and sets the time of its next one. The
// commit comes before the request, so two replicas never send for one row at one
// time, and a worker that stops here only delays the row.
func (w *TaskCancelWorker) takeDue(ctx context.Context) (*taskCancelAsk, error) {
	var ask taskCancelAsk
	err := w.Pool.QueryRow(ctx, `
		WITH due AS (
			SELECT run_id, step_id, attempt FROM varroa.run_agent_tasks
			 WHERE cancel_requested_at IS NOT NULL AND ended_at IS NULL AND session_id IS NOT NULL
			   AND cluster = $1 AND next_check_at <= clock_timestamp()
			 ORDER BY next_check_at
			 LIMIT 1
			   FOR UPDATE SKIP LOCKED)
		UPDATE varroa.run_agent_tasks t
		   SET next_check_at = clock_timestamp() + interval '1 millisecond' *
		       CASE WHEN t.cancel_requested_at > clock_timestamp() - $2::bigint * interval '1 millisecond'
		            THEN $3::bigint ELSE $4::bigint END
		  FROM due
		 WHERE t.run_id = due.run_id AND t.step_id = due.step_id AND t.attempt = due.attempt
		RETURNING t.session_id, COALESCE(t.cancel_reason, ''), t.tenant, t.run_id
	`, w.Cluster, taskCancelFastWindow.Milliseconds(), taskCancelFastRetry.Milliseconds(), taskCancelSlowRetry.Milliseconds()).
		Scan(&ask.session, &ask.reason, &ask.tenant, &ask.runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("take a cancel request: %w", err)
	}
	return &ask, nil
}

// send sends one cancel. After an answer that names an end, the row takes its
// state and its canceller from the session, never from this request. Each other
// answer leaves the row for its next time.
func (w *TaskCancelWorker) send(ctx context.Context, ask taskCancelAsk) {
	log := w.logger().With("runID", ask.runID)
	data, err := json.Marshal(pipeapi.CancelAsk{
		SessionID: ask.session.String(), Reason: ask.reason, Canceller: pipeapi.Actor(ask.tenant, ask.runID.String()),
	})
	if err != nil {
		log.Error("agent task cancel: encode the request failed")
		return
	}
	raw, err := w.request(ctx, bus.AgentTasksPipelineCancelSubject, data, w.cancelTimeout)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("agent task cancel: the agent runner gave no answer", "error", err)
		}
		return
	}
	var reply pipeapi.CancelReply
	if json.Unmarshal(raw, &reply) != nil {
		log.Warn("agent task cancel: the answer is not readable")
		return
	}
	switch reply.Answer {
	case pipeapi.AnswerCancelled, pipeapi.AnswerEnded:
	case pipeapi.AnswerDeferred, pipeapi.AnswerClaimed, pipeapi.AnswerRetry:
		return
	default:
		log.Warn("agent task cancel: the answer is unknown")
		return
	}

	storeCtx, cancel := context.WithTimeout(ctx, taskStoreTimeout)
	defer cancel()
	changed, err := followTaskSession(storeCtx, w.Pool, ask.session)
	if err != nil {
		log.Warn("agent task cancel: copy the end of the task run failed", "error", err)
		return
	}
	if len(changed) > 0 {
		notifyTaskRows(w.Runs, changed)
		w.Nudge()
	}
}
