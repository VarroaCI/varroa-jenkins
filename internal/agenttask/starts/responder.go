package starts

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/approval"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/strict"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

const (
	// pipelineQueue lets one replica of the runner answer each request of the recorder.
	pipelineQueue = "agentrunner"
	// pipelineAsks limits the starts and the cancels that one replica answers at a time.
	pipelineAsks = 16
	// startTimeout and cancelTimeout end a request that waits for a lock or a database.
	// The recorder asks again.
	startTimeout  = time.Minute
	cancelTimeout = 20 * time.Second
	// cancelReads bounds the reads of a run whose state changes during a cancel.
	cancelReads = 3
	// cancelReason is the reason of a denied approval when the request holds none.
	cancelReason = "the build cancelled the run"
)

// Runs is the part of the session store that a cancel uses.
type Runs interface {
	approval.Resolver
	GetSession(ctx context.Context, id uuid.UUID) (agent.Session, error)
	GetApproval(ctx context.Context, id uuid.UUID) (agent.Approval, error)
	ListApprovals(ctx context.Context, q store.ApprovalQuery) (store.ApprovalPage, error)
	CancelTaskRun(ctx context.Context, id uuid.UUID, by string, at time.Time) (store.TaskOutcome, error)
}

// PipelineResponder answers the two requests of the recorder for a build. A request with
// no reply can come again with the same key.
type PipelineResponder struct {
	Creator   *Creator
	FollowUps FollowUps
	Runs      Runs
	Now       func() time.Time
	Logger    *slog.Logger
}

// Subscribe serves the two subjects until ctx ends. It returns after the two subscriptions.
// After an error, it holds no subscription.
func (p *PipelineResponder) Subscribe(ctx context.Context, conn *bus.Conn) error {
	var subs []*bus.Responder
	stop := func() {
		for _, sub := range subs {
			_ = sub.Unsubscribe()
		}
	}
	for subject, handle := range map[string]func(context.Context, []byte) []byte{
		bus.AgentTasksPipelineStartSubject:  p.handleStart,
		bus.AgentTasksPipelineCancelSubject: p.handleCancel,
	} {
		sub, err := conn.ServeRequestsConcurrently(subject, pipelineQueue, pipelineAsks, func(data []byte) []byte {
			return handle(ctx, data)
		})
		if err != nil {
			stop()
			return fmt.Errorf("subscribe to %s: %w", subject, err)
		}
		subs = append(subs, sub)
		p.Logger.Info("agent task pipeline requests", "subject", subject, "queue", pipelineQueue)
	}
	context.AfterFunc(ctx, stop)
	return nil
}

