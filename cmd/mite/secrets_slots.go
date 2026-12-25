package main

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

const (
	// miteReadSlots bounds the reads of the secrets engine that run at the same
	// time. The gateway admits the same number of identity requests.
	miteReadSlots = 16
	// miteTenantReadSlots is the share of one tenant.
	miteTenantReadSlots = 8
	// miteResumeSlots is the share of the resumed blocks, so a restart with many
	// open blocks does not stop new builds.
	miteResumeSlots = 4
	// miteTenantResumeSlots is the share of the resumed blocks of one tenant,
	// inside its miteTenantReadSlots.
	miteTenantResumeSlots = 2
	// miteSlotWait is the longest wait of a read for a slot.
	miteSlotWait = 3 * time.Second
)

// errNoReadSlot says that the wait for a slot ended.
var errNoReadSlot = errors.New("no read slot is free")

// readSlots shares a number of slots between tenants. A free slot goes to the
// waiting tenant whose last slot is the oldest, and inside a tenant to the read
// that arrived first.
type readSlots struct {
	total, tenant, resume, tenantResume int

	mu            sync.Mutex
	used, resumed int
	tenants       map[string]*tenantSlots
	// grants counts the slots given, and arrivals the reads. They order the
	// tenants.
	grants, arrivals uint64
}

type tenantSlots struct {
	used, resumed int
	lastGrant     uint64
	waiting       []*slotWaiter
}

type slotWaiter struct {
	resume  bool
	arrival uint64
	granted chan struct{}
}

func newReadSlots(total, tenant, resume, tenantResume int) *readSlots {
	return &readSlots{total: total, tenant: tenant, resume: resume, tenantResume: tenantResume, tenants: map[string]*tenantSlots{}}
}

// acquire waits for a slot until ctx ends. The caller calls release one time.
func (s *readSlots) acquire(ctx context.Context, tenant string, resume bool) (release func(), err error) {
	s.mu.Lock()
	t := s.tenants[tenant]
	if t == nil {
		t = &tenantSlots{}
		s.tenants[tenant] = t
	}
	s.arrivals++
	w := &slotWaiter{resume: resume, arrival: s.arrivals, granted: make(chan struct{})}
	t.waiting = append(t.waiting, w)
	s.grant()
	s.mu.Unlock()

	select {
	case <-w.granted:
	case <-ctx.Done():
		s.mu.Lock()
		defer s.mu.Unlock()
		if i := slices.Index(t.waiting, w); i >= 0 {
			t.waiting = slices.Delete(t.waiting, i, i+1)
			s.forget(tenant, t)
			return nil, errNoReadSlot
		}
		// The slot came at the same moment.
	}
	return sync.OnceFunc(func() { s.release(tenant, t, resume) }), nil
}

func (s *readSlots) release(tenant string, t *tenantSlots, resume bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.used--
	t.used--
	if resume {
		s.resumed--
		t.resumed--
	}
	s.grant()
	s.forget(tenant, t)
}

// grant gives each free slot that a waiting read can take. The caller holds mu.
func (s *readSlots) grant() {
	for s.used < s.total {
		var next *tenantSlots
		at := -1
		for _, t := range s.tenants {
			i := s.first(t)
			if i < 0 {
				continue
			}
			if next == nil || t.lastGrant < next.lastGrant ||
				t.lastGrant == next.lastGrant && t.waiting[i].arrival < next.waiting[at].arrival {
				next, at = t, i
			}
		}
		if next == nil {
			return
		}
		w := next.waiting[at]
		next.waiting = slices.Delete(next.waiting, at, at+1)
		s.used++
		next.used++
		if w.resume {
			s.resumed++
			next.resumed++
		}
		s.grants++
		next.lastGrant = s.grants
		close(w.granted)
	}
}

// first answers the index of the first read of t that no share holds back, or
// -1. A resumed block that waits for its share does not hold back a new build.
func (s *readSlots) first(t *tenantSlots) int {
	if t.used >= s.tenant {
		return -1
	}
	return slices.IndexFunc(t.waiting, func(w *slotWaiter) bool {
		return !w.resume || s.resumed < s.resume && t.resumed < s.tenantResume
	})
}

// forget drops a tenant with no read. The caller holds mu.
func (s *readSlots) forget(tenant string, t *tenantSlots) {
	if t.used == 0 && len(t.waiting) == 0 && s.tenants[tenant] == t {
		delete(s.tenants, tenant)
	}
}
