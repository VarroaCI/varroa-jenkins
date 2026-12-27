package store

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// notifyingStore publishes a content-free notice after each successful write
// to a session. A notice names the session, its kind, its state, and the last
// sequence number. The stream handler reads the transcript itself. Publish
// errors are logged and ignored.
type notifyingStore struct {
	Store
	pub    func(subject string, data []byte) error
	logger *slog.Logger
}

// WithNotify wraps inner so that every successful session write publishes a
// content-free notice on the session subject. Publish errors are logged and
// ignored. A nil publish turns the wrapper into a pass-through.
func WithNotify(inner Store, publish func(subject string, data []byte) error, logger *slog.Logger) Store {
	if logger == nil {
		logger = slog.Default()
	}
	return notifyingStore{Store: inner, pub: publish, logger: logger}
}

// notice is the body of one agent session notification.
type notice struct {
	SessionID string `json:"session_id"`
	Kind      string `json:"kind"`
	State     string `json:"state"`
	Seq       int    `json:"seq"`
}

func (n notifyingStore) notify(ctx context.Context, id uuid.UUID, seq int) {
	if n.pub == nil {
		return
	}
	s, err := n.GetSession(ctx, id)
	if err != nil {
		n.logger.Warn("session notify: read session", "error", err.Error())
		return
	}
	if err := PublishNotice(n.pub, s, seq); err != nil {
		n.logger.Warn("session notify: publish", "error", err.Error())
	}
}

// PublishNotice publishes the content-free notice of a session. A writer that
// uses CreateUnderLock calls it after the commit, because WithNotify does not
// wrap that call.
func PublishNotice(publish func(subject string, data []byte) error, s agent.Session, seq int) error {
	body, err := json.Marshal(notice{SessionID: s.ID.String(), Kind: string(s.Kind), State: string(s.State), Seq: seq})
	if err != nil {
		return err
	}
	return publish(bus.AgentSessionSubject(s.Cluster, s.Tenant), body)
}

func lastSeq(evs []agent.Event) int {
	if len(evs) == 0 {
		return 0
	}
	return evs[len(evs)-1].Seq
}

func (n notifyingStore) CreateSession(ctx context.Context, s agent.Session, events []agent.EventInput) (agent.Session, []agent.Event, error) {
	out, evs, err := n.Store.CreateSession(ctx, s, events)
	if err == nil {
		n.notify(ctx, out.ID, lastSeq(evs))
	}
	return out, evs, err
}

func (n notifyingStore) TakeLease(ctx context.Context, id uuid.UUID, owner string, from []agent.SessionState) (agent.Session, error) {
	out, err := n.Store.TakeLease(ctx, id, owner, from)
	if err == nil {
		n.notify(ctx, id, 0)
	}
	return out, err
}

func (n notifyingStore) AppendEvent(ctx context.Context, id uuid.UUID, g Guard, events ...agent.EventInput) ([]agent.Event, error) {
	evs, err := n.Store.AppendEvent(ctx, id, g, events...)
	if err == nil {
		n.notify(ctx, id, lastSeq(evs))
	}
	return evs, err
}

func (n notifyingStore) ClearLease(ctx context.Context, id uuid.UUID, owner string, events []agent.EventInput) ([]agent.Event, error) {
	evs, err := n.Store.ClearLease(ctx, id, owner, events)
	if err == nil {
		n.notify(ctx, id, lastSeq(evs))
	}
	return evs, err
}

func (n notifyingStore) EndSession(ctx context.Context, id uuid.UUID, in EndInput) ([]agent.Event, error) {
	evs, err := n.Store.EndSession(ctx, id, in)
	if err == nil {
		n.notify(ctx, id, lastSeq(evs))
	}
	return evs, err
}

func (n notifyingStore) SetInstructionsSHA(ctx context.Context, id uuid.UUID, owner, sha string, ev agent.EventInput) error {
	err := n.Store.SetInstructionsSHA(ctx, id, owner, sha, ev)
	if err == nil {
		n.notify(ctx, id, 0)
	}
	return err
}

