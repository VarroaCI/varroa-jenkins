// Package starts turns a start request into the session row of a run. It holds
// the start check and the durable consumer of the start stream.
package starts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
)

// Outcome reports what Create did with one request.
type Outcome string

// The outcomes.
const (
	// Created means that a running row exists.
	Created Outcome = "created"
	// Skipped means that a row in the state skipped exists.
	Skipped Outcome = "skipped"
	// Dropped means that no row was written.
	Dropped Outcome = "dropped"
	// Existing means that the row of an earlier ask of the same pipeline start exists.
	Existing Outcome = "existing"
	// Refused means that a pipeline start gets no row.
	Refused Outcome = "refused"
)

const (
	// keyWindow is the time in which a trigger key starts at most one run.
	keyWindow = 24 * time.Hour
	// InputItemKey is the input that names the item of a platform event. The
	// debounce compares it.
	InputItemKey = "item_key"
)

// ErrNotSynced means that the cache cannot decide now. The caller tries again.
var ErrNotSynced = errors.New("the agent task cache has not synced")

// Cache is the view of the AgentTask and Tenant objects.
type Cache interface {
	Snapshot() accept.Input
	Synced() bool
}

// Facts holds what the caller read before the lock.
type Facts struct {
	// Skip, when set, is the reason that the caller found to skip the run.
	Skip agent.SkipReason
	// Detail is a code that says more than Skip. The done event of the skipped run
	// holds it as its stop value.
	Detail string
	Forge  *snapshot.ForgeContext
	Fork   bool
	// Cause is the cause of a follow-up. A skipped row holds it too.
	Cause string
	// PullRequest is the number of a pull request of the workspace repository that the
	// request names, or 0.
	PullRequest int
	// Event is what started an automatic follow-up.
	Event *snapshot.FollowUpEvent
	// FollowUp is set when a record gives the task the right to change the pull request.
	FollowUp *FollowUp
	// Debounce, when set, drops the request when a run of the same trigger index
	// and the same InputItemKey started in this time.
	Debounce time.Duration
	// EventTime ends the debounce window when it is before the present time. A
	// request that comes again later then gets the answer of its first check.
	EventTime time.Time

	// sandboxReady is the answer that Create read before the lock.
	sandboxReady bool
}

// Creator writes the row of a start request.
type Creator struct {
	PG    *store.Postgres
	Cache Cache
	// ReadTenant reads one Tenant object from the API server, and never from Cache.
	// Creator.present says which start of a build decides on this read.
	ReadTenant func(ctx context.Context, name string) (*v1alpha1.Tenant, error)
	// Settings reads the global settings: the kill switch, the tenant levels,
	// and the grants. It runs under the lock and must use tx: a second connection
	// of the pool there can deadlock the pool.
	Settings func(ctx context.Context, tx pgx.Tx) (agent.Settings, error)
	// SandboxReady reports whether the sandbox of a tenant accepts a run. Create
	// calls it one time, before the lock.
	SandboxReady func(ctx context.Context, tenant string) (ready bool, reason string)
	Validate     validate.Options
	// Cluster is the core cluster. Each run is there.
	Cluster string
	Now     func() time.Time
	// Publish sends the content-free notice of a changed session. It may be nil.
	Publish func(subject string, data []byte) error
	Logger  *slog.Logger
}

// Create runs the start check. Two replicas cannot both start one trigger key,
// because the check and the insert run under one lock of the task.
func (c *Creator) Create(ctx context.Context, r startreq.StartRequest, f Facts) (agent.Session, Outcome, error) {
	if r.TenantUID == "" || r.TriggerKey == "" {
		return agent.Session{}, "", errors.New("a start request needs a Tenant UID and a trigger key")
	}
	if !c.Cache.Synced() {
		return agent.Session{}, "", ErrNotSynced
	}
	// A wait for the operator under the lock would hold a connection of the pool.
	f.sandboxReady, _ = c.SandboxReady(ctx, r.Tenant)
	var replaced []ended
	sess, events, created, err := c.PG.CreateUnderLock(ctx, "agenttask:"+r.Namespace+"/"+r.Name,
		func(ctx context.Context, tx pgx.Tx) (agent.Session, []agent.EventInput, bool, error) {
			// The settings are read under the lock, so a wait for the lock does
			// not apply a kill switch that changed in the meantime.
			settings, err := c.Settings(ctx, tx)
			if err != nil {
				return agent.Session{}, nil, false, fmt.Errorf("read settings: %w", err)
			}
			s, in, ok, gone, err := c.decide(ctx, tx, r, f, settings)
			replaced = gone
			return s, in, ok, err
		})
	if err != nil {
		return agent.Session{}, "", err
	}
	for _, e := range replaced {
		c.notify(e.session, e.seq)
	}
	if !created {
		return agent.Session{}, Dropped, nil
	}
	c.notify(sess, len(events))
	if sess.State == agent.StateSkipped {
		return sess, Skipped, nil
	}
	return sess, Created, nil
}

