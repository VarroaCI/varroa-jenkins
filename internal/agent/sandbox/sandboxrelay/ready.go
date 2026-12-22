package sandboxrelay

import (
	"context"
	"sync"
	"time"
)

// reasonUnreachable is the reason when no operator answers. The sandbox
// runtime uses the same word for a control plane that does not answer.
const reasonUnreachable = "SubstrateUnreachable"

// readyTTL is the time that Ready keeps an answer.
const readyTTL = 30 * time.Second

// Ready answers whether a sandbox can start for a Tenant. It keeps each answer
// for readyTTL. Do not copy it after the first use.
type Ready struct {
	Relay   *Relay
	Cluster string
	// Now is the clock. Nil means time.Now.
	Now func() time.Time

	mu      sync.Mutex
	answers map[string]readyAnswer
}

type readyAnswer struct {
	ready           bool
	reason, message string
	until           time.Time
}

// Status returns the readiness for a Tenant. An operator that does not answer
// is not ready with the reason SubstrateUnreachable.
func (r *Ready) Status(ctx context.Context, tenant string) (ready bool, reason, message string) {
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	r.mu.Lock()
	a, ok := r.answers[tenant]
	r.mu.Unlock()
	if ok && now().Before(a.until) {
		return a.ready, a.reason, a.message
	}

	reply, err := r.Relay.Status(ctx, r.Cluster, tenant)
	switch {
	case err != nil:
		a = readyAnswer{reason: reasonUnreachable, message: err.Error()}
	case !reply.OK:
		a = readyAnswer{reason: reasonUnreachable, message: reply.Error}
	default:
		a = readyAnswer{ready: reply.Ready, reason: reply.Reason, message: reply.Message}
	}
	if ctx.Err() != nil {
		// The caller ended the wait, so the answer says nothing about the operator.
		return a.ready, a.reason, a.message
	}
	at := now()
	a.until = at.Add(readyTTL)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.answers == nil {
		r.answers = map[string]readyAnswer{}
	}
	for name, old := range r.answers {
		if !at.Before(old.until) {
			delete(r.answers, name)
		}
	}
	r.answers[tenant] = a
	return a.ready, a.reason, a.message
}
