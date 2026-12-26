// Package status computes the conditions of each AgentTask and writes them to its
// status. Only the replica that holds the status Lease of the agent runner runs
// it, so the status has one writer.
package status

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/grant"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
)

// Condition reasons that only the ticker writes.
const (
	reasonAccepted     = "Accepted"
	reasonSandboxReady = "Ready"
	reasonResolved     = "Resolved"
	reasonInvalidEntry = "InvalidEntry"
	reasonDisabled     = "Disabled"
	reasonKillSwitch   = "KillSwitch"
	reasonActive       = "Active"
)

const (
	// tickEvery is the periodic pass. A cache change also triggers a pass.
	tickEvery = 30 * time.Second
	// changeGap is the minimum time between the end of a pass and a pass that a
	// cache change triggers.
	changeGap = 5 * time.Second
	// lastRunScan is the number of the newest rows in which a pass looks for a run
	// of the present Tenant object.
	lastRunScan = 20
)

// Cache is the view of the AgentTask and Tenant objects that the ticker reads.
type Cache interface {
	Snapshot() accept.Input
	// Synced reports whether the view has listed each resource once.
	Synced() bool
	// Changed carries a signal after an object changes.
	Changed() <-chan struct{}
}

// Writer patches the status of one AgentTask.
type Writer interface {
	WriteStatus(ctx context.Context, t *v1alpha1.AgentTask, st v1alpha1.AgentTaskStatus) error
}

// Ticker computes and writes the status of each task. Tick is not safe for
// concurrent use.
type Ticker struct {
	Cache  Cache
	Writer Writer
	Store  store.Store
	// SandboxStatus answers whether a sandbox of a tenant can start now. The
	// reason is one CamelCase word. It can be empty when ready is true.
	SandboxStatus func(ctx context.Context, tenant string) (ready bool, reason, message string)
	Validate      validate.Options
	// Fence answers the run fence of a Tenant object from its creation time. The
	// caller sets activity.TenantFence, which this package must not import.
	Fence  func(created time.Time) time.Time
	Now    func() time.Time
	Logger *slog.Logger
}

// Run calls Tick at once, then every 30 seconds and after a cache change, until
// ctx ends.
func (t *Ticker) Run(ctx context.Context) {
	periodic := time.NewTicker(tickEvery)
	defer periodic.Stop()
	gap := time.NewTimer(0)
	defer gap.Stop()
	var changed <-chan struct{}
	pass := func() {
		if err := t.Tick(ctx); err != nil && ctx.Err() == nil && t.Logger != nil {
			t.Logger.Warn("agent task status pass", "error", err.Error())
		}
		// A change during the gap waits in the channel until the gap ends.
		changed = nil
		gap.Reset(changeGap)
	}
	pass()
	for {
		select {
		case <-ctx.Done():
			return
		case <-periodic.C:
			pass()
		case <-gap.C:
			changed = t.Cache.Changed()
		case <-changed:
			pass()
		}
	}
}

// Tick runs one pass. An error of one task does not stop the pass for the
// others. Tick writes nothing until the cache has synced, because a Tenant that
// is absent from a partial cache gives the reason TenantDeleted.
func (t *Ticker) Tick(ctx context.Context) error {
	if !t.Cache.Synced() {
		return nil
	}
	settings, err := t.Store.GetSettings(ctx, agent.ScopeGlobal)
	if err != nil {
		return fmt.Errorf("read settings: %w", err)
	}
	in := t.Cache.Snapshot()
	p := pass{
		ticker: t, settings: settings, now: t.Now(), verdicts: accept.Decide(in),
		in: in, sandbox: map[string]sandboxAnswer{},
	}
	var errs []error
	for i := range in.Tasks {
		if err := p.write(ctx, &in.Tasks[i]); err != nil {
			errs = append(errs, fmt.Errorf("task %s/%s: %w", in.Tasks[i].Namespace, in.Tasks[i].Name, err))
		}
	}
	return errors.Join(errs...)
}

// sandboxAnswer is one answer of SandboxStatus.
type sandboxAnswer struct {
	ready           bool
	reason, message string
}