func (p *PipelineResponder) handleStart(ctx context.Context, data []byte) []byte {
	ask, err := pipeapi.DecodeStartAsk(data)
	if err != nil {
		p.refuseAsk("start", err, "tenant", ask.Tenant, "task", ask.Task)
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	reply, ok := p.Start(ctx, ask)
	if !ok {
		return nil
	}
	return encodeReply(reply)
}

func (p *PipelineResponder) handleCancel(ctx context.Context, data []byte) []byte {
	ask, err := pipeapi.DecodeCancelAsk(data)
	if err != nil {
		p.refuseAsk("cancel", err, "session", ask.SessionID)
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, cancelTimeout)
	defer cancel()
	return encodeReply(p.Cancel(ctx, ask))
}

// refuseAsk writes one line for an ask that this version cannot read. A newer replica can
// answer the same ask. The line names the part and holds no value of it.
func (p *PipelineResponder) refuseAsk(kind string, err error, names ...any) {
	part := "a required value"
	var unknown *strict.UnknownPartError
	if errors.As(err, &unknown) {
		part = unknown.Part
	}
	p.Logger.Warn("agent task pipeline request is not known", append(names, "request", kind, "part", part)...)
}

func encodeReply(v any) []byte {
	out, err := json.Marshal(v)
	if err != nil {
		// A reply holds only strings and one time.
		return nil
	}
	return out
}

// Start answers one start. It answers false when it cannot decide now.
func (p *PipelineResponder) Start(ctx context.Context, ask pipeapi.StartAsk) (pipeapi.StartReply, bool) {
	log := p.Logger.With("run", ask.Caller.RunID, "step", ask.Caller.StepID)
	got, err := p.Creator.StartPipeline(ctx, ask, p.FollowUps)
	if errors.Is(err, ErrNotSynced) {
		return pipeapi.StartReply{}, false
	}
	if err != nil {
		log.Warn("agent task start of a build", "error", err.Error())
		return pipeapi.StartReply{}, false
	}
	if got.Outcome == Refused {
		log.Info("agent task start of a build is refused", "reason", got.Reason)
		return pipeapi.StartReply{Outcome: pipeapi.OutcomeRefused, Reason: got.Reason}, true
	}
	snap, err := snapshot.Read(got.Session)
	if err != nil {
		log.Warn("agent task start of a build: read the snapshot", "error", err.Error())
		return pipeapi.StartReply{}, false
	}
	return pipeapi.StartReply{
		Outcome: string(got.Outcome), SessionID: got.Session.ID.String(), Namespace: snap.Task.Namespace, TaskUID: snap.Task.UID,
		StartedAt: got.Session.StartedAt, SkipReason: string(got.Session.SkipReason),
	}, true
}

// Cancel ends the run by its present state. It reads the run again when the state changed
// between the read and the write.
func (p *PipelineResponder) Cancel(ctx context.Context, ask pipeapi.CancelAsk) pipeapi.CancelReply {
	id, err := uuid.Parse(ask.SessionID)
	if err != nil {
		return pipeapi.CancelReply{Answer: pipeapi.AnswerEnded}
	}
	for range cancelReads {
		reply, err := p.cancelOnce(ctx, id, ask)
		if err != nil {
			p.Logger.Warn("agent task cancel of a build", "session", id, "error", err.Error())
			break
		}
		if reply.Answer != "" {
			return reply
		}
	}
	return pipeapi.CancelReply{Answer: pipeapi.AnswerRetry}
}

// cancelOnce answers an empty reply when the state changed.
func (p *PipelineResponder) cancelOnce(ctx context.Context, id uuid.UUID, ask pipeapi.CancelAsk) (pipeapi.CancelReply, error) {
	reply := func(answer string) (pipeapi.CancelReply, error) { return pipeapi.CancelReply{Answer: answer}, nil }
	sess, err := p.Runs.GetSession(ctx, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && sess.Kind != agent.KindAgentTask {
		return reply(pipeapi.AnswerEnded)
	}
	if err != nil {
		return pipeapi.CancelReply{}, err
	}
	// A build ends only a run that it started. The answer for each other run is the answer for
	// a run that does not exist.
	snap, err := snapshot.Read(sess)
	if err != nil {
		return pipeapi.CancelReply{}, err
	}
	if snap.Caller == nil || pipeapi.Actor(snap.Caller.Tenant, snap.Caller.RunID) != ask.Canceller {
		return reply(pipeapi.AnswerEnded)
	}
	switch sess.State {
	case agent.StateRunning:
		outcome, err := p.Runs.CancelTaskRun(ctx, id, ask.Canceller, p.Now())
		switch {
		case err != nil:
			return pipeapi.CancelReply{}, err
		case outcome == store.TaskCancelled:
			return reply(pipeapi.AnswerCancelled)
		case outcome == store.TaskCancelDeferred:
			return reply(pipeapi.AnswerDeferred)
		}
		return reply("")
	case agent.StateWaitingApproval:
		page, err := p.Runs.ListApprovals(ctx, store.ApprovalQuery{SessionID: id, State: agent.ApprovalPending, Limit: 1})
		if err != nil || len(page.Items) == 0 {
			return pipeapi.CancelReply{}, err
		}
		_, conflict, err := approval.Deny(ctx, p.Runs, sess, page.Items[0].ID, ask.Canceller, cmp.Or(ask.Reason, cancelReason))
		switch {
		case errors.Is(err, store.ErrExpired):
			// The sweep ends the run.
			return reply("")
		case err != nil:
			return pipeapi.CancelReply{}, err
		case !conflict:
			return reply(pipeapi.AnswerCancelled)
		}
		now, err := p.Runs.GetApproval(ctx, page.Items[0].ID)
		if err != nil {
			return pipeapi.CancelReply{}, err
		}
		if now.State == agent.ApprovalPending {
			return reply(pipeapi.AnswerClaimed)
		}
		return reply("")
	}
	return pipeapi.CancelReply{Answer: pipeapi.AnswerEnded, State: string(sess.State)}, nil
}
