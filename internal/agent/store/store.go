// Package store holds the agent session store. The Postgres store writes the
// four agent tables through the varroa_client role. The in-memory store keeps
// the same contract for the loop tests. Both read time from Options.Now, so a
// test controls every timestamp.
package store

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
)

// MinSchemaVersion is the lowest record-store migration that this store
// reads. Migration 00058 adds the unique index that lets one key of a pipeline start make
// one session.
const MinSchemaVersion = 58

// Lease timing. A lease holder renews its lease every LeaseRenewEvery. A lease
// that is not renewed for LeaseTTL is expired. A waiting session with no
// event for LostResumeAfter is lost.
const (
	LeaseTTL        = 90 * time.Second
	LeaseRenewEvery = 30 * time.Second
	LostResumeAfter = 5 * time.Minute
)

// Sentinel errors. Callers match them with errors.Is.
var (
	ErrSchemaTooOld = errors.New("agent store: schema is too old")
	// ErrUnavailable means the database did not answer. The caller answers
	// 503 and retries.
	ErrUnavailable = errors.New("agent store: unreachable")
	ErrNotFound    = errors.New("agent store: not found")
	ErrConflict    = errors.New("agent store: conflict")
	ErrExpired     = errors.New("agent store: approval expired")
	ErrInvalid     = errors.New("agent store: invalid input")
)

// checkSchemaVersion refuses a record-store schema below MinSchemaVersion.
func checkSchemaVersion(v int64) error {
	if v < MinSchemaVersion {
		return fmt.Errorf("%w: applied version %d is below %d", ErrSchemaTooOld, v, MinSchemaVersion)
	}
	return nil
}

// Options tunes a store. A nil Now reads the wall clock in UTC. A zero
// MaxConns keeps the pool default.
type Options struct {
	Now      func() time.Time
	MaxConns int32
}

func (o Options) now() time.Time {
	if o.Now == nil {
		return time.Now().UTC()
	}
	return o.Now().UTC()
}

// Guard is an optional check that a write runs under. The zero Guard checks
// nothing. States, when set, must contain the session's state. LeaseOwner,
// when set, must equal the session's lease owner.
type Guard struct {
	States     []agent.SessionState
	LeaseOwner string
}

func (g Guard) check(state agent.SessionState, owner string) error {
	if len(g.States) > 0 && !containsState(g.States, state) {
		return fmt.Errorf("%w: session state %s", ErrConflict, state)
	}
	if g.LeaseOwner != "" && owner != g.LeaseOwner {
		return fmt.Errorf("%w: lease owner changed", ErrConflict)
	}
	return nil
}

func containsState(list []agent.SessionState, s agent.SessionState) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// EndInput ends a session. From lists the states that the end accepts, and
// LeaseOwner, when set, names the owner that must still hold the lease.
type EndInput struct {
	From       []agent.SessionState
	LeaseOwner string
	// By names the actor that ends the session. Each pending approval records it as resolved_by.
	By     string
	State  agent.SessionState
	Events []agent.EventInput
	// ApplyCancel makes a cancel that arrived during a push the cause of this end. The
	// report then names the actor of that cancel.
	ApplyCancel bool
}

// PullRequestRow is the row that holds the present record of a pull request.
type PullRequestRow struct {
	ID                 uuid.UUID
	State              agent.SessionState
	StartedAt          time.Time
	TaskUID, TenantUID string
	Record             agent.PullRequest
}

// Active reports whether a run works on the pull request now.
func (r PullRequestRow) Active() bool {
	return r.State == agent.StateRunning || r.State == agent.StateWaitingApproval
}

// SessionQuery filters and pages sessions. A zero Limit means 50. The
// maximum is 200.
type SessionQuery struct {
	Principal string
	Kind      agent.SessionKind
	Prompt    string
	Tenant    string
	State     agent.SessionState
	// PullRequest, when set, keeps only the runs of one pull request.
	PullRequest *int
	// Since, when set, keeps only the sessions that started at or after it.
	Since  time.Time
	Limit  int
	Cursor string
}

// SessionPage is one page of sessions. NextCursor is empty on the last page.
type SessionPage struct {
	Items      []agent.Session
	NextCursor string
}

