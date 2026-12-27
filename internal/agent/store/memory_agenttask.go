package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
)

// taskLocked returns the row of one agent task run. The caller holds m.mu.
func (m *Memory) taskLocked(id uuid.UUID) (*agent.Session, error) {
	s, err := m.sessionLocked(id)
	if err != nil {
		return nil, err
	}
	if s.Kind != agent.KindAgentTask {
		return nil, fmt.Errorf("%w: agent task run %s", ErrNotFound, id)
	}
	return s, nil
}

// runningTaskLocked returns the row of a running agent task run.
func (m *Memory) runningTaskLocked(id uuid.UUID) (*agent.Session, error) {
	s, err := m.taskLocked(id)
	if err != nil {
		return nil, err
	}
	return s, guardLocked(s, Guard{States: []agent.SessionState{agent.StateRunning}})
}

// Report records the time of a report of the sandbox.
func (m *Memory) Report(_ context.Context, id uuid.UUID, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.runningTaskLocked(id)
	if err != nil {
		return err
	}
	if s.ExitCode == nil {
		at = at.UTC()
		s.ReportedAt = &at
	}
	return nil
}

// SetExitCode records the exit code of the command of a running run one time.
func (m *Memory) SetExitCode(_ context.Context, id uuid.UUID, code int, at time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.taskLocked(id)
	if err != nil {
		return false, err
	}
	if s.State != agent.StateRunning || s.ExitCode != nil {
		return false, nil
	}
	at = at.UTC()
	s.ExitCode, s.ReportedAt = &code, &at
	return true, nil
}

// AppendOutput stores one output chunk of a running run.
func (m *Memory) AppendOutput(_ context.Context, id uuid.UUID, seq int64, stream, text string, limit OutputLimit) (bool, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.runningTaskLocked(id)
	if err != nil {
		return false, false, err
	}
	report, ev, cut, err := addOutput(s.Context[agent.CtxReport], seq, stream, text, limit)
	if err != nil || ev == nil {
		return false, cut, err
	}
	s.Context[agent.CtxReport] = jsonNumbers(report)
	m.appendLocked(id, []agent.EventInput{*ev}, m.now())
	return true, cut, nil
}

// jsonNumbers gives report the types that a read from Postgres gives.
func jsonNumbers(report any) any {
	v, err := jsonValue(report)
	if err != nil {
		return report
	}
	return v
}

// SetTaskContext sets one value of the context of a run.
func (m *Memory) SetTaskContext(_ context.Context, id uuid.UUID, path []string, value any) error {
	if len(path) == 0 {
		return fmt.Errorf("%w: the context path is empty", ErrInvalid)
	}
	v, err := jsonValue(value)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.taskLocked(id)
	if err != nil {
		return err
	}
	s.Context[path[0]] = setPath(s.Context[path[0]], path[1:], v)
	return nil
}

// MarkOnce sets one mark of the report of a running run.
func (m *Memory) MarkOnce(_ context.Context, id uuid.UUID, key string, events ...agent.EventInput) (bool, error) {
	evs, err := normalizeEvents(events)
	if err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.runningTaskLocked(id)
	if err != nil {
		return false, err
	}
	report, first := markReport(s.Context[agent.CtxReport], key)
	if !first {
		return false, nil
	}
	s.Context[agent.CtxReport] = report
	m.appendLocked(id, evs, m.now())
	return true, nil
}

// TakeOutputSlot takes one slot of a limited output of a running run.
func (m *Memory) TakeOutputSlot(_ context.Context, id uuid.UUID, output string, limit int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.runningTaskLocked(id)
	if err != nil {
		return false, err
	}
	report, ok := changeSlot(s.Context[agent.CtxReport], output, 1, limit)
	if ok {
		s.Context[agent.CtxReport] = jsonNumbers(report)
	}
	return ok, nil
}

// ReturnOutputSlot gives back one slot of a limited output.
func (m *Memory) ReturnOutputSlot(_ context.Context, id uuid.UUID, output string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.taskLocked(id)
	if err != nil {
		return err
	}
	if report, ok := changeSlot(s.Context[agent.CtxReport], output, -1, math.MaxInt64); ok {
		s.Context[agent.CtxReport] = jsonNumbers(report)
	}
	return nil
}

// WaitingTaskRuns returns the runs that wait for an approval, oldest first.
func (m *Memory) WaitingTaskRuns(_ context.Context, limit int) ([]agent.Session, error) {
	return m.taskRuns(limit, func(s *agent.Session) bool { return s.State == agent.StateWaitingApproval }), nil
}

// TaskRuns returns the runs that the replica of q can act on, oldest first.
func (m *Memory) TaskRuns(_ context.Context, q TaskRunQuery) ([]agent.Session, error) {
	return m.taskRuns(q.Limit, func(s *agent.Session) bool {
		if s.State == agent.StateRunning {
			return leaseFree(s, q.Owner, q.Now)
		}
		return stopPending(s, q.Now)
	}), nil
}

