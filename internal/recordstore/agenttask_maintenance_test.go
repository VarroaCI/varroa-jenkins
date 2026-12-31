package recordstore

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

const testDay = 24 * time.Hour

// maintain runs the link work of a maintenance round. A config with no notifier is
// the work with the feature off.
func (fx *taskFixture) maintain(t *testing.T, cfg MaintenanceConfig) {
	t.Helper()
	if err := runTaskMaintenance(context.Background(), fx.pool, cfg); err != nil {
		t.Fatalf("link work of the maintenance round: %v", err)
	}
}

// watchedDB calls before with the text of each statement that runs outside a
// transaction, before the statement runs.
type watchedDB struct {
	maintTxDB
	before func(sql string)
}

func (db watchedDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	db.before(sql)
	return db.maintTxDB.Exec(ctx, sql, args...)
}

func (db watchedDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	db.before(sql)
	return db.maintTxDB.Query(ctx, sql, args...)
}

// maintenanceConfig is the config of a round at the time after from now. The runs
// window of the store is 35 days.
func maintenanceConfig(after time.Duration) MaintenanceConfig {
	return MaintenanceConfig{
		RunRetention: 35 * testDay, LogRetention: 30 * testDay, ArtifactRetention: 30 * testDay, ActivityRetention: 30 * testDay,
		Now: func() time.Time { return time.Now().UTC().Add(after) },
	}
}

// maintenanceRound runs a whole maintenance round as if the time was after from
// now. It answers the log of the round.
func (fx *taskFixture) maintenanceRound(t *testing.T, after time.Duration) string {
	t.Helper()
	var logs bytes.Buffer
	cfg := maintenanceConfig(after)
	cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	ran, err := RunMaintenanceRound(context.Background(), fx.pool, cfg)
	if err != nil || !ran {
		t.Fatalf("maintenance round: ran %v, %v", ran, err)
	}
	return logs.String()
}