// ApprovalQuery filters and pages approvals. A zero Limit means 50.
type ApprovalQuery struct {
	Principal  string
	SessionID  uuid.UUID
	State      agent.ApprovalState
	TargetKind agent.TargetKind
	TargetRef  string
	// SessionsSince, when set, keeps only the approvals of the sessions that
	// started at or after it.
	SessionsSince time.Time
	Limit         int
	Cursor        string
}

// ApprovalPage is one page of approvals.
type ApprovalPage struct {
	Items      []agent.Approval
	NextCursor string
}

// Resolution resolves one pending approval. Owner is the principal of the
// session, and a different principal sees ErrNotFound.
type Resolution struct {
	State  agent.ApprovalState
	By     string
	Reason string
	Owner  string
	Events []agent.EventInput
	// Claimed is true for the holder of the claim of ClaimApproval. The expiry then
	// does not matter, because the work of the claim is done. Without it, a live
	// claim answers ErrConflict.
	Claimed bool
	// End also ends the session in this state, in the same write. The caller sets
	// it only for the one approval of a task run, and the last event is then done.
	End agent.SessionState
}

// ResolveResult is the outcome of one resolution. PendingLeft counts the
// pending approvals of the session after this resolution.
type ResolveResult struct {
	Approval    agent.Approval
	Session     agent.Session
	PendingLeft int
}

// SettingsPatch changes one or more settings fields. A nil field is left
// unchanged. Global fields are Paused, TenantSet, and TenantRemove. User
// fields are Enabled, Provider, Model, and DataSharing.
type SettingsPatch struct {
	Paused       *bool
	TenantSet    *agent.TenantLevel
	TenantRemove *string

	Enabled     *bool
	Provider    *string
	Model       *string
	DataSharing *agent.DataSharing

	// Check, when set, runs on the merged settings under the scope row lock,
	// before the write. An error from Check writes nothing, and PutSettings
	// returns that error. Check must not call the store: the memory store runs
	// Check under its one mutex, so a call back into the store deadlocks.
	Check func(after agent.Settings) error
}

// applyPatch applies p to st as the write would store it.
func applyPatch(st *agent.Settings, scope string, p SettingsPatch, by string, now time.Time) {
	st.Stored = true
	st.UpdatedAt = now
	st.UpdatedBy = by
	if scope == agent.ScopeGlobal {
		if p.Paused != nil {
			st.Paused = *p.Paused
			st.PausedBy, st.PausedAt = "", nil
			if st.Paused {
				st.PausedBy = by
				st.PausedAt = &now
			}
		}
		if p.TenantSet != nil {
			if st.TenantDataSharing == nil {
				st.TenantDataSharing = map[string]agent.DataSharing{}
			}
			st.TenantDataSharing[p.TenantSet.Tenant] = p.TenantSet.Level
		}
		if p.TenantRemove != nil {
			delete(st.TenantDataSharing, *p.TenantRemove)
		}
		return
	}
	if p.Enabled != nil {
		st.Enabled = *p.Enabled
	}
	if p.Provider != nil {
		st.Provider = *p.Provider
	}
	if p.Model != nil {
		st.Model = *p.Model
	}
	if p.DataSharing != nil {
		st.DataSharing = *p.DataSharing
	}
}