// ended is a run that a new run replaced.
type ended struct {
	session agent.Session
	seq     int
}

// decide applies the checks in the order of the spec. It answers false when no
// row is written.
func (c *Creator) decide(ctx context.Context, tx pgx.Tx, r startreq.StartRequest, f Facts, settings agent.Settings) (agent.Session, []agent.EventInput, bool, []ended, error) {
	fail := func(err error) (agent.Session, []agent.EventInput, bool, []ended, error) {
		return agent.Session{}, nil, false, nil, err
	}
	// The time and the objects are read under the lock, so a wait for the lock
	// does not give the row an old state.
	now := c.Now().UTC()
	in := c.Cache.Snapshot()
	t, tenant := present(in, r)
	if t == nil || tenant.UID != r.TenantUID {
		return fail(nil)
	}
	principal := accept.Principal(t)
	if n, err := count(ctx, tx, `principal = $1 AND started_at >= $2 AND context->'trigger'->>'key' = $3`,
		principal, now.Add(-keyWindow), r.TriggerKey); err != nil || n > 0 {
		return fail(err)
	}
	if f.Debounce > 0 {
		end := now
		if !f.EventTime.IsZero() && f.EventTime.Before(now) {
			end = f.EventTime.UTC()
		}
		if n, err := count(ctx, tx,
			`principal = $1 AND started_at >= $2 AND context->'trigger'->>'type' = $3
			 AND context->'trigger'->>'index' = $4 AND context->'inputs'->>'`+InputItemKey+`' = $5`,
			principal, end.Add(-f.Debounce), r.TriggerType, fmt.Sprint(r.TriggerIndex), fmt.Sprint(r.Inputs[InputItemKey])); err != nil || n > 0 {
			return fail(err)
		}
	}

	snap := snapshot.From(t, tenant, r, settings, c.Validate, c.Cluster, now)
	snap.Forge, snap.Fork, snap.Cause = f.Forge, f.Fork, f.Cause
	snap.Event = f.Event
	skip, replaced, err := c.limit(ctx, tx, t, principal, &snap, f, settings, now)
	if errors.Is(err, errDrop) {
		return fail(nil)
	}
	if err != nil {
		return fail(err)
	}
	if skip != "" {
		snap.PullRequest = nil
	}
	stop := ""
	if skip == f.Skip {
		stop = f.Detail
	}
	s, events, err := newRow(snap, principal, f.PullRequest, skip, stop, now)
	if err != nil {
		return fail(err)
	}
	return s, events, true, replaced, nil
}

// newRow builds the row of a run and its first events. With a skip reason, the row is
// skipped, and stop is the stop value of its done event.
func newRow(snap snapshot.Snapshot, principal string, number int, skip agent.SkipReason, stop string, now time.Time) (agent.Session, []agent.EventInput, error) {
	values, err := snap.Context()
	if err != nil {
		return agent.Session{}, nil, err
	}
	if snap.PullRequest != nil {
		values[agent.CtxReport] = map[string]any{agent.ReportPullRequestURL: snap.PullRequest.URL}
	}
	id, err := uuid.NewV7()
	if err != nil {
		return agent.Session{}, nil, fmt.Errorf("new session id: %w", err)
	}
	s := agent.Session{
		ID: id, Kind: agent.KindAgentTask, Principal: principal, Tenant: snap.Tenant, Cluster: snap.Cluster,
		Trigger: snap.Trigger.Type, Model: snap.Model, KeySource: agent.KeySourceTenant,
		DataSharing: agent.DataSharing(snap.DataSharing), Context: values,
		State: agent.StateRunning, StartedAt: now,
	}
	if number > 0 {
		s.PullRequest = &number
	}
	if skip == "" {
		return s, nil, nil
	}
	s.State, s.SkipReason = agent.StateSkipped, skip
	done, err := agent.NewEvent(agent.EventDone, agent.DonePayload{State: agent.StateSkipped, Stop: stop})
	if err != nil {
		return agent.Session{}, nil, err
	}
	return s, []agent.EventInput{done}, nil
}