func TestTaskMaintenanceOff(t *testing.T) {
	t.Parallel()

	off := MaintenanceConfig{}
	t.Run("A turn-off with a pending reservation", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		fx.reserve(t, run)
		fx.wantSent(t, run, 0, func() {
			fx.maintain(t, off)
			if row := fx.oneRow(t, run); row.Admission != "pending" {
				t.Fatalf("before the deadline: %+v", row)
			}
			fx.passDeadline(t)
			fx.maintain(t, off)
		})
		if row := fx.oneRow(t, run); row.Admission != "start_lost" {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("The scan comes before the deadline", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		session := fx.buildSession(t, run, fx.reserve(t, run), "completed", nil)
		fx.passDeadline(t)
		// The deadline statement tests for a session itself, so the row alone cannot
		// prove the order.
		var order []string
		db := watchedDB{fx.pool, func(sql string) {
			for step, part := range map[string]string{
				"scan": "SET key_scanned_at =", "follow": "WHERE t.session_id = f.id AND t.ended_at IS NULL",
				"deadline": "t.ask_deadline <= statement_timestamp()",
			} {
				if strings.Contains(sql, part) {
					order = append(order, step)
				}
			}
		}}
		if err := runTaskMaintenance(context.Background(), db, off); err != nil {
			t.Fatal(err)
		}
		if want := []string{"scan", "follow", "deadline"}; !slices.Equal(order, want) {
			t.Errorf("order of the steps = %v, want %v", order, want)
		}
		if row := fx.oneRow(t, run); row.Admission != "accepted" || row.SessionID != session.String() || row.EndedAt == nil {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("A late session while the feature is off", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, step := fx.failedStart(t, time.Minute)
		session := fx.buildSession(t, run, step, "running", nil)
		fx.maintain(t, off)
		row := fx.oneRow(t, run)
		if row.Admission != "start_lost" || row.SessionID != session.String() || row.CancelReason != "late_start" || row.CancelRequestedAt == nil {
			t.Fatalf("row = %+v", row)
		}
		// The request stays on the row, and a worker after the turn-on sends it.
		runner := &taskRunner{onCancel: answer(pipeapi.AnswerEnded)}
		doJobs(fx.cancelWorker(runner).next)
		if len(runner.cancels) != 1 || runner.cancels[0].SessionID != session.String() {
			t.Fatalf("cancels after the turn-on = %+v", runner.cancels)
		}
	})
	t.Run("A turn-off with an owed audit event", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, _ := fx.cancelledRun(t)
		fx.maintain(t, off)
		fx.maintain(t, off)
		if n := len(fx.audits(t)); n != 1 || fx.oneRow(t, run).CancelAuditedAt == nil {
			t.Fatalf("events = %d, row = %+v", n, fx.oneRow(t, run))
		}
	})
	t.Run("A waited task run at a turn-off", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, _, session := fx.linked(t)
		fx.completeWith(t, run, "FAILURE")
		fx.maintenanceRound(t, 100*testDay)
		if row := fx.oneRow(t, run); row.CancelRequestedAt != nil || row.State != "running" {
			t.Fatalf("row = %+v", row)
		}
		fx.endSession(t, session, "completed")
		fx.maintenanceRound(t, 100*testDay)
		fx.wantRows(t, run, 0)
	})
	t.Run("A turn-on applies the cancel rule", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, _, _ := fx.linked(t)
		fx.completeWith(t, run, "FAILURE")
		fx.maintain(t, off)
		if row := fx.oneRow(t, run); row.CancelRequestedAt != nil {
			t.Fatalf("a cancel with the feature off: %+v", row)
		}
		fx.round(t, nil)
		if row := fx.oneRow(t, run); row.CancelReason != "build_ended" {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("A turn-off ends no task run of a build", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, _, _ := fx.linked(t)
		before := fx.wantRows(t, run, 1)
		fx.maintain(t, off)
		fx.wantSameRows(t, run, before)
	})
	t.Run("The maintenance round with the feature off", func(t *testing.T) {
		fx := newTaskFixture(t)
		found, lost := fx.newRun(t), fx.newRun(t)
		fx.buildSession(t, found, fx.reserve(t, found), "running", nil)
		followed, _, session := fx.linked(t)
		fx.endSession(t, session, "completed")
		fx.reserve(t, lost)
		fx.passDeadline(t)
		fx.cancelledRunNow(t)

		srv := startIngestTestServer(t)
		conn, err := bus.Connect(srv.ClientURL())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		nc, err := nats.Connect(srv.ClientURL())
		if err != nil {
			t.Fatal(err)
		}
		defer nc.Close()
		all, err := nc.SubscribeSync(">")
		if err != nil {
			t.Fatal(err)
		}
		if err := nc.Flush(); err != nil {
			t.Fatal(err)
		}
		notifier := NewRunNotifier(conn, slog.New(slog.DiscardHandler))
		notifier.interval = 0
		cfg := MaintenanceConfig{LockNotifier: notifier, ActivityPublisher: activity.NewPublisher(testCluster, conn)}
		fx.maintain(t, cfg)
		if a, b, c := fx.oneRow(t, found), fx.oneRow(t, followed), fx.oneRow(t, lost); a.Admission != "accepted" ||
			b.State != "completed" || c.Admission != "start_lost" {
			t.Fatalf("rows = %+v, %+v, %+v", a, b, c)
		}
		// This message comes after each one of the round.
		if err := conn.Publish("test.last", nil); err != nil {
			t.Fatal(err)
		}
		audits := 0
		for {
			msg, err := all.NextMsg(5 * time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if msg.Subject == "test.last" {
				break
			}
			if strings.HasPrefix(msg.Subject, "runs.") || strings.HasPrefix(msg.Subject, "agenttasks.") {
				t.Errorf("the round with the feature off sends %s", msg.Subject)
			}
			if strings.HasPrefix(msg.Subject, "activity.") {
				audits++
			}
		}
		if audits != 1 {
			t.Errorf("%d audit events, want 1", audits)
		}
	})
}

// cancelledRunNow gives a row that owes an audit event, with no pass of the link
// round. So the other rows of the test keep their work.
func (fx *taskFixture) cancelledRunNow(t *testing.T) taskTestRun {
	t.Helper()
	run, _, session := fx.linked(t)
	fx.cancelledBy(t, session, "run:acme/"+run.id.String())
	if _, err := followTaskSession(context.Background(), fx.pool, session); err != nil {
		t.Fatal(err)
	}
	return run
}

func TestTaskMaintenanceOn(t *testing.T) {
	t.Parallel()

	t.Run("The round copies an end before it deletes the session", func(t *testing.T) {
		fx := newTaskFixture(t)
		// No link round saw either session, and only the scan finds the second one.
		linked, _, first := fx.linked(t)
		fx.event(t, first, "result", `{"result":"one"}`)
		fx.endSession(t, first, "completed")
		found := fx.newRun(t)
		step := fx.reserve(t, found)
		second := fx.buildSession(t, found, step, "failed", nil)
		fx.event(t, second, "result", `{"result":"two"}`)

		// The delete of a session copies its end too, so the rows are read at the first
		// delete of the round.
		deletes := 0
		db := watchedDB{fx.pool, func(sql string) {
			if !strings.Contains(sql, "DELETE FROM") {
				return
			}
			if deletes++; deletes > 1 {
				return
			}
			if row := fx.oneRow(t, linked); row.State != "completed" || row.EndedAt == nil {
				t.Errorf("the linked row at the first delete = %+v", row)
			}
			if row := fx.oneRow(t, found); row.Admission != "accepted" || row.State != "failed" || row.EndedAt == nil {
				t.Errorf("the found row at the first delete = %+v", row)
			}
		}}
		cfg := maintenanceConfig(40 * testDay)
		cfg.TaskNotifier = fx.deps.Runs
		if err := runMaintenanceSteps(context.Background(), db, cfg); err != nil || deletes == 0 {
			t.Fatalf("maintenance steps: %d deletes, %v", deletes, err)
		}
		var sessions int
		if err := fx.db.QueryRow(`SELECT count(*) FROM varroa.agent_sessions`).Scan(&sessions); err != nil || sessions != 0 {
			t.Fatalf("%d sessions stay, %v", sessions, err)
		}
		if row := fx.oneRow(t, linked); row.State != "completed" || row.EndedAt == nil || string(row.Result) != `"one"` {
			t.Errorf("the linked row = %+v", row)
		}
		if row := fx.oneRow(t, found); row.Admission != "accepted" || row.State != "failed" || string(row.Result) != `"two"` {
			t.Errorf("the found row = %+v", row)
		}
	})
	t.Run("Each change publishes", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		fx.reserve(t, run)
		fx.passDeadline(t)
		fx.wantSent(t, run, 1, func() { fx.maintain(t, MaintenanceConfig{TaskNotifier: fx.deps.Runs}) })
	})
	t.Run("A fault of the link work stops no delete", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		fx.reserve(t, run)
		fx.passDeadline(t)
		other := fx.seedSession(t, taskSession{state: "completed"})
		fx.refuseCommits(t)
		_, err := RunMaintenanceRound(context.Background(), fx.pool, maintenanceConfig(40*testDay))
		if err == nil || !strings.Contains(err.Error(), "agent task link work") {
			t.Errorf("the round does not report the fault: %v", err)
		}
		var stays bool
		if err := fx.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM varroa.agent_sessions WHERE id = $1)`, other).Scan(&stays); err != nil || stays {
			t.Errorf("the expired session stays: %v, %v", stays, err)
		}
	})
}