// Store is the agent session store. Each write runs in one transaction,
// under the session row lock, and appends its events in the same transaction.
type Store interface {
	CreateSession(ctx context.Context, s agent.Session, events []agent.EventInput) (agent.Session, []agent.Event, error)
	GetSession(ctx context.Context, id uuid.UUID) (agent.Session, error)
	GetApproval(ctx context.Context, id uuid.UUID) (agent.Approval, error)
	ListSessions(ctx context.Context, q SessionQuery) (SessionPage, error)
	DaySpend(ctx context.Context, principal string) (int64, error)
	CountRunning(ctx context.Context, principal string) (int, error)
	TakeLease(ctx context.Context, id uuid.UUID, owner string, from []agent.SessionState) (agent.Session, error)
	RenewLease(ctx context.Context, id uuid.UUID, owner string) error
	ClearLease(ctx context.Context, id uuid.UUID, owner string, events []agent.EventInput) ([]agent.Event, error)
	RecordStep(ctx context.Context, id uuid.UUID, owner string, prompt, completion int64) (agent.Session, error)
	EndSession(ctx context.Context, id uuid.UUID, in EndInput) ([]agent.Event, error)
	AppendEvent(ctx context.Context, id uuid.UUID, g Guard, events ...agent.EventInput) ([]agent.Event, error)
	Events(ctx context.Context, id uuid.UUID, after, limit int) ([]agent.Event, error)
	// ErrorCodes returns the code of the last error event of each session. A
	// session with no error event has no entry.
	ErrorCodes(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]agent.ErrorCode, error)
	// DeniedBy returns who denied the newest denied approval of each session. A
	// session with no denied approval has no entry.
	DeniedBy(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error)
	CreateApprovals(ctx context.Context, sessionID uuid.UUID, owner string, approvals []agent.Approval, events []agent.EventInput) ([]agent.Approval, []agent.Event, error)
	ResolveApproval(ctx context.Context, id uuid.UUID, r Resolution) (ResolveResult, error)
	ListApprovals(ctx context.Context, q ApprovalQuery) (ApprovalPage, error)
	// ExpireDue and SweepLeases return the sessions they ended. SweepLeases ends
	// no session of a kind in skip, because another loop owns that kind.
	ExpireDue(ctx context.Context) ([]SweptSession, error)
	SweepLeases(ctx context.Context, skip []agent.SessionKind) ([]SweptSession, error)
	Sweep(ctx context.Context, skip []agent.SessionKind) (expired, lost []SweptSession, err error)
	GetSettings(ctx context.Context, scope string) (agent.Settings, error)
	PutSettings(ctx context.Context, scope string, p SettingsPatch, by string) (agent.Settings, error)
	// SetInstructionsSHA records the revision a Tenant agent session read and
	// appends one event, in one write. The lease owner must hold a running session.
	SetInstructionsSHA(ctx context.Context, id uuid.UUID, owner, sha string, ev agent.EventInput) error
	// PutTenantAgentUnattended sets one TenantAgent's unattended grant, or removes it
	// when grant is nil. It writes the global scope only.
	PutTenantAgentUnattended(ctx context.Context, key string, grant *agent.UnattendedGrant, by string) error
	// PutAgentTaskUnattended sets one AgentTask's unattended grant, or removes it
	// when grant is nil. It writes the global scope only.
	PutAgentTaskUnattended(ctx context.Context, key string, grant *agent.TaskGrant, by string) error

	// The methods below take a run of the kind agent_task. A session of another
	// kind answers ErrNotFound.

	// Report records the time of a report of the sandbox. A run that is not
	// running answers ErrConflict. A run with an exit code keeps its time, which
	// bounds the finish.
	Report(ctx context.Context, id uuid.UUID, at time.Time) error
	// SetExitCode records the exit code and the report time one time. A run that
	// is not running, or that has an exit code, answers false.
	SetExitCode(ctx context.Context, id uuid.UUID, code int, at time.Time) (set bool, err error)
	// AppendOutput appends one output event. A seq that is not above the last one
	// writes nothing. The chunk that passes limit writes one event that names
	// the cut, and each later chunk writes nothing. A run that is not running
	// answers ErrConflict, so no event follows its done event.
	AppendOutput(ctx context.Context, id uuid.UUID, seq int64, stream, text string, limit OutputLimit) (written, cut bool, err error)
	// SetTaskContext sets the value at path below the context of a run in any
	// state. It creates each missing object of the path.
	SetTaskContext(ctx context.Context, id uuid.UUID, path []string, value any) error
	// MarkOnce sets context.report.<key> of a running run to true and appends the
	// events in the same write. It answers false and writes nothing when the key
	// is set. A run that is not running answers ErrConflict.
	MarkOnce(ctx context.Context, id uuid.UUID, key string, events ...agent.EventInput) (first bool, err error)
	// TakeOutputSlot adds one to context.report.outputs.<output> of a running run.
	// It answers false and writes nothing when the count is at limit. The test and
	// the write are one transaction. A run that is not running answers ErrConflict.
	TakeOutputSlot(ctx context.Context, id uuid.UUID, output string, limit int64) (taken bool, err error)
	// ReturnOutputSlot gives back one slot of a run in any state. A count of zero
	// stays zero.
	ReturnOutputSlot(ctx context.Context, id uuid.UUID, output string) error
	// WaitingTaskRuns returns the runs that wait for an approval, oldest first.
	WaitingTaskRuns(ctx context.Context, limit int) ([]agent.Session, error)
	// TaskRuns returns, oldest first, each running run whose lease the owner can
	// take, and each run that ended in StopWindow with a sandbox that is not
	// stopped. A skipped run had no sandbox, so it is absent.
	TaskRuns(ctx context.Context, q TaskRunQuery) ([]agent.Session, error)
	// TakeExpiredLease gives owner the lease of a running run until the time
	// until. It answers false when another owner holds a lease that is valid at
	// now, and for a run that is not running.
	TakeExpiredLease(ctx context.Context, id uuid.UUID, owner string, now, until time.Time) (bool, error)
	// MarkTaskStarted records the start of the sandbox: the base commit when it is
	// not empty, the start time, and one task_status event. A run that is not
	// running answers ended. A run of another lease owner answers neither value.
	// Both cases write nothing.
	MarkTaskStarted(ctx context.Context, id uuid.UUID, owner, baseCommit string) (marked, ended bool, err error)
	// ClaimApproval gives the caller the only right to act on a pending approval
	// of a run for ClaimFor. It answers false for an approval that is past its
	// expiry, that is not pending, or that has a live claim.
	ClaimApproval(ctx context.Context, id uuid.UUID, now time.Time) (bool, error)
	// ClearClaim removes the claim that was taken at the time at. A later claim of
	// another caller stays.
	ClearClaim(ctx context.Context, id uuid.UUID, at time.Time) error
	// CreateTaskApproval parks a running run: it stores the approval, appends the
	// event, and removes the lease. A run with a cancel request ends as cancelled
	// and gets no approval. It answers TaskApprovalCreated, TaskCancelled, or
	// TaskNotRunning.
	CreateTaskApproval(ctx context.Context, id uuid.UUID, a agent.Approval, requested agent.EventInput) (TaskOutcome, error)
	// BeginPush records that the push of a running run starts. It answers false
	// for a run that is not running. A cancel after it waits for the push.
	BeginPush(ctx context.Context, id uuid.UUID) (bool, error)
	// CancelTaskRun ends a running run as cancelled and writes by to
	// context.report.cancelled_by in the same statement. During a push it only records
	// the request with by, and the end of the push applies it. The first actor stays. It
	// answers TaskCancelled, TaskCancelDeferred, or TaskNotRunning.
	CancelTaskRun(ctx context.Context, id uuid.UUID, by string, at time.Time) (TaskOutcome, error)
	// PullRequestRow returns the newest row of a pull request of one principal that is
	// not skipped and that holds a record. It returns ErrNotFound when no row matches.
	PullRequestRow(ctx context.Context, principal string, number int) (PullRequestRow, error)
	// UpdateConflict turns an update that git cannot merge into a run with a sandbox: it
	// sets context.cause to conflict and removes the mark of the push. When a cancel
	// waits, it ends the run as cancelled instead.
	UpdateConflict(ctx context.Context, id uuid.UUID, at time.Time) (TaskOutcome, error)
	// WaitsForPerson reports whether an automatic follow-up was skipped with the reason
	// follow_up_limit after row started.
	WaitsForPerson(ctx context.Context, principal string, number int, row PullRequestRow) (bool, error)
	// PullRequestsOfBase returns the records of the newest 20 pull requests of one task and
	// Tenant object that have the target branch base. A record does not say whether its
	// pull request is open.
	PullRequestsOfBase(ctx context.Context, principal, taskUID, tenantUID, base string) ([]agent.PullRequest, error)
	// SetPullRequest writes the record of the pull request of a run in any state:
	// the column, context.pull_request, and context.report.pull_request_url, in one
	// write. The push is a fact, so an ended run gets its record too.
	SetPullRequest(ctx context.Context, id uuid.UUID, rec agent.PullRequest) error
}

