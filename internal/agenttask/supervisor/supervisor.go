// Package supervisor owns each run of an agent task from its row to its end. The
// row is the authority: an end writes the row first, and the stop of the sandbox
// follows it. No other package sends a stop.
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/sandboxapi"
	v2 "github.com/varroaci/varroa-jenkins/internal/agent/sandbox/v2"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
)

const (
	tickEvery = 10 * time.Second
	// leaseFor is longer than two missed renewals.
	leaseFor   = 45 * time.Second
	renewEvery = 15 * time.Second

	// startWindow ends the new start attempts of a run.
	startWindow = 10 * time.Minute
	// checkAfter and lostAfter count from the start or the last report.
	checkAfter = 90 * time.Second
	lostAfter  = 5 * time.Minute
	// finishWindow bounds the repeats of a finish that answers an error.
	finishWindow = 15 * time.Minute
	// cacheGrace is the time in which a new run can be ahead of the informer.
	cacheGrace = 30 * time.Second

	runsPerTick = 500
	// parallel bounds the rows of one tick that wait for the operator.
	parallel = 16
	// waitingStarts bounds the starts that one tick sends for the runs that wait
	// for a worker. The operator makes several calls for each start.
	waitingStarts = 16
	// messageMax bounds the text of an error event in runes.
	messageMax = 1024

	deadlineText = "the run reached its deadline"
)

// Store is the part of the session store that the supervisor uses.
type Store interface {
	GetSession(ctx context.Context, id uuid.UUID) (agent.Session, error)
	EndSession(ctx context.Context, id uuid.UUID, in store.EndInput) ([]agent.Event, error)
	TaskRuns(ctx context.Context, q store.TaskRunQuery) ([]agent.Session, error)
	TakeExpiredLease(ctx context.Context, id uuid.UUID, owner string, now, until time.Time) (bool, error)
	MarkOnce(ctx context.Context, id uuid.UUID, key string, events ...agent.EventInput) (first bool, err error)
	MarkTaskStarted(ctx context.Context, id uuid.UUID, owner, baseCommit string) (marked, ended bool, err error)
	SetTaskContext(ctx context.Context, id uuid.UUID, path []string, value any) error
	SetPullRequest(ctx context.Context, id uuid.UUID, rec agent.PullRequest) error
	UpdateConflict(ctx context.Context, id uuid.UUID, at time.Time) (store.TaskOutcome, error)
	Events(ctx context.Context, id uuid.UUID, after, limit int) ([]agent.Event, error)
	BeginPush(ctx context.Context, id uuid.UUID) (bool, error)
	CreateTaskApproval(ctx context.Context, id uuid.UUID, a agent.Approval, requested agent.EventInput) (store.TaskOutcome, error)
	WaitingTaskRuns(ctx context.Context, limit int) ([]agent.Session, error)
	ListApprovals(ctx context.Context, q store.ApprovalQuery) (store.ApprovalPage, error)
	ResolveApproval(ctx context.Context, id uuid.UUID, r store.Resolution) (store.ResolveResult, error)
}

// Relay sends the sandbox verbs to the operator.
type Relay interface {
	Start(ctx context.Context, cluster string, req sandboxapi.StartRequest) (sandboxapi.StartReply, error)
	Get(ctx context.Context, cluster string, req sandboxapi.GetRequest) (sandboxapi.GetReply, error)
	Stop(ctx context.Context, cluster string, req sandboxapi.StopRequest) (sandboxapi.StopReply, error)
}

// Cache is the cached view of the AgentTask and Tenant objects.
type Cache interface {
	Snapshot() accept.Input
	Synced() bool
}

