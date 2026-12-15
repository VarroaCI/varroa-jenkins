package oauthserver

import (
	"sync"
	"time"
)

// fixedWindow admits at most limit calls in each clock minute. A token
// bucket with a burst of limit admits up to 2 × limit − 1 calls in one
// minute, so the authorize limit of 60 a minute needs a fixed window.
type fixedWindow struct {
	mu       sync.Mutex
	start    time.Time
	n, limit int
	now      func() time.Time
}

// newFixedWindow gives the authorize limiter: authorizeLimit calls in each
// minute of the clock now.
func newFixedWindow(now func() time.Time) *fixedWindow {
	return &fixedWindow{limit: authorizeLimit, now: now}
}

// allow counts one call and reports whether the window admits it.
func (f *fixedWindow) allow() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	w := f.now().Truncate(time.Minute)
	if !w.Equal(f.start) {
		f.start = w
		f.n = 0
	}
	if f.n >= f.limit {
		return false
	}
	f.n++
	return true
}