// SweptSession names one session that a sweep ended, and the sequence number
// of the last event that the sweep appended to it.
type SweptSession struct {
	ID   uuid.UUID
	Kind agent.SessionKind
	Seq  int
}

// sweepBoth is the shared body of Sweep for both stores. On an error it still
// returns the sessions that the failed step and the earlier step committed.
func sweepBoth(ctx context.Context, s Store, skip []agent.SessionKind) ([]SweptSession, []SweptSession, error) {
	expired, err := s.ExpireDue(ctx)
	if err != nil {
		return expired, nil, fmt.Errorf("expire due approvals: %w", err)
	}
	lost, err := s.SweepLeases(ctx, skip)
	if err != nil {
		return expired, lost, fmt.Errorf("sweep leases: %w", err)
	}
	return expired, lost, nil
}

// Validation helpers shared by both stores.

// validateSession checks a new session row. An empty provider is valid: a run
// of the kind agent_task holds none, because Varroa calls no model for it.
func validateSession(s agent.Session) error {
	if !containsKind(agent.SessionKinds(), s.Kind) {
		return fmt.Errorf("%w: kind %q", ErrInvalid, s.Kind)
	}
	if s.Principal == "" {
		return fmt.Errorf("%w: principal is empty", ErrInvalid)
	}
	if s.Cluster == "" {
		return fmt.Errorf("%w: cluster is empty", ErrInvalid)
	}
	if !containsKey(agent.KeySources(), s.KeySource) {
		return fmt.Errorf("%w: key source %q", ErrInvalid, s.KeySource)
	}
	if !s.DataSharing.Valid() {
		return fmt.Errorf("%w: data sharing %q", ErrInvalid, s.DataSharing)
	}
	if !containsState(agent.SessionStates(), s.State) {
		return fmt.Errorf("%w: state %q", ErrInvalid, s.State)
	}
	if s.State == agent.StateSkipped {
		if s.SkipReason == "" || !containsSkip(agent.SkipReasons(), s.SkipReason) {
			return fmt.Errorf("%w: a skipped session needs a skip reason", ErrInvalid)
		}
	} else if s.SkipReason != "" {
		return fmt.Errorf("%w: only a skipped session has a skip reason", ErrInvalid)
	}
	return nil
}

