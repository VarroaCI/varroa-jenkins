package main

import (
	"strings"
	"sync"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

const (
	// secretEventEvery is the shortest time between two equal events of a read
	// that names no live run.
	secretEventEvery = time.Hour
	// secretEventKeys bounds each of the two maps of secretEventLog.
	secretEventKeys = 4096
	// secretEventRunBudget bounds the events of one run, because a script
	// writes the name of a role. It is two events for each of the 64
	// declarations that a Tenant can hold.
	secretEventRunBudget = 128
)

// secretEventLog says which events the mite sent. It is in memory only, so a new
// mite process can repeat an event. It holds the newest secretEventKeys keys at
// least, and an older one can repeat too.
type secretEventLog struct {
	mu       sync.Mutex
	now      func() time.Time
	recent   map[string]time.Time
	previous map[string]time.Time
	// counts holds the number of new events of each run. The two maps rotate
	// with the keys.
	counts         map[string]int
	previousCounts map[string]int
}

// take reports whether the event of key goes out now, and notes it. every is the
// time after which the same key goes out again. Zero is for a run: its key goes out
// one time, and who has at most secretEventRunBudget keys. A key past this limit is
// not noted, so one run cannot push the keys of other runs out of the memory. unsent
// is then the number of these events until now.
func (l *secretEventLog) take(who, key string, every time.Duration) (out bool, unsent int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.now != nil {
		now = l.now()
	}
	sent, ok := l.recent[key]
	if !ok {
		sent, ok = l.previous[key]
	}
	due := !ok || (every > 0 && now.Sub(sent) >= every)
	if due {
		sent = now
	}
	if _, held := l.recent[key]; !held && len(l.recent) >= secretEventKeys {
		l.previous, l.recent = l.recent, nil
		l.previousCounts, l.counts = l.counts, nil
	}
	if l.recent == nil {
		l.recent = make(map[string]time.Time)
		l.counts = make(map[string]int)
	}
	if every == 0 {
		count := l.countOf(who)
		if !ok {
			count++
		}
		l.counts[who] = count
		if !ok && count > secretEventRunBudget {
			return false, count - secretEventRunBudget
		}
	}
	l.recent[key] = sent
	return due, 0
}

// countOf returns the count of who. The caller holds the lock.
func (l *secretEventLog) countOf(who string) int {
	if count, ok := l.counts[who]; ok {
		return count
	}
	return l.previousCounts[who]
}

// forget lets the event of key go out again.
func (l *secretEventLog) forget(who, key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.recent, key)
	delete(l.previous, key)
	if count := l.countOf(who); count > 0 && l.counts != nil {
		l.counts[who] = count - 1
	}
}

// noteSecretRead sends the activity event of one read or of its refusal. The first
// read of a name in a run gives one event, and so does the first refusal of a name
// with a reason. A read that names no live run gives each event one time in an
// hour. A run gives at most secretEventRunBudget events. The event holds no value and no path of the engine.
//
// name is the role of the step or the id of a declaration. An empty name sends no
// event.
//
// The send runs on its own goroutine, because a stalled stream must not delay the
// answer to the plugin. A failed send lets the next equal read send the event.
func (a *Agent) noteSecretRead(name string, body *secretsReadBody, answer *secretsReadAnswer) {
	if name == "" {
		return
	}
	evt := &mitev1.SecretEvent{
		Type: activity.SecretReadType, ItemPath: body.ItemPath, RunId: body.RunID,
		BuildNumber: body.BuildNumber, SecretName: name,
	}
	if answer.Reason != "" {
		evt.Type, evt.Reason, evt.Claim = activity.SecretRefusedType, answer.Reason, answer.Claim
	}
	who, every := "run\x00"+body.RunID, time.Duration(0)
	if body.Lookup != lookupRun {
		who, every = "item\x00"+body.ItemPath, secretEventEvery
	}
	key := strings.Join([]string{who, evt.Type, evt.SecretName, evt.Reason}, "\x00")
	out, unsent := a.secretEvents.take(who, key, every)
	// A line for each power of two keeps the log small.
	if unsent > 0 && unsent&(unsent-1) == 0 {
		a.Logger.Warn("a run is over its limit of secret events",
			"run_id", body.RunID, "limit", secretEventRunBudget, "not_sent", unsent)
	}
	if !out {
		return
	}
	go func() {
		if err := a.send(&mitev1.MiteMessage{Message: &mitev1.MiteMessage_SecretEvent{SecretEvent: evt}}); err != nil {
			a.secretEvents.forget(who, key)
		}
	}()
}