func (n notifyingStore) CreateApprovals(ctx context.Context, sessionID uuid.UUID, owner string, approvals []agent.Approval, events []agent.EventInput) ([]agent.Approval, []agent.Event, error) {
	out, evs, err := n.Store.CreateApprovals(ctx, sessionID, owner, approvals, events)
	if err == nil {
		n.notify(ctx, sessionID, lastSeq(evs))
	}
	return out, evs, err
}

// ExpireDue publishes one notice for each session that it ends.
func (n notifyingStore) ExpireDue(ctx context.Context) ([]SweptSession, error) {
	out, err := n.Store.ExpireDue(ctx)
	n.notifySwept(ctx, out)
	return out, err
}

// SweepLeases publishes one notice for each session that it ends.
func (n notifyingStore) SweepLeases(ctx context.Context, skip []agent.SessionKind) ([]SweptSession, error) {
	out, err := n.Store.SweepLeases(ctx, skip)
	n.notifySwept(ctx, out)
	return out, err
}

// Sweep calls sweepBoth on the wrapper, not on the inner store. The wrapper's
// ExpireDue and SweepLeases then publish the notices.
func (n notifyingStore) Sweep(ctx context.Context, skip []agent.SessionKind) (expired, lost []SweptSession, err error) {
	return sweepBoth(ctx, n, skip)
}

func (n notifyingStore) notifySwept(ctx context.Context, ss []SweptSession) {
	for _, s := range ss {
		n.notify(ctx, s.ID, s.Seq)
	}
}

func (n notifyingStore) ResolveApproval(ctx context.Context, id uuid.UUID, r Resolution) (ResolveResult, error) {
	res, err := n.Store.ResolveApproval(ctx, id, r)
	if err == nil {
		n.notify(ctx, res.Session.ID, 0)
	}
	return res, err
}

func (n notifyingStore) AppendOutput(ctx context.Context, id uuid.UUID, seq int64, stream, text string, limit OutputLimit) (written, cut bool, err error) {
	written, cut, err = n.Store.AppendOutput(ctx, id, seq, stream, text, limit)
	if err == nil && written {
		n.notify(ctx, id, 0)
	}
	return written, cut, err
}

func (n notifyingStore) MarkOnce(ctx context.Context, id uuid.UUID, key string, events ...agent.EventInput) (bool, error) {
	first, err := n.Store.MarkOnce(ctx, id, key, events...)
	if err == nil && first && len(events) > 0 {
		n.notify(ctx, id, 0)
	}
	return first, err
}

func (n notifyingStore) MarkTaskStarted(ctx context.Context, id uuid.UUID, owner, baseCommit string) (marked, ended bool, err error) {
	marked, ended, err = n.Store.MarkTaskStarted(ctx, id, owner, baseCommit)
	if err == nil && marked {
		n.notify(ctx, id, 0)
	}
	return marked, ended, err
}

func (n notifyingStore) CreateTaskApproval(ctx context.Context, id uuid.UUID, a agent.Approval, requested agent.EventInput) (TaskOutcome, error) {
	out, err := n.Store.CreateTaskApproval(ctx, id, a, requested)
	if err == nil && out != TaskNotRunning {
		n.notify(ctx, id, 0)
	}
	return out, err
}

func (n notifyingStore) UpdateConflict(ctx context.Context, id uuid.UUID, at time.Time) (TaskOutcome, error) {
	out, err := n.Store.UpdateConflict(ctx, id, at)
	if err == nil && out == TaskCancelled {
		n.notify(ctx, id, 0)
	}
	return out, err
}

func (n notifyingStore) CancelTaskRun(ctx context.Context, id uuid.UUID, by string, at time.Time) (TaskOutcome, error) {
	out, err := n.Store.CancelTaskRun(ctx, id, by, at)
	if err == nil && out == TaskCancelled {
		n.notify(ctx, id, 0)
	}
	return out, err
}