// limit returns the reason to skip the run, or the runs that it replaced. It writes the
// record of a follow-up into snap.
func (c *Creator) limit(ctx context.Context, tx pgx.Tx, t *v1alpha1.AgentTask, principal string, snap *snapshot.Snapshot, f Facts, settings agent.Settings, now time.Time) (agent.SkipReason, []ended, error) {
	if settings.Paused {
		return agent.SkipKillSwitch, nil, nil
	}
	if f.Skip != "" {
		return f.Skip, nil, nil
	}
	if f.FollowUp != nil {
		rec, reason, err := c.checkFollowUp(ctx, tx, t, snap.TenantUID, f.PullRequest, f.Cause, *f.FollowUp)
		if err != nil || reason != "" {
			return reason, nil, err
		}
		snap.PullRequest = rec
	}
	return c.capacity(ctx, tx, principal, snap.Limits, snap.Tenant, f.sandboxReady || f.Cause == agent.CauseUpdate, now)
}

// capacity applies the runs of the day, the state of the sandbox, and the concurrency. A
// clean update needs no sandbox, so its caller gives ready.
func (c *Creator) capacity(ctx context.Context, tx pgx.Tx, principal string, limits v1alpha1.AgentTaskLimits, tenant string, ready bool, now time.Time) (agent.SkipReason, []ended, error) {
	today, err := count(ctx, tx, `principal = $1 AND started_at >= $2 AND state <> 'skipped'`,
		principal, now.Truncate(24*time.Hour))
	if err != nil {
		return "", nil, err
	}
	if today >= int(limits.RunsPerDay) {
		return agent.SkipRunsDay, nil, nil
	}
	if !ready {
		return agent.SkipSandboxUnavailable, nil, nil
	}
	running, err := runningIDs(ctx, tx, principal)
	if err != nil {
		return "", nil, err
	}
	over := len(running) - int(limits.Concurrency) + 1
	if over <= 0 {
		return "", nil, nil
	}
	if limits.ConcurrencyPolicy != v1alpha1.AgentTaskConcurrencyReplace {
		return agent.SkipConcurrency, nil, nil
	}
	done, err := agent.NewEvent(agent.EventDone, agent.DonePayload{State: agent.StateCancelled})
	if err != nil {
		return "", nil, err
	}
	// More than one run ends only after an edit made the limit lower.
	var out []ended
	for _, id := range running[:over] {
		evs, err := c.PG.EndSessionTx(ctx, tx, id, store.EndInput{
			From: []agent.SessionState{agent.StateRunning}, By: principal,
			State: agent.StateCancelled, Events: []agent.EventInput{done},
		})
		if err != nil {
			return "", nil, fmt.Errorf("replace run %s: %w", id, err)
		}
		seq := 0
		if len(evs) > 0 {
			seq = evs[len(evs)-1].Seq
		}
		out = append(out, ended{seq: seq, session: agent.Session{
			ID: id, Kind: agent.KindAgentTask, State: agent.StateCancelled, Cluster: c.Cluster, Tenant: tenant,
		}})
	}
	return "", out, nil
}

func (c *Creator) notify(s agent.Session, seq int) {
	if c.Publish == nil {
		return
	}
	if err := store.PublishNotice(c.Publish, s, seq); err != nil {
		c.logger().Warn("agent task notice", "error", err.Error())
	}
}

func (c *Creator) logger() *slog.Logger {
	if c.Logger == nil {
		return slog.Default()
	}
	return c.Logger
}

// present returns the accepted, enabled task of r and its Tenant, or nil.
func present(in accept.Input, r startreq.StartRequest) (*v1alpha1.AgentTask, *v1alpha1.Tenant) {
	t, ok := accept.Resolve(in, r.Tenant, r.Name)
	if !ok || t.Namespace != r.Namespace || !accept.Enabled(t) {
		return nil, nil
	}
	tenant := accept.TenantOf(in, t)
	if tenant == nil {
		return nil, nil
	}
	return t, tenant
}

// runningIDs returns the running rows of a principal, oldest first, and locks
// them, so a run that ends at the same time does not count.
func runningIDs(ctx context.Context, tx pgx.Tx, principal string) ([]uuid.UUID, error) {
	rows, err := tx.Query(ctx, `SELECT id FROM varroa.agent_sessions
		WHERE principal = $1 AND state = 'running' ORDER BY started_at, id FOR UPDATE`, principal)
	if err != nil {
		return nil, fmt.Errorf("read running runs: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, fmt.Errorf("read running runs: %w", err)
	}
	return ids, nil
}

// count counts the rows of agent_sessions that match where.
func count(ctx context.Context, tx pgx.Tx, where string, args ...any) (int, error) {
	var n int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM varroa.agent_sessions WHERE "+where, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("count runs: %w", err)
	}
	return n, nil
}
