package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

// slotTestWait bounds the wait for an event that must come.
const slotTestWait = 15 * time.Second

// slotRead is one read that asks for a slot.
type slotRead struct {
	got    chan func()
	failed chan error
}

func askSlot(ctx context.Context, s *readSlots, tenant string, resume bool) slotRead {
	r := slotRead{got: make(chan func(), 1), failed: make(chan error, 1)}
	before := s.arrivalCount()
	go func() {
		release, err := s.acquire(ctx, tenant, resume)
		if err != nil {
			r.failed <- err
			return
		}
		r.got <- release
	}()
	// The order of arrival is a part of the tests.
	for s.arrivalCount() == before {
		time.Sleep(10 * time.Microsecond)
	}
	return r
}

func (s *readSlots) arrivalCount() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.arrivals
}

func (r slotRead) started(t *testing.T, what string) func() {
	t.Helper()
	select {
	case release := <-r.got:
		return release
	case err := <-r.failed:
		t.Fatalf("%s: %v", what, err)
	case <-time.After(slotTestWait):
		t.Fatalf("%s: no slot", what)
	}
	return nil
}

// use answers the number of slots of a tenant and the number of its reads that
// wait.
func (s *readSlots) use(tenant string) (used, waiting int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.tenants[tenant]; t != nil {
		return t.used, len(t.waiting)
	}
	return 0, 0
}

func wantUse(t *testing.T, s *readSlots, tenant string, used, waiting int) {
	t.Helper()
	if u, w := s.use(tenant); u != used || w != waiting {
		t.Fatalf("%s has %d slots and %d waiting reads, want %d and %d", tenant, u, w, used, waiting)
	}
}

func TestReadSlotsServeTenantsInTurn(t *testing.T) {
	s := newReadSlots(miteReadSlots, miteTenantReadSlots, miteResumeSlots, miteTenantResumeSlots)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// One tenant sends 40 reads to an engine that does not answer.
	busy := make([]slotRead, 40)
	for i := range busy {
		busy[i] = askSlot(ctx, s, "busy", false)
	}
	wantUse(t, s, "busy", miteTenantReadSlots, 40-miteTenantReadSlots)
	releases := make([]func(), 0, miteTenantReadSlots)
	for i := range miteTenantReadSlots {
		releases = append(releases, busy[i].started(t, "a first read of the busy tenant"))
	}
	askSlot(ctx, s, "second", false).started(t, "the first read of the second tenant")

	// The two tenants hold all slots, and a third one waits.
	for range miteTenantReadSlots - 1 {
		askSlot(ctx, s, "second", false).started(t, "a read of the second tenant")
	}
	waiting := askSlot(ctx, s, "second", false)
	third := askSlot(ctx, s, "third", false)
	wantUse(t, s, "third", 0, 1)
	releases[0]()
	releases[0]()
	releaseThird := third.started(t, "the read of the third tenant")
	wantUse(t, s, "busy", miteTenantReadSlots-1, 40-miteTenantReadSlots)

	// The next slot goes to the busy tenant, in the order of arrival. The other
	// tenant has its whole share.
	releaseThird()
	busy[miteTenantReadSlots].started(t, "the ninth read of the busy tenant")
	wantUse(t, s, "second", miteTenantReadSlots, 1)
	wantUse(t, s, "third", 0, 0)

	// A read whose time ends gives its place away.
	cancel()
	select {
	case err := <-waiting.failed:
		if !errors.Is(err, errNoReadSlot) {
			t.Fatalf("err = %v, want errNoReadSlot", err)
		}
	case <-time.After(slotTestWait):
		t.Fatal("a read waits after the end of its time")
	}
}

func TestResumeSlots(t *testing.T) {
	s := newReadSlots(miteReadSlots, miteTenantReadSlots, miteResumeSlots, miteTenantResumeSlots)
	resumed := map[string][]slotRead{}
	for _, tenant := range []string{"a", "b", "c"} {
		for range 5 {
			resumed[tenant] = append(resumed[tenant], askSlot(t.Context(), s, tenant, true))
		}
	}
	// Two for each tenant, and four for all.
	wantUse(t, s, "a", miteTenantResumeSlots, 3)
	wantUse(t, s, "b", miteTenantResumeSlots, 3)
	wantUse(t, s, "c", 0, 5)

	// New builds start behind the resumed blocks, also of the same tenant.
	for range miteTenantReadSlots - miteTenantResumeSlots {
		askSlot(t.Context(), s, "a", false).started(t, "a new build of a tenant with resumed blocks")
	}
	for range 6 {
		askSlot(t.Context(), s, "d", false).started(t, "a new build of another tenant")
	}
	wantUse(t, s, "a", miteTenantReadSlots, 3)

	// A free share of the resumed blocks goes to the tenant that has none.
	resumed["a"][0].started(t, "a resumed block")()
	resumed["c"][0].started(t, "the first resumed block of the third tenant")
	wantUse(t, s, "a", miteTenantReadSlots-1, 3)
}
