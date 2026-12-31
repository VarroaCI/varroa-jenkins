package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/varroaci/varroa-jenkins/internal/agent"
)

// TestSessionByPipelineKey reads one key with no time window, and proves the index.
func TestSessionByPipelineKey(t *testing.T) {
	ctx, clock := context.Background(), newTestClock()
	p, err := Open(ctx, freshDSN(t), Options{Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	add := func(key string) agent.Session {
		t.Helper()
		s := newSession(agent.StateSkipped, "")
		s.Kind, s.SkipReason = agent.KindAgentTask, agent.SkipConcurrency
		s.StartedAt = clock.Now().Add(-90 * 24 * time.Hour)
		s.Context = map[string]any{"trigger": map[string]any{"key": key}}
		out, _, err := p.CreateSession(ctx, s, nil)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	const key = "pipeline:r1:s1:a1"
	want := add(key)
	add("pipeline:r1:s1:a2")
	add("cron:1")
	if got, err := p.SessionByPipelineKey(ctx, key); err != nil || got.ID != want.ID {
		t.Errorf("session = %s, %v; want %s", got.ID, err, want.ID)
	}
	if _, err := p.SessionByPipelineKey(ctx, "pipeline:r1:s1:a3"); !errors.Is(err, ErrNotFound) {
		t.Errorf("an absent key = %v, want ErrNotFound", err)
	}
	err = pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if got, err := p.SessionByPipelineKeyTx(ctx, tx, key); err != nil || got.ID != want.ID {
			t.Errorf("session = %s, %v; want %s", got.ID, err, want.ID)
		}
		for _, other := range []string{"pipeline:r1:s1:a3", "cron:1"} {
			if _, err := p.SessionByPipelineKeyTx(ctx, tx, other); !errors.Is(err, ErrNotFound) {
				t.Errorf("%s = %v, want ErrNotFound", other, err)
			}
		}
		// A small table gets a sequential scan, which would hide an index that does not fit.
		if _, err := tx.Exec(ctx, "SET LOCAL enable_seqscan = off"); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, "EXPLAIN "+pipelineKeySQL, key)
		if err != nil {
			return err
		}
		plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if text := strings.Join(plan, "\n"); !strings.Contains(text, "agent_sessions_pipeline_key_idx") {
			t.Errorf("the plan does not use the index:\n%s", text)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
