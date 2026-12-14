package api

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// MemberTenantClock answers the creation time of a Tenant object that a
// member cluster holds. The core cluster holds no object for such a Tenant,
// so the run fence and the activity fence read its creation time here. The
// bool is false when no value is known, and no fence applies then.
type MemberTenantClock interface {
	MemberTenantCreatedAt(tenant string) (time.Time, bool)
}

// SetMemberTenantClock sets the source of the creation time of a Tenant with
// no local object. Call it before the server serves its first request. A nil
// clock leaves such a Tenant with no fence.
func (a *Authorizer) SetMemberTenantClock(clock MemberTenantClock) {
	if a != nil {
		a.memberClock = clock
	}
}

// tenantCreatedAt answers the creation time of the present Tenant object of
// tenant. A local Tenant object wins. With no local object, the member clock
// answers from the placement rows of the other clusters. The bool is false
// when neither holds a value. runFence, the activity tenant rule, the
// activity scope, and the member badge read the fence through this one
// method.
func (a *Authorizer) tenantCreatedAt(tenant string) (time.Time, bool) {
	if a == nil || a.resolver == nil {
		return time.Time{}, false
	}
	if created, ok := a.resolver.TenantCreatedAt(tenant); ok {
		return created, true
	}
	if a.memberClock == nil {
		return time.Time{}, false
	}
	return a.memberClock.MemberTenantCreatedAt(tenant)
}

// TenantCreatedAtReader is the record store read behind the placement clock.
// recordstore.Reader satisfies it.
type TenantCreatedAtReader interface {
	LiveTenantCreatedAt(ctx context.Context, exceptCluster string) (map[string]time.Time, error)
}

// placementClockInterval is the wait between two reads of the placement rows.
// A new Tenant object on a member cluster meets its fence at most this long,
// plus one read, after the recorder stores its announce.
const placementClockInterval = 30 * time.Second

// placementClockRetry is the wait before the next read after a failed read.
const placementClockRetry = 5 * time.Second

// placementClockTimeout bounds one read of the placement rows.
const placementClockTimeout = 5 * time.Second

// placementClock is the MemberTenantClock of the BFF. It keeps one map of
// every tenant name with a live placement row outside the local cluster to
// the newest creation time that those rows hold. One background loop reads
// the map again every placementClockInterval. A lookup never reads the record
// store, because the run checks and the live activity filter call it on every
// row.
//
// A failed read keeps the last map, and the loop tries again after
// placementClockRetry. Before the first good read the map is empty, so no
// member fence applies: a new BFF that starts before the recorder adds the
// column hides no run.
type placementClock struct {
	reader TenantCreatedAtReader
	local  string
	logger *slog.Logger

	mu    sync.RWMutex
	times map[string]time.Time
}

// NewPlacementClock returns the placement clock over reader and starts its
// read loop, which stops when ctx ends. local is the BFF's own cluster, and
// the clock skips its rows. An operator places a Tenant only on a cell of its
// own cluster, and its announce names that cluster. So a Tenant of a live row
// of the local cluster is a local object, which tenantCreatedAt reads first.
// With no local object, that row belongs to a deleted object whose teardown
// purge did not land, and it must apply no fence.
func NewPlacementClock(ctx context.Context, reader TenantCreatedAtReader, local string, logger *slog.Logger) MemberTenantClock {
	c := newPlacementClock(reader, local, logger)
	go c.run(ctx, placementClockInterval, placementClockRetry)
	return c
}

// newPlacementClock returns a placement clock with no read loop.
func newPlacementClock(reader TenantCreatedAtReader, local string, logger *slog.Logger) *placementClock {
	if logger == nil {
		logger = slog.Default()
	}
	return &placementClock{reader: reader, local: local, logger: logger}
}

// MemberTenantCreatedAt implements MemberTenantClock.
func (c *placementClock) MemberTenantCreatedAt(tenant string) (time.Time, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	created, ok := c.times[tenant]
	return created, ok
}

// run reads the map at once, then again after every, or after retry when a
// read fails, until ctx ends.
func (c *placementClock) run(ctx context.Context, every, retry time.Duration) {
	for {
		wait := every
		if !c.read(ctx) {
			wait = retry
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// read replaces the map from the record store. It reports whether the read
// succeeded. A failed read keeps the last map.
func (c *placementClock) read(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, placementClockTimeout)
	defer cancel()
	times, err := c.reader.LiveTenantCreatedAt(ctx, c.local)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			c.logger.Warn("read of the tenant creation times failed; the member run fence keeps its last answer", "error", err)
		}
		return false
	}
	c.mu.Lock()
	c.times = times
	c.mu.Unlock()
	return true
}
