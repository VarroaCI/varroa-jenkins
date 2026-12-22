// Package cron publishes one start request for each fire time of the cron
// triggers. It runs in the replica that holds the status Lease.
package cron

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
)

const (
	tickEvery = 10 * time.Second
	// catchUp is how far the first window goes back after an election.
	catchUp = 10 * time.Minute
	// publishTimeout bounds the wait for one acknowledgement.
	publishTimeout = 5 * time.Second
)

// Cache is the view of the AgentTask and Tenant objects.
type Cache interface {
	Snapshot() accept.Input
	Synced() bool
}

// Ticker publishes the start requests of the cron triggers.
type Ticker struct {
	Cache   Cache
	Publish func(ctx context.Context, r startreq.StartRequest) error
	Now     func() time.Time
	Logger  *slog.Logger
}

// window is the open time range of the next pass. After an election only the
// newest fire time of each trigger is in it.
type window struct {
	last  time.Time
	first bool
}

// Run ticks until ctx ends.
func (t *Ticker) Run(ctx context.Context) {
	w := window{last: t.Now().Add(-catchUp), first: true}
	tick := time.NewTicker(tickEvery)
	defer tick.Stop()
	for {
		w = t.pass(ctx, w)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// pass publishes the fire times after w.last and up to now. It returns w
// unchanged when it cannot read the tasks or a publish fails, so the next pass
// publishes them again. The trigger key keeps a fire time to one run.
func (t *Ticker) pass(ctx context.Context, w window) window {
	// The clock can step back. A window that moved back would repeat old times.
	now := t.Now()
	if !t.Cache.Synced() || !now.After(w.last) {
		return w
	}
	// A long publish failure is an outage too, so it also gives one late run.
	newest := w.first || now.Sub(w.last) > catchUp
	in := t.Cache.Snapshot()
	verdicts := accept.Decide(in)
	var failed error
	for i := range in.Tasks {
		task := &in.Tasks[i]
		tenant := accept.TenantOf(in, task)
		if !verdicts[accept.KeyOf(task)].Accepted || !accept.Enabled(task) || tenant == nil {
			continue
		}
		for index, tr := range task.Spec.Triggers {
			if tr.Type != v1alpha1.AgentTaskTriggerCron {
				continue
			}
			for _, fire := range fires(tr, latest(w.last, task.CreationTimestamp.Time), now, newest) {
				failed = errors.Join(failed, t.publish(ctx, startreq.StartRequest{
					Namespace: task.Namespace, Name: task.Name, Tenant: tenant.Name, TenantUID: tenant.UID,
					TriggerType: v1alpha1.AgentTaskTriggerCron, TriggerIndex: index,
					TriggerKey: startreq.CronKey(task.UID, index, fire),
					Inputs:     map[string]any{"fire_time": fire.UTC().Format(time.RFC3339)},
				}))
			}
		}
	}
	if failed != nil {
		logger := t.Logger
		if logger == nil {
			logger = slog.Default()
		}
		logger.Warn("agent task cron", "error", failed.Error())
		return w
	}
	return window{last: now}
}

func (t *Ticker) publish(ctx context.Context, r startreq.StartRequest) error {
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	return t.Publish(ctx, r)
}

// latest returns the later time. A fire time before the creation of a task is not
// a missed one.
func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// fires returns the fire times of a trigger after from and up to now, or only
// the newest of them. A stored schedule that validation refuses has none.
func fires(tr v1alpha1.AgentTaskTrigger, from, now time.Time, newest bool) []time.Time {
	sched, _, err := validate.Cron(tr.Schedule, tr.TimeZone)
	if err != nil {
		return nil
	}
	var out []time.Time
	for at := sched.Next(from); !at.IsZero() && !at.After(now); at = sched.Next(at) {
		out = append(out, at)
	}
	if newest && len(out) > 1 {
		out = out[len(out)-1:]
	}
	return out
}