func (m *Memory) taskRuns(limit int, match func(*agent.Session) bool) []agent.Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []agent.Session
	for _, s := range m.sessions {
		if s.Kind == agent.KindAgentTask && match(s) {
			out = append(out, m.copySession(s))
		}
	}
	slices.SortFunc(out, func(a, b agent.Session) int {
		if c := a.StartedAt.Compare(b.StartedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID.String(), b.ID.String())
	})
	return out[:min(len(out), clampLimit(limit, taskRunsLimit, taskRunsLimit))]
}

// leaseFree reports whether owner can take the lease of s at now.
func leaseFree(s *agent.Session, owner string, now time.Time) bool {
	return s.LeaseOwner == "" || s.LeaseOwner == owner || s.LeaseExpiresAt == nil || s.LeaseExpiresAt.Before(now)
}

// TakeExpiredLease takes or renews the lease of a running run.
func (m *Memory) TakeExpiredLease(_ context.Context, id uuid.UUID, owner string, now, until time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok || s.Kind != agent.KindAgentTask || s.State != agent.StateRunning || !leaseFree(s, owner, now) {
		return false, nil
	}
	until = until.UTC()
	s.LeaseOwner, s.LeaseExpiresAt = owner, &until
	return true, nil
}

// MarkTaskStarted records the start of the sandbox of a run.
func (m *Memory) MarkTaskStarted(_ context.Context, id uuid.UUID, owner, baseCommit string) (bool, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.taskLocked(id)
	if err != nil {
		return false, false, err
	}
	if s.State != agent.StateRunning {
		return false, true, nil
	}
	if s.LeaseOwner != owner {
		return false, false, nil
	}
	now := m.now()
	report, ev, err := startedReport(s.Context[agent.CtxReport], now)
	if err != nil {
		return false, false, err
	}
	s.Context[agent.CtxReport] = report
	if baseCommit != "" {
		s.Context[agent.CtxBaseCommit] = baseCommit
	}
	m.appendLocked(id, []agent.EventInput{ev}, now)
	return true, false, nil
}

// ClaimApproval claims a pending approval of a run.
func (m *Memory) ClaimApproval(_ context.Context, id uuid.UUID, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.approvals[id]
	if !ok {
		return false, nil
	}
	now = claimTime(now)
	s, ok := m.sessions[a.SessionID]
	if !ok || s.Kind != agent.KindAgentTask || s.State != agent.StateWaitingApproval ||
		a.State != agent.ApprovalPending || !a.ExpiresAt.After(now) || claimLive(a.ClaimedAt, now) {
		return false, nil
	}
	a.ClaimedAt = &now
	return true, nil
}

// ClearClaim removes the claim that was taken at the time at.
func (m *Memory) ClearClaim(_ context.Context, id uuid.UUID, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.approvals[id]; ok && a.State == agent.ApprovalPending && a.ClaimedAt != nil && a.ClaimedAt.Equal(claimTime(at)) {
		a.ClaimedAt = nil
	}
	return nil
}

// CreateTaskApproval parks a running run on one approval.
func (m *Memory) CreateTaskApproval(_ context.Context, id uuid.UUID, a agent.Approval, requested agent.EventInput) (TaskOutcome, error) {
	if err := validateApproval(a); err != nil {
		return "", err
	}
	evs, err := normalizeEvents([]agent.EventInput{requested})
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.taskLocked(id)
	if err != nil {
		return "", err
	}
	if s.State != agent.StateRunning {
		return TaskNotRunning, nil
	}
	now := m.now()
	if reportFlag(s.Context[agent.CtxReport], agent.ReportCancelRequested) {
		m.cancelTaskLocked(s, applyCancel(s.Context[agent.CtxReport]), now)
		return TaskCancelled, nil
	}
	a.State, a.SessionID, a.ClaimedAt = agent.ApprovalPending, id, nil
	if a.RequestedAt.IsZero() {
		a.RequestedAt = now
	}
	stored := copyApproval(&a)
	m.approvals[a.ID] = &stored
	s.State, s.LeaseOwner, s.LeaseExpiresAt = agent.StateWaitingApproval, "", nil
	m.appendLocked(id, evs, now)
	return TaskApprovalCreated, nil
}

func (m *Memory) cancelTaskLocked(s *agent.Session, report any, now time.Time) {
	if report != nil {
		s.Context[agent.CtxReport] = report
	}
	s.State, s.EndedAt, s.LeaseOwner, s.LeaseExpiresAt = agent.StateCancelled, &now, "", nil
	m.appendLocked(s.ID, []agent.EventInput{doneEnd(agent.StateCancelled)}, now)
}