// pass holds what one Tick reads once for all tasks.
type pass struct {
	ticker   *Ticker
	settings agent.Settings
	now      time.Time
	verdicts map[types.NamespacedName]accept.Verdict
	in       accept.Input
	sandbox  map[string]sandboxAnswer
}

// write computes the status of one task and writes it when it differs.
func (p *pass) write(ctx context.Context, t *v1alpha1.AgentTask) error {
	st, err := p.statusOf(ctx, t)
	if err != nil {
		return err
	}
	if sameStatus(t.Status, st) {
		return nil
	}
	if err := p.ticker.Writer.WriteStatus(ctx, t, st); err != nil {
		return fmt.Errorf("write status: %w", err)
	}
	return nil
}

func (p *pass) statusOf(ctx context.Context, t *v1alpha1.AgentTask) (v1alpha1.AgentTaskStatus, error) {
	verdict := p.verdicts[accept.KeyOf(t)]
	tenant := accept.TenantOf(p.in, t)
	st := v1alpha1.AgentTaskStatus{ObservedGeneration: t.Generation, BoundTenant: accept.BoundTenant(p.in, t)}
	add := func(typ string, ok bool, reason, message string) {
		c := metav1.Condition{
			Type: typ, Status: metav1.ConditionFalse, Reason: reason, Message: message,
			ObservedGeneration: t.Generation, LastTransitionTime: metav1.NewTime(p.now),
		}
		if ok {
			c.Status = metav1.ConditionTrue
		}
		for _, prev := range t.Status.Conditions {
			if prev.Type == typ && prev.Status == c.Status {
				c.LastTransitionTime = prev.LastTransitionTime
			}
		}
		st.Conditions = append(st.Conditions, c)
	}

	if verdict.Accepted {
		add(v1alpha1.AgentTaskCondAccepted, true, reasonAccepted, "the task is accepted")
	} else {
		add(v1alpha1.AgentTaskCondAccepted, false, verdict.Reason, verdict.Message)
	}
	problems := validate.Spec(&t.Spec, p.ticker.Validate)
	if len(problems) > 0 {
		add(v1alpha1.AgentTaskCondSpecValid, false, v1alpha1.AgentTaskReasonInvalid, problems[0].Field+": "+problems[0].Message)
	} else {
		add(v1alpha1.AgentTaskCondSpecValid, true, v1alpha1.AgentTaskReasonValid, "each field of the spec is valid")
	}
	sb := p.sandboxOf(ctx, t.Spec.TenantRef.Name)
	add(v1alpha1.AgentTaskCondSandboxReady, sb.ready, sb.reason, sb.message)
	if tenant != nil {
		// The Tenant can change after the task, so this is no fault of the spec.
		problems = append(problems, validate.Declarations(&t.Spec, tenant)...)
	}
	if problem, bad := reachProblem(problems); bad {
		add(v1alpha1.AgentTaskCondReachResolved, false, reasonInvalidEntry, problem.Field+": "+problem.Message)
	} else {
		add(v1alpha1.AgentTaskCondReachResolved, true, reasonResolved, "each reach entry and each env value is valid")
	}
	var tenantUID types.UID
	if tenant != nil {
		tenantUID = tenant.UID
	}
	granted, reason := grant.Effective(t, tenantUID, p.settings)
	add(v1alpha1.AgentTaskCondUnattendedAllowed,
		reason == v1alpha1.AgentTaskReasonGranted || reason == v1alpha1.AgentTaskReasonNotRequested,
		reason, unattendedMessage(t, granted, reason))
	switch {
	case !accept.Enabled(t):
		add(v1alpha1.AgentTaskCondPaused, true, reasonDisabled, "the task is disabled")
	case p.settings.Paused:
		add(v1alpha1.AgentTaskCondPaused, true, reasonKillSwitch, "the kill switch is on")
	default:
		add(v1alpha1.AgentTaskCondPaused, false, reasonActive, "the task is not paused")
	}

	if verdict.Accepted && accept.Enabled(t) {
		st.NextFire = nextFire(t, p.now)
	}
	if tenant == nil {
		return st, nil
	}
	page, err := p.ticker.Store.ListSessions(ctx, store.SessionQuery{
		// A late cache can start a run of an earlier Tenant object after the fence,
		// so the newest row is not always a run of the present object.
		Kind: agent.KindAgentTask, Principal: accept.Principal(t), Limit: lastRunScan,
		// The principal holds no UID, so a run of an earlier Tenant of the name matches it.
		Since: p.ticker.Fence(tenant.CreationTimestamp.Time),
	})
	if err != nil {
		return st, fmt.Errorf("read last run: %w", err)
	}
	for _, run := range page.Items {
		if !snapshot.RunOf(run, tenant) {
			continue
		}
		st.LastRun = &v1alpha1.AgentTaskLastRun{
			ID: run.ID.String(), Trigger: run.Trigger, State: string(run.State), At: metav1.NewTime(run.StartedAt),
		}
		break
	}
	return st, nil
}