func containsKind(list []agent.SessionKind, k agent.SessionKind) bool {
	for _, v := range list {
		if v == k {
			return true
		}
	}
	return false
}

func containsKey(list []agent.KeySource, k agent.KeySource) bool {
	for _, v := range list {
		if v == k {
			return true
		}
	}
	return false
}

func containsSkip(list []agent.SkipReason, r agent.SkipReason) bool {
	for _, v := range list {
		if v == r {
			return true
		}
	}
	return false
}

func containsEventType(t agent.EventType) bool {
	for _, v := range agent.EventTypes() {
		if v == t {
			return true
		}
	}
	return false
}

// firstMessageOf returns the first message of a session from its events in
// sequence order. Only the first user event counts.
func firstMessageOf(evs []agent.Event) string {
	for _, e := range evs {
		if e.Type != agent.EventUser {
			continue
		}
		var p agent.UserPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return ""
		}
		return agent.TrimFirstMessage(p.Text)
	}
	return ""
}

// normalizeEvents checks the event types and payloads, and gives an empty
// payload the value {}.
func normalizeEvents(in []agent.EventInput) ([]agent.EventInput, error) {
	out := make([]agent.EventInput, 0, len(in))
	for _, e := range in {
		if !containsEventType(e.Type) {
			return nil, fmt.Errorf("%w: event type %q", ErrInvalid, e.Type)
		}
		payload := e.Payload
		if len(payload) == 0 {
			payload = []byte("{}")
		}
		if !jsonValid(payload) {
			return nil, fmt.Errorf("%w: event payload is not JSON", ErrInvalid)
		}
		out = append(out, agent.EventInput{Type: e.Type, Payload: payload})
	}
	return out, nil
}

// clampLimit returns the page size. Zero or less means 50, and the maximum is 200.
func clampLimit(n, def, ceiling int) int {
	if n <= 0 {
		return def
	}
	if n > ceiling {
		return ceiling
	}
	return n
}

// encodeCursor packs a sort time and an id into an opaque cursor.
func encodeCursor(t time.Time, id uuid.UUID) string {
	raw := t.UTC().Format(time.RFC3339Nano) + "|" + id.String()
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// decodeCursor reads a cursor made by encodeCursor. An empty cursor gives the
// zero values and no error.
func decodeCursor(c string) (time.Time, uuid.UUID, bool, error) {
	if c == "" {
		return time.Time{}, uuid.Nil, false, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, uuid.Nil, false, fmt.Errorf("%w: cursor", ErrInvalid)
	}
	parts := strings.SplitN(string(raw), "|", 2)
	if len(parts) != 2 {
		return time.Time{}, uuid.Nil, false, fmt.Errorf("%w: cursor", ErrInvalid)
	}
	t, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, uuid.Nil, false, fmt.Errorf("%w: cursor", ErrInvalid)
	}
	id, err := uuid.Parse(parts[1])
	if err != nil {
		return time.Time{}, uuid.Nil, false, fmt.Errorf("%w: cursor", ErrInvalid)
	}
	return t, id, true, nil
}

