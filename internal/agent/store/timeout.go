package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/pgdial"
)

// DefaultCallTimeout bounds each store call. The connect timeout fails first
// on a new connection. This deadline ends a ping, a query, or a lock wait on
// a pooled connection that does not answer. A DSN that sets a longer
// connect_timeout must also use a longer bound, or the deadline ends the dial.
const DefaultCallTimeout = pgdial.DefaultConnectTimeout + 3*time.Second

// errCallDeadline is the cause of the per-call deadline. A deadline that the
// caller set earlier has another cause, so it does not read as unreachable.
var errCallDeadline = errors.New("agent store call deadline")

// WithTimeout returns a Store that bounds each call of inner by d. A call
// that hits the bound answers ErrUnavailable.
func WithTimeout(inner Store, d time.Duration) Store {
	return &timeoutStore{inner: inner, d: d}
}

// timeoutStore implements Store with a per-call deadline. It does not embed
// Store, so each method must name its bound.
type timeoutStore struct {
	inner Store
	d     time.Duration
}

var _ Store = (*timeoutStore)(nil)

// classify maps an inner error to the Store contract. It keeps nil and the
// sentinel errors as they are. The per-call deadline, or an unreachable
// database, becomes ErrUnavailable. A caller's own cancel or deadline passes
// through, because the store may be healthy.
func classify(ctx context.Context, err error) error {
	if err == nil || errors.Is(err, ErrUnavailable) {
		return err
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) || errors.Is(err, ErrExpired) ||
		errors.Is(err, ErrInvalid) || errors.Is(err, ErrSchemaTooOld) {
		return err
	}
	if errors.Is(context.Cause(ctx), errCallDeadline) {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if ctx.Err() != nil {
		return err
	}
	if pgdial.IsUnreachable(err) {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return err
}

// CreateSession bounds the inner call with the per-call deadline.
func (t *timeoutStore) CreateSession(ctx context.Context, s agent.Session, events []agent.EventInput) (agent.Session, []agent.Event, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, v1, err := t.inner.CreateSession(ctx, s, events)
	return v0, v1, classify(ctx, err)
}

// GetSession bounds the inner call with the per-call deadline.
func (t *timeoutStore) GetSession(ctx context.Context, id uuid.UUID) (agent.Session, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.GetSession(ctx, id)
	return v0, classify(ctx, err)
}

// GetApproval bounds the inner call with the per-call deadline.
func (t *timeoutStore) GetApproval(ctx context.Context, id uuid.UUID) (agent.Approval, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.GetApproval(ctx, id)
	return v0, classify(ctx, err)
}

// ListSessions bounds the inner call with the per-call deadline.
func (t *timeoutStore) ListSessions(ctx context.Context, q SessionQuery) (SessionPage, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.ListSessions(ctx, q)
	return v0, classify(ctx, err)
}

// DaySpend bounds the inner call with the per-call deadline.
func (t *timeoutStore) DaySpend(ctx context.Context, principal string) (int64, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.DaySpend(ctx, principal)
	return v0, classify(ctx, err)
}

// CountRunning bounds the inner call with the per-call deadline.
func (t *timeoutStore) CountRunning(ctx context.Context, principal string) (int, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.CountRunning(ctx, principal)
	return v0, classify(ctx, err)
}

// TakeLease bounds the inner call with the per-call deadline.
func (t *timeoutStore) TakeLease(ctx context.Context, id uuid.UUID, owner string, from []agent.SessionState) (agent.Session, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.TakeLease(ctx, id, owner, from)
	return v0, classify(ctx, err)
}

// RenewLease bounds the inner call with the per-call deadline.
func (t *timeoutStore) RenewLease(ctx context.Context, id uuid.UUID, owner string) error {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	err := t.inner.RenewLease(ctx, id, owner)
	return classify(ctx, err)
}

// ClearLease bounds the inner call with the per-call deadline.
func (t *timeoutStore) ClearLease(ctx context.Context, id uuid.UUID, owner string, events []agent.EventInput) ([]agent.Event, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.ClearLease(ctx, id, owner, events)
	return v0, classify(ctx, err)
}

// RecordStep bounds the inner call with the per-call deadline.
func (t *timeoutStore) RecordStep(ctx context.Context, id uuid.UUID, owner string, prompt, completion int64) (agent.Session, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.RecordStep(ctx, id, owner, prompt, completion)
	return v0, classify(ctx, err)
}

// EndSession bounds the inner call with the per-call deadline.
func (t *timeoutStore) EndSession(ctx context.Context, id uuid.UUID, in EndInput) ([]agent.Event, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.EndSession(ctx, id, in)
	return v0, classify(ctx, err)
}

// AppendEvent bounds the inner call with the per-call deadline.
func (t *timeoutStore) AppendEvent(ctx context.Context, id uuid.UUID, g Guard, events ...agent.EventInput) ([]agent.Event, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.AppendEvent(ctx, id, g, events...)
	return v0, classify(ctx, err)
}

// Events bounds the inner call with the per-call deadline.
func (t *timeoutStore) Events(ctx context.Context, id uuid.UUID, after, limit int) ([]agent.Event, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.Events(ctx, id, after, limit)
	return v0, classify(ctx, err)
}

// ErrorCodes bounds the inner call with the per-call deadline.
func (t *timeoutStore) ErrorCodes(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]agent.ErrorCode, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.ErrorCodes(ctx, ids)
	return v0, classify(ctx, err)
}

// DeniedBy bounds the inner call with the per-call deadline.
func (t *timeoutStore) DeniedBy(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.DeniedBy(ctx, ids)
	return v0, classify(ctx, err)
}

// CreateApprovals bounds the inner call with the per-call deadline.
func (t *timeoutStore) CreateApprovals(ctx context.Context, sessionID uuid.UUID, owner string, approvals []agent.Approval, events []agent.EventInput) ([]agent.Approval, []agent.Event, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, v1, err := t.inner.CreateApprovals(ctx, sessionID, owner, approvals, events)
	return v0, v1, classify(ctx, err)
}

// ResolveApproval bounds the inner call with the per-call deadline.
func (t *timeoutStore) ResolveApproval(ctx context.Context, id uuid.UUID, r Resolution) (ResolveResult, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.ResolveApproval(ctx, id, r)
	return v0, classify(ctx, err)
}

// ListApprovals bounds the inner call with the per-call deadline.
func (t *timeoutStore) ListApprovals(ctx context.Context, q ApprovalQuery) (ApprovalPage, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.ListApprovals(ctx, q)
	return v0, classify(ctx, err)
}

// ExpireDue bounds the inner call with the per-call deadline.
func (t *timeoutStore) ExpireDue(ctx context.Context) ([]SweptSession, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.ExpireDue(ctx)
	return v0, classify(ctx, err)
}

// SweepLeases bounds the inner call with the per-call deadline.
func (t *timeoutStore) SweepLeases(ctx context.Context, skip []agent.SessionKind) ([]SweptSession, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.SweepLeases(ctx, skip)
	return v0, classify(ctx, err)
}

// Sweep bounds the inner call with the per-call deadline.
func (t *timeoutStore) Sweep(ctx context.Context, skip []agent.SessionKind) (expired, lost []SweptSession, err error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, v1, err := t.inner.Sweep(ctx, skip)
	return v0, v1, classify(ctx, err)
}

// GetSettings bounds the inner call with the per-call deadline.
func (t *timeoutStore) GetSettings(ctx context.Context, scope string) (agent.Settings, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.GetSettings(ctx, scope)
	return v0, classify(ctx, err)
}

// PutSettings bounds the inner call with the per-call deadline.
func (t *timeoutStore) PutSettings(ctx context.Context, scope string, p SettingsPatch, by string) (agent.Settings, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.PutSettings(ctx, scope, p, by)
	return v0, classify(ctx, err)
}

// SetInstructionsSHA bounds the inner call with the per-call deadline.
func (t *timeoutStore) SetInstructionsSHA(ctx context.Context, id uuid.UUID, owner, sha string, ev agent.EventInput) error {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	err := t.inner.SetInstructionsSHA(ctx, id, owner, sha, ev)
	return classify(ctx, err)
}

// PutTenantAgentUnattended bounds the inner call with the per-call deadline.
func (t *timeoutStore) PutTenantAgentUnattended(ctx context.Context, key string, grant *agent.UnattendedGrant, by string) error {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	err := t.inner.PutTenantAgentUnattended(ctx, key, grant, by)
	return classify(ctx, err)
}

// PutAgentTaskUnattended bounds the inner call with the per-call deadline.
func (t *timeoutStore) PutAgentTaskUnattended(ctx context.Context, key string, grant *agent.TaskGrant, by string) error {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	err := t.inner.PutAgentTaskUnattended(ctx, key, grant, by)
	return classify(ctx, err)
}

// Report bounds the inner call with the per-call deadline.
func (t *timeoutStore) Report(ctx context.Context, id uuid.UUID, at time.Time) error {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	err := t.inner.Report(ctx, id, at)
	return classify(ctx, err)
}

// SetExitCode bounds the inner call with the per-call deadline.
func (t *timeoutStore) SetExitCode(ctx context.Context, id uuid.UUID, code int, at time.Time) (bool, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.SetExitCode(ctx, id, code, at)
	return v0, classify(ctx, err)
}

// AppendOutput bounds the inner call with the per-call deadline.
func (t *timeoutStore) AppendOutput(ctx context.Context, id uuid.UUID, seq int64, stream, text string, limit OutputLimit) (bool, bool, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, v1, err := t.inner.AppendOutput(ctx, id, seq, stream, text, limit)
	return v0, v1, classify(ctx, err)
}

// SetTaskContext bounds the inner call with the per-call deadline.
func (t *timeoutStore) SetTaskContext(ctx context.Context, id uuid.UUID, path []string, value any) error {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	err := t.inner.SetTaskContext(ctx, id, path, value)
	return classify(ctx, err)
}

// MarkOnce bounds the inner call with the per-call deadline.
func (t *timeoutStore) MarkOnce(ctx context.Context, id uuid.UUID, key string, events ...agent.EventInput) (bool, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.MarkOnce(ctx, id, key, events...)
	return v0, classify(ctx, err)
}

// TakeOutputSlot bounds the inner call with the per-call deadline.
func (t *timeoutStore) TakeOutputSlot(ctx context.Context, id uuid.UUID, output string, limit int64) (bool, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.TakeOutputSlot(ctx, id, output, limit)
	return v0, classify(ctx, err)
}

// ReturnOutputSlot bounds the inner call with the per-call deadline.
func (t *timeoutStore) ReturnOutputSlot(ctx context.Context, id uuid.UUID, output string) error {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	err := t.inner.ReturnOutputSlot(ctx, id, output)
	return classify(ctx, err)
}

// WaitingTaskRuns bounds the inner call with the per-call deadline.
func (t *timeoutStore) WaitingTaskRuns(ctx context.Context, limit int) ([]agent.Session, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.WaitingTaskRuns(ctx, limit)
	return v0, classify(ctx, err)
}

// TaskRuns bounds the inner call with the per-call deadline.
func (t *timeoutStore) TaskRuns(ctx context.Context, q TaskRunQuery) ([]agent.Session, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.TaskRuns(ctx, q)
	return v0, classify(ctx, err)
}

// TakeExpiredLease bounds the inner call with the per-call deadline.
func (t *timeoutStore) TakeExpiredLease(ctx context.Context, id uuid.UUID, owner string, now, until time.Time) (bool, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.TakeExpiredLease(ctx, id, owner, now, until)
	return v0, classify(ctx, err)
}

// MarkTaskStarted bounds the inner call with the per-call deadline.
func (t *timeoutStore) MarkTaskStarted(ctx context.Context, id uuid.UUID, owner, baseCommit string) (bool, bool, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, v1, err := t.inner.MarkTaskStarted(ctx, id, owner, baseCommit)
	return v0, v1, classify(ctx, err)
}

// ClaimApproval bounds the inner call with the per-call deadline.
func (t *timeoutStore) ClaimApproval(ctx context.Context, id uuid.UUID, now time.Time) (bool, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.ClaimApproval(ctx, id, now)
	return v0, classify(ctx, err)
}

// CreateTaskApproval bounds the inner call with the per-call deadline.
func (t *timeoutStore) CreateTaskApproval(ctx context.Context, id uuid.UUID, a agent.Approval, requested agent.EventInput) (TaskOutcome, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.CreateTaskApproval(ctx, id, a, requested)
	return v0, classify(ctx, err)
}

// BeginPush bounds the inner call with the per-call deadline.
func (t *timeoutStore) BeginPush(ctx context.Context, id uuid.UUID) (bool, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.BeginPush(ctx, id)
	return v0, classify(ctx, err)
}

// CancelTaskRun bounds the inner call with the per-call deadline.
func (t *timeoutStore) CancelTaskRun(ctx context.Context, id uuid.UUID, by string, at time.Time) (TaskOutcome, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.CancelTaskRun(ctx, id, by, at)
	return v0, classify(ctx, err)
}

// ClearClaim bounds the inner call with the per-call deadline.
func (t *timeoutStore) ClearClaim(ctx context.Context, id uuid.UUID, at time.Time) error {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	return classify(ctx, t.inner.ClearClaim(ctx, id, at))
}

// UpdateConflict bounds the inner call with the per-call deadline.
func (t *timeoutStore) UpdateConflict(ctx context.Context, id uuid.UUID, at time.Time) (TaskOutcome, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.UpdateConflict(ctx, id, at)
	return v0, classify(ctx, err)
}

// PullRequestsOfBase bounds the inner call with the per-call deadline.
func (t *timeoutStore) PullRequestsOfBase(ctx context.Context, principal, taskUID, tenantUID, base string) ([]agent.PullRequest, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.PullRequestsOfBase(ctx, principal, taskUID, tenantUID, base)
	return v0, classify(ctx, err)
}

// WaitsForPerson bounds the inner call with the per-call deadline.
func (t *timeoutStore) WaitsForPerson(ctx context.Context, principal string, number int, row PullRequestRow) (bool, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.WaitsForPerson(ctx, principal, number, row)
	return v0, classify(ctx, err)
}

// PullRequestRow bounds the inner call with the per-call deadline.
func (t *timeoutStore) PullRequestRow(ctx context.Context, principal string, number int) (PullRequestRow, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	v0, err := t.inner.PullRequestRow(ctx, principal, number)
	return v0, classify(ctx, err)
}

// SetPullRequest bounds the inner call with the per-call deadline.
func (t *timeoutStore) SetPullRequest(ctx context.Context, id uuid.UUID, rec agent.PullRequest) error {
	ctx, cancel := context.WithTimeoutCause(ctx, t.d, errCallDeadline)
	defer cancel()
	return classify(ctx, t.inner.SetPullRequest(ctx, id, rec))
}
