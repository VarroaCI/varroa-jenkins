package oauthserver

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock is a clock that a test moves.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

func TestFixedWindow(t *testing.T) {
	if authorizeLimit != 60 {
		t.Fatalf("authorizeLimit = %d, want the 60 of D6", authorizeLimit)
	}
	minute := time.Date(2026, 12, 15, 10, 4, 0, 0, time.UTC)

	t.Run("burst of 61 at one instant", func(t *testing.T) {
		clock := &fakeClock{t: minute.Add(30 * time.Second)}
		f := newFixedWindow(clock.now)
		for i := range 60 {
			if !f.allow() {
				t.Fatalf("call %d refused", i+1)
			}
		}
		if f.allow() {
			t.Fatal("call 61 allowed")
		}
	})

	t.Run("60 over 59 seconds, then the next window", func(t *testing.T) {
		clock := &fakeClock{t: minute}
		f := newFixedWindow(clock.now)
		for i := range 60 {
			clock.set(minute.Add(time.Duration(i) * time.Second))
			if !f.allow() {
				t.Fatalf("call %d refused", i+1)
			}
		}
		clock.set(minute.Add(59*time.Second + 999*time.Millisecond))
		if f.allow() {
			t.Fatal("call 61 in the same window allowed")
		}
		clock.set(minute.Add(time.Minute))
		if !f.allow() {
			t.Fatal("first call of the next window refused")
		}
	})

	t.Run("concurrent calls never pass 60 in one window", func(t *testing.T) {
		clock := &fakeClock{t: minute}
		f := newFixedWindow(clock.now)
		var allowed atomic.Int64
		var wg sync.WaitGroup
		for range 200 {
			wg.Go(func() {
				if f.allow() {
					allowed.Add(1)
				}
			})
		}
		wg.Wait()
		if n := allowed.Load(); n != 60 {
			t.Fatalf("allowed = %d, want 60", n)
		}
	})
}