// BeginPush records the start of the push of a running run.
func (m *Memory) BeginPush(_ context.Context, id uuid.UUID) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.taskLocked(id)
	if err != nil || s.State != agent.StateRunning {
		return false, err
	}
	s.Context[agent.CtxReport] = setPath(s.Context[agent.CtxReport], []string{agent.ReportPushing}, true)
	return true, nil
}

// CancelTaskRun ends a running run, or records the request during a push.
func (m *Memory) CancelTaskRun(_ context.Context, id uuid.UUID, by string, at time.Time) (TaskOutcome, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.taskLocked(id)
	if err != nil {
		return "", err
	}
	report := s.Context[agent.CtxReport]
	switch {
	case s.State != agent.StateRunning:
		return TaskNotRunning, nil
	case reportFlag(report, agent.ReportPushing):
		s.Context[agent.CtxReport] = requestCancel(report, by)
		return TaskCancelDeferred, nil
	}
	m.cancelTaskLocked(s, cancelledBy(report, by), at.UTC())
	return TaskCancelled, nil
}

// UpdateConflict turns an update that git cannot merge into a run with a sandbox.
func (m *Memory) UpdateConflict(_ context.Context, id uuid.UUID, at time.Time) (TaskOutcome, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.taskLocked(id)
	if err != nil {
		return "", err
	}
	report := s.Context[agent.CtxReport]
	switch {
	case s.State != agent.StateRunning:
		return TaskNotRunning, nil
	case reportFlag(report, agent.ReportCancelRequested):
		m.cancelTaskLocked(s, applyCancel(report), at.UTC())
		return TaskCancelled, nil
	}
	s.Context[agent.CtxCause] = agent.CauseConflict
	s.Context[agent.CtxReport] = setPath(report, []string{agent.ReportPushing}, false)
	return TaskConflict, nil
}

// PullRequestsOfBase reads the newest record of each pull request with the target branch.
func (m *Memory) PullRequestsOfBase(ctx context.Context, principal, taskUID, tenantUID, base string) ([]agent.PullRequest, error) {
	m.mu.Lock()
	numbers := map[int]bool{}
	for _, s := range m.sessions {
		if s.Principal == principal && s.PullRequest != nil {
			numbers[*s.PullRequest] = true
		}
	}
	m.mu.Unlock()
	var out []agent.PullRequest
	for _, number := range slices.Backward(slices.Sorted(maps.Keys(numbers))) {
		row, err := m.PullRequestRow(ctx, principal, number)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if row.TaskUID == taskUID && row.TenantUID == tenantUID && row.Record.Base == base && len(out) < pullRequestsOfBaseMax {
			out = append(out, row.Record)
		}
	}
	return out, nil
}

// WaitsForPerson reports whether the round limit stopped an automatic follow-up after row.
func (m *Memory) WaitsForPerson(_ context.Context, principal string, number int, row PullRequestRow) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	at := agent.Session{ID: row.ID, StartedAt: row.StartedAt}
	for _, s := range m.sessions {
		if s.Principal == principal && s.PullRequest != nil && *s.PullRequest == number &&
			s.SkipReason == agent.SkipFollowUpLimit && sessionBefore(at, s.StartedAt, s.ID) {
			return true, nil
		}
	}
	return false, nil
}

// PullRequestRow reads the row that holds the record of a pull request.
func (m *Memory) PullRequestRow(_ context.Context, principal string, number int) (PullRequestRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var newest *agent.Session
	for _, s := range m.sessions {
		if s.Principal != principal || s.PullRequest == nil || *s.PullRequest != number ||
			s.State == agent.StateSkipped || s.Context[agent.CtxPullRequest] == nil {
			continue
		}
		if newest == nil || sessionBefore(*newest, s.StartedAt, s.ID) {
			newest = s
		}
	}
	if newest == nil {
		return PullRequestRow{}, ErrNotFound
	}
	raw, err := json.Marshal(newest.Context)
	if err != nil {
		return PullRequestRow{}, err
	}
	var held struct {
		Task      struct{ UID string } `json:"task"`
		TenantUID string               `json:"tenantUID"`
		Record    agent.PullRequest    `json:"pull_request"`
	}
	if err := json.Unmarshal(raw, &held); err != nil {
		return PullRequestRow{}, err
	}
	return PullRequestRow{ID: newest.ID, State: newest.State, StartedAt: newest.StartedAt, TaskUID: held.Task.UID, TenantUID: held.TenantUID, Record: held.Record}, nil
}

// SetPullRequest writes the record of the pull request of a run in any state.
func (m *Memory) SetPullRequest(_ context.Context, id uuid.UUID, rec agent.PullRequest) error {
	v, err := jsonValue(rec)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.taskLocked(id)
	if err != nil {
		return err
	}
	s.PullRequest = &rec.Number
	s.Context[agent.CtxPullRequest] = v
	s.Context[agent.CtxReport] = setPath(s.Context[agent.CtxReport], []string{agent.ReportPullRequestURL}, rec.URL)
	return nil
}
