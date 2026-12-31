package recordstore

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

func taskNotice(session uuid.UUID, kind string) []byte {
	raw, _ := json.Marshal(map[string]any{"session_id": session, "kind": kind, "state": "running", "seq": 3})
	return raw
}

// countingDB counts the statements of one notice.
type countingDB struct {
	taskNoticeDB
	statements int
}

func (c *countingDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.statements++
	return c.taskNoticeDB.Query(ctx, sql, args...)
}

func (c *countingDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c.statements++
	return c.taskNoticeDB.QueryRow(ctx, sql, args...)
}

func (c *countingDB) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	c.statements++
	return c.taskNoticeDB.BeginTx(ctx, opts)
}

func TestSessionNotice(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	srv := startIngestTestServer(t)
	conn, err := bus.Connect(srv.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	deps := fx.workerDeps()
	deps.Conn = conn
	var changes atomic.Int32
	sub, err := RegisterTaskSessionNotices(deps, func() { changes.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	send := func(t *testing.T, subject string, data []byte) {
		t.Helper()
		if err := conn.Publish(subject, data); err != nil {
			t.Fatal(err)
		}
	}
	own := bus.AgentSessionSubject(testCluster, testTenant)

	t.Run("A notice for a row", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		session := fx.buildSession(t, run, step, "running", nil)
		send(t, own, taskNotice(session, "agent_task"))
		waitForRow(t, func() bool { return fx.oneRow(t, run).Admission == "accepted" })
		fx.endSession(t, session, "completed")
		send(t, own, taskNotice(session, "agent_task"))
		waitForRow(t, func() bool { return fx.oneRow(t, run).State == "completed" })
		waitForRow(t, func() bool { return changes.Load() == 2 })
	})
	t.Run("The cluster of the recorder alone", func(t *testing.T) {
		run := fx.newRun(t)
		other := fx.buildSession(t, run, fx.reserve(t, run), "running", nil)
		send(t, bus.AgentSessionSubject("member-b", testTenant), taskNotice(other, "agent_task"))
		// The next notice on the same connection arrives later, so its effect proves
		// that the first one had none.
		last := fx.newRun(t)
		send(t, own, taskNotice(fx.buildSession(t, last, fx.reserve(t, last), "running", nil), "agent_task"))
		waitForRow(t, func() bool { return fx.oneRow(t, last).Admission == "accepted" })
		if row := fx.oneRow(t, run); row.Admission != "pending" {
			t.Fatalf("admission = %s", row.Admission)
		}
		fx.round(t, nil)
		if row := fx.oneRow(t, run); row.Admission != "accepted" {
			t.Fatalf("the round does not repair a lost notice: %+v", row)
		}
	})

	run := fx.newRun(t)
	noRow := fx.buildSession(t, run, uuid.NewString(), "running", nil)
	person := fx.seedSession(t, taskSession{state: "running", context: map[string]any{
		"trigger": map[string]any{"type": "manual", "key": "manual:9"}}})
	for name, tc := range map[string]struct {
		session    uuid.UUID
		statements int
	}{
		"A notice for the session of a person":   {person, 1},
		"A notice for an unknown session":        {uuid.New(), 1},
		"A notice for a session that has no row": {noRow, 2},
	} {
		t.Run(name, func(t *testing.T) {
			db := &countingDB{taskNoticeDB: fx.pool}
			owners, err := applyTaskNotice(context.Background(), db, tc.session, deps.logger())
			if err != nil || len(owners) != 0 {
				t.Fatalf("changed %+v, %v", owners, err)
			}
			if db.statements != tc.statements {
				t.Errorf("statements = %d, want %d", db.statements, tc.statements)
			}
			fx.wantRows(t, run, 0)
		})
	}
	t.Run("A notice of another kind and a broken notice", func(t *testing.T) {
		n := &taskNotices{deps: TaskWorkerDeps{Logger: deps.Logger}}
		// The pool is nil, so a read would panic.
		n.handle(context.Background(), taskNotice(uuid.New(), "assistant"))
		n.handle(context.Background(), []byte("{"))
	})
}