// Supervisor visits the runs whose lease its replica can hold.
type Supervisor struct {
	Store    Store
	Relay    Relay
	Cache    Cache
	Settings func(ctx context.Context) (agent.Settings, error)
	// Owner is the lease owner name of the replica.
	Owner   string
	Cluster string
	Now     func() time.Time
	// Forge and ApprovalExpiry serve FinishPullRequest.
	Forge          ForgeRelay
	ApprovalExpiry func() time.Duration
	// Finish does the work of a run that ended with the exit code 0. It answers
	// handled when it moved the row itself. Nil completes the run.
	Finish func(ctx context.Context, sess agent.Session, snap snapshot.Snapshot) (handled bool, err error)
	Logger *slog.Logger

	// renew replaces renewEvery in a test.
	renew time.Duration
	// waitingAt is the time of the last visit of the waiting runs. Only Tick uses it.
	waitingAt time.Time

	mu sync.Mutex
	// busy holds the runs with a start or a finish in flight in this replica.
	busy map[uuid.UUID]bool
	// unknown holds the runs of a newer version that this replica logged.
	unknown map[uuid.UUID]bool
	wg      sync.WaitGroup
}

// Run visits the runs every 10 seconds until ctx ends.
func (s *Supervisor) Run(ctx context.Context) {
	t := time.NewTicker(tickEvery)
	defer t.Stop()
	defer s.wg.Wait()
	for {
		s.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick visits each run one time.
func (s *Supervisor) Tick(ctx context.Context) {
	rows, err := s.Store.TaskRuns(ctx, store.TaskRunQuery{Owner: s.Owner, Now: s.Now(), Limit: runsPerTick})
	if err != nil {
		s.warn(ctx, "list the agent task runs", uuid.Nil, err)
		return
	}
	waiting := s.Now().Sub(s.waitingAt) >= waitingEvery
	if len(rows) == 0 && !waiting {
		return
	}
	// A partial cache shows each task as deleted, so only the stop of an ended
	// run can go on without it.
	var world *view
	if s.Cache.Synced() {
		settings, err := s.Settings(ctx)
		if err != nil {
			s.warn(ctx, "read the settings of the agent tasks", uuid.Nil, err)
		} else {
			world = newView(s.Cache.Snapshot(), settings.Paused)
			world.retry = s.waitingRuns(rows)
		}
	}
	if waiting && world != nil {
		s.waitingAt = s.Now()
		s.denyOrphans(ctx, world)
	}
	var g errgroup.Group
	g.SetLimit(parallel)
	for _, row := range rows {
		if s.isBusy(row.ID) {
			continue
		}
		g.Go(func() error {
			if row.State != agent.StateRunning {
				s.stop(ctx, row)
			} else if world != nil && !s.leaveUnknown(ctx, row) {
				s.visit(ctx, row.ID, world)
			}
			return nil
		})
	}
	_ = g.Wait()
}

// leaveUnknown handles a running run that a newer version wrote. It answers false
// for each run that this version knows. The run gets no lease before its deadline,
// so a newer replica can take it. After the deadline no work is left, and the run
// ends as each other run does.
func (s *Supervisor) leaveUnknown(ctx context.Context, sess agent.Session) bool {
	unknown := snapshot.Known(sess)
	if unknown == nil {
		return false
	}
	snap, err := snapshot.Read(sess)
	if err != nil {
		return false
	}
	if s.firstUnknown(sess.ID) {
		s.warn(ctx, "leave the run to a newer version", sess.ID, unknown)
	}
	if !s.Now().After(snap.Deadline) {
		return true
	}
	held, err := s.lease(ctx, sess.ID)
	if err != nil {
		s.warn(ctx, "take the lease of the run", sess.ID, err)
	}
	if held {
		s.end(ctx, sess, agent.StateFailed, agent.CodeDeadline, deadlineText)
	}
	return true
}

func (s *Supervisor) firstUnknown(id uuid.UUID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unknown[id] {
		return false
	}
	if s.unknown == nil {
		s.unknown = map[uuid.UUID]bool{}
	}
	s.unknown[id] = true
	return true
}

// view is what one tick knows about the objects and the kill switch.
type view struct {
	tasks   map[string]bool
	tenants map[string]string
	paused  bool
	// retry holds the waiting runs that can send a start in this tick.
	retry map[uuid.UUID]bool
}

func newView(in accept.Input, paused bool) *view {
	v := &view{tasks: map[string]bool{}, tenants: map[string]string{}, paused: paused}
	for i := range in.Tasks {
		v.tasks[string(in.Tasks[i].UID)] = true
	}
	for i := range in.Tenants {
		v.tenants[in.Tenants[i].Name] = string(in.Tenants[i].UID)
	}
	return v
}

// waitingRuns selects the runs that wait for a worker and that can send a start
// in this tick. The random order gives each of them the same chance.
func (s *Supervisor) waitingRuns(rows []agent.Session) map[uuid.UUID]bool {
	var ids []uuid.UUID
	for _, row := range rows {
		if row.State == agent.StateRunning && row.TaskReport().WaitsForWorker() && !s.isBusy(row.ID) {
			ids = append(ids, row.ID)
		}
	}
	rand.Shuffle(len(ids), func(i, j int) { ids[i], ids[j] = ids[j], ids[i] })
	out := make(map[uuid.UUID]bool, waitingStarts)
	for _, id := range ids[:min(len(ids), waitingStarts)] {
		out[id] = true
	}
	return out
}

// holds reports whether the task object and the Tenant object of a run exist. A
// new Tenant object of the same name does not count.
func (v *view) holds(snap snapshot.Snapshot) bool {
	return v.tasks[string(snap.Task.UID)] && v.sameTenant(snap)
}

func (v *view) sameTenant(snap snapshot.Snapshot) bool {
	return snap.TenantUID != "" && v.tenants[snap.Tenant] == string(snap.TenantUID)
}

// visit applies the first rule that matches one running run.
func (s *Supervisor) visit(ctx context.Context, id uuid.UUID, world *view) {
	if held, err := s.lease(ctx, id); err != nil || !held {
		if err != nil {
			s.warn(ctx, "take the lease of the run", id, err)
		}
		return
	}
	// The list is older than the lease, and a report can be in between.
	sess, err := s.Store.GetSession(ctx, id)
	if err != nil {
		s.warn(ctx, "read the run", id, err)
		return
	}
	if sess.State != agent.StateRunning {
		return
	}
	now := s.Now()
	snap, err := snapshot.Read(sess)
	if err != nil {
		s.warn(ctx, "the run has no valid snapshot", id, err)
		s.end(ctx, sess, agent.StateCancelled, "", "")
		return
	}
	if !world.holds(snap) {
		if now.Sub(sess.StartedAt) >= cacheGrace {
			s.end(ctx, sess, agent.StateCancelled, "", "")
		}
		return
	}
	if world.paused {
		s.end(ctx, sess, agent.StateCancelled, "", "")
		return
	}
	report := sess.TaskReport()
	started, waited := report.StartedAt, ""
	if report.WaitsForWorker() {
		waited = "; the run waited for a free worker"
	}
	switch {
	case started == nil && snap.Cause == agent.CauseUpdate && snap.PullRequest != nil:
		// An update has no command, so the deadline does not end it.
		last := now.Sub(sess.StartedAt) > startWindow
		s.inFlight(ctx, sess, true, func(ctx context.Context) { s.update(ctx, sess, snap, last) })
	case started == nil && now.After(snap.Deadline):
		s.end(ctx, sess, agent.StateFailed, agent.CodeDeadline, deadlineText+waited)
	case started == nil && now.Sub(sess.StartedAt) > startWindow:
		s.end(ctx, sess, agent.StateFailed, agent.CodeStartFailed, "the sandbox did not start in 10 minutes"+waited)
	case report.WaitsForWorker() && !world.retry[id]:
		// A later tick sends the start.
	case started == nil:
		s.inFlight(ctx, sess, false, func(ctx context.Context) { s.start(ctx, sess, snap) })
	case sess.ExitCode != nil && *sess.ExitCode != 0:
		s.end(ctx, sess, agent.StateFailed, agent.CodeExitNonzero, fmt.Sprintf("the command ended with the exit code %d", *sess.ExitCode))
	case sess.ExitCode != nil && s.Finish == nil:
		s.end(ctx, sess, agent.StateCompleted, "", "")
	case sess.ExitCode != nil:
		s.inFlight(ctx, sess, true, func(ctx context.Context) { s.finish(ctx, sess, snap) })
	case now.After(snap.Deadline):
		s.end(ctx, sess, agent.StateFailed, agent.CodeDeadline, deadlineText)
	default:
		s.checkReports(ctx, sess, now.Sub(lastSign(*started, sess.ReportedAt)))
	}
}

// lastSign returns the later one of the start and the last report.
func lastSign(started time.Time, reported *time.Time) time.Time {
	if reported != nil && reported.After(started) {
		return *reported
	}
	return started
}

// checkReports ends a run whose sandbox is silent.
func (s *Supervisor) checkReports(ctx context.Context, sess agent.Session, silent time.Duration) {
	if silent > lostAfter {
		s.end(ctx, sess, agent.StateFailed, agent.CodeSandboxLost, "the sandbox sent no report for 5 minutes")
		return
	}
	if silent <= checkAfter {
		return
	}
	reply, err := s.Relay.Get(ctx, s.Cluster, sandboxapi.GetRequest{Tenant: sess.Tenant, RunID: sess.ID.String()})
	if err == nil && !reply.OK {
		err = replyError(reply.Code, reply.Error)
	}
	if err != nil {
		s.warn(ctx, "read the sandbox of the run", sess.ID, err)
		return
	}
	message := ""
	switch reply.Phase {
	case string(v2.PhaseGone):
		message = "the sandbox is gone"
	case string(v2.PhaseCrashed):
		message = "the sandbox crashed"
	default:
		return
	}
	if reply.Message != "" {
		message += ": " + reply.Message
	}
	// The exit report can arrive while the answer is on its way.
	fresh, err := s.Store.GetSession(ctx, sess.ID)
	if err != nil || fresh.ExitCode != nil {
		return
	}
	s.end(ctx, sess, agent.StateFailed, agent.CodeSandboxLost, message)
}

// start starts the sandbox of a run. The operator starts at most one sandbox for
// a run, so each unclear answer leaves the row for a later tick.
func (s *Supervisor) start(ctx context.Context, sess agent.Session, snap snapshot.Snapshot) {
	reply, err := s.Relay.Start(ctx, s.Cluster, StartRequest(sess, snap))
	if err == nil && !reply.OK && reply.Code == sandboxapi.CodeUnavailable {
		err = replyError(reply.Code, reply.Error)
	}
	if err != nil {
		s.warn(ctx, "start the sandbox of the run", sess.ID, err)
		return
	}
	if !reply.OK && reply.Code == sandboxapi.CodeNoWorker {
		s.waitForWorker(ctx, sess)
		return
	}
	if !reply.OK {
		s.end(ctx, sess, agent.StateFailed, agent.CodeStartFailed, reply.Error)
		return
	}
	_, ended, err := s.Store.MarkTaskStarted(ctx, sess.ID, s.Owner, reply.BaseCommit)
	if err != nil {
		s.warn(ctx, "record the start of the run", sess.ID, err)
		return
	}
	if ended {
		if err := s.stopSandbox(ctx, sess); err != nil {
			s.warn(ctx, "stop the sandbox of an ended run", sess.ID, err)
		}
	}
}

// waitForWorker records one time that a run waits for a free worker. After a
// store error, the next start that finds no worker records it.
func (s *Supervisor) waitForWorker(ctx context.Context, sess agent.Session) {
	if sess.TaskReport().Waiting {
		return
	}
	ev, err := agent.NewEvent(agent.EventTaskStatus, agent.TaskStatusPayload{
		Phase: agent.PhaseWaiting, Message: "no worker is free, so the run waits",
	})
	if err != nil {
		s.warn(ctx, "record the wait of the run", sess.ID, err)
		return
	}
	first, err := s.Store.MarkOnce(ctx, sess.ID, agent.ReportWaiting, ev)
	// A conflict means that the run ended during the start.
	if err != nil && !errors.Is(err, store.ErrConflict) {
		s.warn(ctx, "record the wait of the run", sess.ID, err)
	}
	if first {
		s.Logger.Info("agent task run waits for a worker", "run", sess.ID, "tenant", sess.Tenant)
	}
}

// finish does the work of a run that ended with the exit code 0.
func (s *Supervisor) finish(ctx context.Context, sess agent.Session, snap snapshot.Snapshot) {
	handled, err := s.Finish(ctx, sess, snap)
	switch {
	case err != nil && ctx.Err() == nil && sess.ReportedAt != nil && s.Now().Sub(*sess.ReportedAt) > finishWindow:
		code := agent.CodeFinishFailed
		if errors.Is(err, errForge) {
			code = agent.CodeForgeFailed
		}
		s.end(ctx, sess, agent.StateFailed, code, err.Error())
	case err != nil:
		s.warn(ctx, "finish the run", sess.ID, err)
	case !handled:
		s.end(ctx, sess, agent.StateCompleted, "", "")
	}
}

// StartRequest builds the start request of a run from its snapshot. It holds the
// name of each reach Secret or declaration, and never a key or a value.
func StartRequest(sess agent.Session, snap snapshot.Snapshot) sandboxapi.StartRequest {
	req := sandboxapi.StartRequest{
		Tenant: snap.Tenant, TenantUID: snap.TenantUID, RunID: sess.ID.String(),
		Image: snap.Image, Command: snap.Command,
		CPUMillis: snap.Limits.CPU.MilliValue(), MemoryBytes: snap.Limits.Memory.Value(),
		Deadline: snap.Deadline, Fork: snap.Fork,
	}
	if len(snap.Env) > 0 {
		req.Env = make(map[string]string, len(snap.Env))
		for _, e := range snap.Env {
			req.Env[e.Name] = e.Value
		}
	}
	if snap.Workspace != nil {
		req.Workspace = &sandboxapi.Workspace{Repository: snap.Workspace.Repository, Ref: snap.Workspace.Ref}
		if head, _, ok := snap.PullRequestHead(); ok {
			req.Workspace.Ref = head
		} else if snap.Build != nil {
			req.Workspace.Ref, req.Workspace.Commit = snap.Build.Ref, snap.Build.Commit
		}
	}
	for _, r := range snap.Reach {
		req.Reach = append(req.Reach, reachOf(r))
	}
	return req
}

func reachOf(r v1alpha1.AgentTaskReach) sandboxapi.Reach {
	out := sandboxapi.Reach{Host: r.Host, Port: int(r.Port), Scheme: r.Scheme, Passthrough: r.Passthrough, AllowForks: r.AllowForks}
	if c := r.Credential; c != nil {
		out.Declaration, out.Header = c.EngineCredential, c.Header
		if c.SecretRef != nil {
			out.SecretName = c.SecretRef.Name
		}
		if c.Prefix != nil {
			out.Prefix = *c.Prefix
		}
	}
	return out
}

// end writes the end of a run, and then stops its sandbox. A refused write sends
// no stop, because another replica can own a live sandbox of the run.
func (s *Supervisor) end(ctx context.Context, sess agent.Session, state agent.SessionState, code agent.ErrorCode, message string) {
	var events []agent.EventInput
	if code != "" {
		ev, err := agent.NewEvent(agent.EventError, agent.ErrorPayload{Code: code, Message: cleanMessage(message)})
		if err != nil {
			s.warn(ctx, "end the run", sess.ID, err)
			return
		}
		events = append(events, ev)
	}
	s.endWith(ctx, sess, state, code, events)
}

// endWith is end with the events that go before the done event.
func (s *Supervisor) endWith(ctx context.Context, sess agent.Session, state agent.SessionState, code agent.ErrorCode, events []agent.EventInput) {
	done, err := agent.NewEvent(agent.EventDone, agent.DonePayload{State: state})
	if err != nil {
		s.warn(ctx, "end the run", sess.ID, err)
		return
	}
	if _, err := s.Store.EndSession(ctx, sess.ID, store.EndInput{
		From: []agent.SessionState{agent.StateRunning}, LeaseOwner: s.Owner, State: state, Events: append(events, done),
		// A cancel that waited for the push takes effect here.
		ApplyCancel: state == agent.StateCancelled,
	}); err != nil {
		if !errors.Is(err, store.ErrConflict) {
			s.warn(ctx, "end the run", sess.ID, err)
		}
		return
	}
	s.Logger.Info("agent task run ended", "run", sess.ID, "tenant", sess.Tenant, "state", state, "code", code)
	s.stop(ctx, sess)
}

// stop stops the sandbox of an ended run and records it. After an error the row
// stays without the mark, so a later tick of any replica tries again.
func (s *Supervisor) stop(ctx context.Context, sess agent.Session) {
	err := s.stopSandbox(ctx, sess)
	if err == nil {
		err = s.Store.SetTaskContext(ctx, sess.ID, []string{agent.CtxReport, agent.ReportStopped}, true)
	}
	if err != nil {
		s.warn(ctx, "stop the sandbox of the run", sess.ID, err)
	}
}

func (s *Supervisor) stopSandbox(ctx context.Context, sess agent.Session) error {
	reply, err := s.Relay.Stop(ctx, s.Cluster, sandboxapi.StopRequest{Tenant: sess.Tenant, RunID: sess.ID.String()})
	if err == nil && !reply.OK {
		err = replyError(reply.Code, reply.Error)
	}
	return err
}

// lease takes or renews the lease of a run.
func (s *Supervisor) lease(ctx context.Context, id uuid.UUID) (bool, error) {
	now := s.Now()
	return s.Store.TakeExpiredLease(ctx, id, s.Owner, now, now.Add(leaseFor))
}

// inFlight runs work for a run outside the tick, and renews the lease while it
// runs. With needsLease a failed renewal ends the context of the work. A start
// needs none, because MarkTaskStarted checks the lease and the state.
func (s *Supervisor) inFlight(ctx context.Context, sess agent.Session, needsLease bool, work func(context.Context)) {
	if !s.claim(sess.ID) {
		return
	}
	s.wg.Go(func() {
		defer s.release(sess.ID)
		ctx, cancel := context.WithCancel(ctx)
		renewed := make(chan struct{})
		go func() {
			defer close(renewed)
			s.keepLease(ctx, sess.ID, needsLease)
			if needsLease {
				cancel()
			}
		}()
		work(ctx)
		cancel()
		<-renewed
	})
}

// keepLease renews the lease of a run until ctx ends or the lease is lost. When
// strict is false, it tries again after a store error.
func (s *Supervisor) keepLease(ctx context.Context, id uuid.UUID, strict bool) {
	every := s.renew
	if every == 0 {
		every = renewEvery
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			held, err := s.lease(ctx, id)
			if err != nil {
				s.warn(ctx, "renew the lease of the run", id, err)
			}
			if err != nil && strict || err == nil && !held {
				return
			}
		}
	}
}

func (s *Supervisor) isBusy(id uuid.UUID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.busy[id]
}

func (s *Supervisor) claim(id uuid.UUID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy[id] {
		return false
	}
	if s.busy == nil {
		s.busy = map[uuid.UUID]bool{}
	}
	s.busy[id] = true
	return true
}

func (s *Supervisor) release(id uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.busy, id)
}

// warn logs a step that a later tick repeats.
func (s *Supervisor) warn(ctx context.Context, step string, id uuid.UUID, err error) {
	if ctx.Err() == nil {
		s.Logger.Warn("agent task supervisor", "step", step, "run", id, "error", err)
	}
}

func replyError(code, message string) error { return fmt.Errorf("%s: %s", code, message) }

// cleanMessage bounds the text of an error event. The store refuses a NUL
// character, and a refused end would repeat forever.
func cleanMessage(text string) string {
	text = strings.ReplaceAll(strings.ToValidUTF8(text, "\uFFFD"), "\x00", "\uFFFD")
	if r := []rune(text); len(r) > messageMax {
		return string(r[:messageMax-1]) + "…"
	}
	return text
}