// sandboxOf reads the sandbox status of a tenant once for each pass.
func (p *pass) sandboxOf(ctx context.Context, tenant string) sandboxAnswer {
	if a, ok := p.sandbox[tenant]; ok {
		return a
	}
	var a sandboxAnswer
	a.ready, a.reason, a.message = p.ticker.SandboxStatus(ctx, tenant)
	if a.ready && a.reason == "" {
		a.reason = reasonSandboxReady
	}
	p.sandbox[tenant] = a
	return a
}

// reachProblem returns the first problem of a reach entry or an env entry. A
// problem of another field does not concern the condition ReachResolved.
func reachProblem(problems []validate.Problem) (validate.Problem, bool) {
	for _, p := range problems {
		if strings.HasPrefix(p.Field, "reach[") || strings.HasPrefix(p.Field, "env[") {
			return p, true
		}
	}
	return validate.Problem{}, false
}

func unattendedMessage(t *v1alpha1.AgentTask, granted []string, reason string) string {
	switch reason {
	case v1alpha1.AgentTaskReasonNotRequested:
		return "the task requests no unattended write"
	case v1alpha1.AgentTaskReasonSpecChanged:
		return "NotGranted: the task or its Tenant object changed after the grant, so the grant has no effect"
	}
	return fmt.Sprintf("%d of %d requested values are granted", len(granted), len(t.Spec.Unattended))
}

// nextFire returns the earliest next fire time of the cron triggers of t, or
// nil. A trigger that does not parse gives no fire time.
func nextFire(t *v1alpha1.AgentTask, now time.Time) *metav1.Time {
	var next time.Time
	for _, tr := range t.Spec.Triggers {
		if tr.Type != v1alpha1.AgentTaskTriggerCron {
			continue
		}
		sched, _, err := validate.Cron(tr.Schedule, tr.TimeZone)
		if err != nil {
			continue
		}
		if at := sched.Next(now); !at.IsZero() && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	if next.IsZero() {
		return nil
	}
	return &metav1.Time{Time: next.UTC()}
}

// sameStatus reports whether two statuses hold the same facts. It compares no
// transition time, and it compares each time in seconds, as the API stores it.
func sameStatus(a, b v1alpha1.AgentTaskStatus) bool {
	sameCondition := func(x, y metav1.Condition) bool {
		return x.Type == y.Type && x.Status == y.Status && x.Reason == y.Reason && x.Message == y.Message &&
			x.ObservedGeneration == y.ObservedGeneration
	}
	if a.ObservedGeneration != b.ObservedGeneration || !slices.EqualFunc(a.Conditions, b.Conditions, sameCondition) {
		return false
	}
	return samePtr(a.BoundTenant, b.BoundTenant, func(x, y v1alpha1.AgentTaskBoundTenant) bool { return x == y }) &&
		samePtr(a.NextFire, b.NextFire, sameSecond) &&
		samePtr(a.LastRun, b.LastRun, func(x, y v1alpha1.AgentTaskLastRun) bool {
			return x.ID == y.ID && x.Trigger == y.Trigger && x.State == y.State && sameSecond(x.At, y.At)
		})
}

func sameSecond(x, y metav1.Time) bool { return x.Unix() == y.Unix() }

func samePtr[T any](a, b *T, same func(x, y T) bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return same(*a, *b)
}
