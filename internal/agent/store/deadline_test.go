package store

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/varroaci/varroa-jenkins/internal/agent"
)

// TestCreateUnderLockBefore checks that the clock of the database decides about the
// deadline. The clock of the process is wrong by ten years in each direction.
func TestCreateUnderLockBefore(t *testing.T) {
	ctx, clock := context.Background(), newTestClock()
	p, err := Open(ctx, freshDSN(t), Options{Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	dbNow := func() time.Time {
		t.Helper()
		var now time.Time
		if err := p.pool.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
			t.Fatal(err)
		}
		return now
	}
	rows := func() (sessions, events int) {
		t.Helper()
		if err := p.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM varroa.agent_sessions), (SELECT count(*) FROM varroa.agent_session_events)`).
			Scan(&sessions, &events); err != nil {
			t.Fatal(err)
		}
		return sessions, events
	}
	create := func(state agent.SessionState, deadline time.Time) (created, expired bool) {
		t.Helper()
		_, events, created, expired, err := p.CreateUnderLockBefore(ctx, "agenttask:ns-a/review", deadline,
			func(context.Context, pgx.Tx) (agent.Session, []agent.EventInput, bool, error) {
				s := newSession(state, "")
				s.Kind = agent.KindAgentTask
				if state == agent.StateSkipped {
					s.SkipReason = agent.SkipConcurrency
				}
				return s, []agent.EventInput{doneEnd(state)}, true, nil
			})
		if err != nil || expired && len(events) != 0 || created && len(events) != 1 {
			t.Fatalf("create = %d events, %t, %t, %v", len(events), created, expired, err)
		}
		return created, expired
	}
	for _, wrong := range []time.Duration{-87600 * time.Hour, 87600 * time.Hour} {
		clock.Advance(dbNow().Add(wrong).Sub(clock.Now()))
		for _, state := range []agent.SessionState{agent.StateRunning, agent.StateSkipped} {
			sessions, events := rows()
			if created, expired := create(state, dbNow().Add(time.Hour)); !created || expired {
				t.Errorf("%s before the deadline = %t, %t; want a row", state, created, expired)
			}
			if s, e := rows(); s != sessions+1 || e != events+1 {
				t.Errorf("%s before the deadline added %d rows and %d events", state, s-sessions, e-events)
			}
			sessions, events = rows()
			if created, expired := create(state, dbNow().Add(-time.Hour)); created || !expired {
				t.Errorf("%s after the deadline = %t, %t; want expired", state, created, expired)
			}
			if s, e := rows(); s != sessions || e != events {
				t.Errorf("%s after the deadline added %d rows and %d events", state, s-sessions, e-events)
			}
		}
	}

	t.Run("a wait for the lock passes the deadline", func(t *testing.T) {
		sessions, events := rows()
		holder, err := p.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer holder.Rollback(ctx) //nolint:errcheck // The commit below ends it.
		if _, err := holder.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "agenttask:ns-a/review"); err != nil {
			t.Fatal(err)
		}
		deadline := dbNow().Add(300 * time.Millisecond)
		done := make(chan [2]bool, 1)
		go func() {
			created, expired := create(agent.StateRunning, deadline)
			done <- [2]bool{created, expired}
		}()
		// The margin is larger than a step of the clock of the host.
		for !dbNow().After(deadline.Add(3 * time.Second)) {
			time.Sleep(20 * time.Millisecond)
		}
		if err := holder.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if got := <-done; got != [2]bool{false, true} {
			t.Errorf("created, expired = %v; want expired", got)
		}
		if s, e := rows(); s != sessions || e != events {
			t.Errorf("the expired insert added %d rows and %d events", s-sessions, e-events)
		}
	})
}