// startOfDay returns midnight UTC of the day of t.
func startOfDay(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}

// scopeValid reports whether a settings scope is global or user:<subject>.
func scopeValid(scope string) bool {
	if scope == agent.ScopeGlobal {
		return true
	}
	return strings.HasPrefix(scope, agent.UserScopePrefix) && len(scope) > len(agent.UserScopePrefix)
}

// validatePatch checks that a patch names fields of one scope only, and that
// a tenant is not both set and removed.
func validatePatch(scope string, p SettingsPatch) error {
	global := scope == agent.ScopeGlobal
	userSet := p.Enabled != nil || p.Provider != nil || p.Model != nil || p.DataSharing != nil
	globalSet := p.Paused != nil || p.TenantSet != nil || p.TenantRemove != nil
	if global && userSet {
		return fmt.Errorf("%w: a global scope takes global fields only", ErrInvalid)
	}
	if !global && globalSet {
		return fmt.Errorf("%w: a user scope takes user fields only", ErrInvalid)
	}
	if p.DataSharing != nil && !p.DataSharing.Valid() {
		return fmt.Errorf("%w: data sharing %q", ErrInvalid, *p.DataSharing)
	}
	if p.TenantSet != nil && !p.TenantSet.Level.Valid() {
		return fmt.Errorf("%w: tenant level %q", ErrInvalid, p.TenantSet.Level)
	}
	if p.TenantSet != nil && p.TenantRemove != nil && p.TenantSet.Tenant == *p.TenantRemove {
		return fmt.Errorf("%w: a tenant is both set and removed", ErrInvalid)
	}
	return nil
}

// validateApproval checks the fields a new approval must carry: an id, an expiry,
// and a target kind from the registry.
func validateApproval(a agent.Approval) error {
	if a.ID == uuid.Nil || a.ExpiresAt.IsZero() {
		return fmt.Errorf("%w: approval needs an id and an expiry", ErrInvalid)
	}
	if !containsTargetKind(a.TargetKind) {
		return fmt.Errorf("%w: target kind %q", ErrInvalid, a.TargetKind)
	}
	return nil
}

func containsTargetKind(k agent.TargetKind) bool {
	for _, v := range agent.TargetKinds() {
		if v == k {
			return true
		}
	}
	return false
}

// resolutionValid checks the states a resolution sets.
func resolutionValid(r Resolution) error {
	if r.State != agent.ApprovalApproved && r.State != agent.ApprovalDenied {
		return fmt.Errorf("%w: resolution state %q", ErrInvalid, r.State)
	}
	if r.End != "" && !endable(r.End) {
		return fmt.Errorf("%w: end state %q", ErrInvalid, r.End)
	}
	return nil
}

// leaseExpiredMessage and resumeLostMessage are the texts of the two
// lease-loss events.
const (
	leaseExpiredMessage = "the lease expired before the loop run ended"
	resumeLostMessage   = "the session lost its resume after the last approval. An approved tool may have run."
)

// doneEnd returns the done payload that ends a session without a stop reason.
func doneEnd(state agent.SessionState) agent.EventInput {
	ev, _ := agent.NewEvent(agent.EventDone, agent.DonePayload{State: state})
	return ev
}

// endedApprovalReason is the reason that a pending approval records when its
// session ends in state s.
func endedApprovalReason(s agent.SessionState) string {
	return "the session ended as " + string(s)
}

// deniedEvents returns one approval_resolved event per id, in order. Each
// event records the approval as denied by by.
func deniedEvents(ids []uuid.UUID, by string) ([]agent.EventInput, error) {
	out := make([]agent.EventInput, 0, len(ids))
	for _, id := range ids {
		ev, err := agent.NewEvent(agent.EventApprovalResolved, agent.ApprovalResolvedPayload{
			ApprovalID: id.String(), State: agent.ApprovalDenied, ResolvedBy: by,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, nil
}

// lostEvents returns the error and done events that end a lost session.
func lostEvents(msg string) []agent.EventInput {
	errEv, _ := agent.NewEvent(agent.EventError, agent.ErrorPayload{Code: agent.CodeLeaseLost, Message: msg})
	return []agent.EventInput{errEv, doneEnd(agent.StateFailed)}
}

// jsonValid reports whether b holds one JSON value.
func jsonValid(b []byte) bool {
	return json.Valid(b)
}
