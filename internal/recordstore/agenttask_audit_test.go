package recordstore

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// cancelMessage is the form of the message: a text and then a UUIDv4.
var cancelMessage = regexp.MustCompile(`^A build cancelled a run of agent task ns-acme/review [0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// cancelledRun gives a row whose task run its own build cancelled.
func (fx *taskFixture) cancelledRun(t *testing.T) (taskTestRun, uuid.UUID) {
	t.Helper()
	run, _, session := fx.linked(t)
	fx.cancelledBy(t, session, "run:acme/"+run.id.String())
	fx.round(t, nil)
	return run, session
}

// audits reads the activity history as a reader of the tenant does.
func (fx *taskFixture) audits(t *testing.T) []activity.Event {
	t.Helper()
	page, err := NewReader(fx.pool).ListActivity(context.Background(), ActivityQuery{
		Type: "agent_task.run_requested", Limit: 100, Scope: activity.Scope{All: true}})
	if err != nil {
		t.Fatalf("read the activity: %v", err)
	}
	return page.Items
}

func TestTaskCancelAudit(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	t.Run("A build cancels a task run", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, _ := fx.cancelledRun(t)
		w := fx.cancelWorker(&taskRunner{})
		w.writeOwedAudits(ctx)
		w.writeOwedAudits(ctx)
		events := fx.audits(t)
		if len(events) != 1 {
			t.Fatalf("events = %+v, want one", events)
		}
		e := events[0]
		if e.Type != "agent_task.run_requested" || e.Reason != "cancelled" || e.Actor != "run:acme" || e.Tenant != "acme" ||
			e.ItemPath != "acme" || e.Cluster != testCluster || e.Severity != "info" || !cancelMessage.MatchString(e.Message) {
			t.Fatalf("event = %+v", e)
		}
		if row := fx.oneRow(t, run); row.CancelAuditedAt == nil || row.CancelledBy != "run:acme/"+run.id.String() {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("The event holds no fact of the build", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, session := fx.cancelledRun(t)
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET job_path = 'acme/secret-job'`)
		fx.cancelWorker(&taskRunner{}).writeOwedAudits(ctx)
		var stored string
		if err := fx.db.QueryRow(`SELECT to_jsonb(a)::text FROM varroa.activity a WHERE type = 'agent_task.run_requested'`).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		for _, fact := range []string{run.id.String(), session.String(), "secret-job", run.key} {
			if strings.Contains(stored, fact) {
				t.Errorf("the event holds %q: %s", fact, stored)
			}
		}
		if e := fx.audits(t)[0]; e.BuildNumber != 0 || e.URL != "" || e.Controller != "" || e.Instance != "" {
			t.Errorf("event = %+v", e)
		}
	})
	t.Run("Two task runs of one task end together", func(t *testing.T) {
		fx := newTaskFixture(t)
		fx.cancelledRun(t)
		fx.cancelledRun(t)
		fx.cancelWorker(&taskRunner{}).writeOwedAudits(ctx)
		// The two events now have one time, as after a cancel in one microsecond.
		events := fx.audits(t)
		if len(events) != 2 {
			t.Fatalf("events = %d, want 2", len(events))
		}
		a, b := events[0], events[1]
		b.Timestamp = a.Timestamp
		if a.Message == b.Message || activity.EventKey(a) == activity.EventKey(b) {
			t.Fatalf("two cancels have one key: %q, %q", a.Message, b.Message)
		}
		if !cancelMessage.MatchString(a.Message) || !cancelMessage.MatchString(b.Message) {
			t.Fatalf("messages = %q, %q", a.Message, b.Message)
		}
	})
	t.Run("Two equal events reach a live reader", func(t *testing.T) {
		fx := newTaskFixture(t)
		first, _ := fx.cancelledRun(t)
		second, _ := fx.cancelledRun(t)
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
		live, err := nc.SubscribeSync("activity.>")
		if err != nil {
			t.Fatal(err)
		}
		if err := nc.Flush(); err != nil {
			t.Fatal(err)
		}
		w := fx.cancelWorker(&taskRunner{})
		w.Activity = activity.NewPublisher(testCluster, conn)
		w.writeOwedAudits(ctx)

		history := map[string]activity.Event{}
		for _, e := range fx.audits(t) {
			history[e.Message] = e
		}
		ingester := NewActivityIngester(fx.pool)
		for range 2 {
			msg, err := live.NextMsg(5 * time.Second)
			if err != nil {
				t.Fatalf("the live reader gets no second event: %v", err)
			}
			for _, fact := range []string{first.id.String(), second.id.String(), testJobPath} {
				if strings.Contains(string(msg.Data), fact) {
					t.Errorf("the live event holds %q", fact)
				}
			}
			var e activity.Event
			if err := json.Unmarshal(msg.Data, &e); err != nil {
				t.Fatal(err)
			}
			row, ok := history[e.Message]
			if !ok || !row.Timestamp.Equal(e.Timestamp) {
				t.Fatalf("the live event %+v has no equal row", e)
			}
			delete(history, e.Message)
			// The activity consumer gets the same bytes and finds the row.
			if inserted, err := ingester.Insert(ctx, e, activity.EventKey(e)); err != nil || inserted {
				t.Fatalf("ingest: inserted %v, %v", inserted, err)
			}
		}
		if n := len(fx.audits(t)); n != 2 {
			t.Fatalf("the history holds %d rows, want 2", n)
		}
	})
	t.Run("The recorder stops between the end and the event", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, _ := fx.cancelledRun(t)
		// The recorder stops before its commit: neither the row nor the mark stays.
		tx, err := fx.pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			t.Fatal(err)
		}
		row, err := nextTaskAudit(ctx, tx)
		if err != nil || row == nil {
			t.Fatalf("owed: %v, %v", row, err)
		}
		if _, wrote, err := writeTaskCancelAudit(ctx, tx, *row); err != nil || !wrote {
			t.Fatalf("write: %v, %v", wrote, err)
		}
		if _, again, err := writeTaskCancelAudit(ctx, tx, *row); err != nil || again {
			t.Fatalf("a second event of one row: %v, %v", again, err)
		}
		_ = tx.Rollback(ctx)
		if n := len(fx.audits(t)); n != 0 || fx.oneRow(t, run).CancelAuditedAt != nil {
			t.Fatalf("the rollback leaves %d events", n)
		}

		// The start of a worker needs no nudge.
		w := fx.cancelWorker(&taskRunner{})
		workerCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			w.Run(workerCtx)
		}()
		waitForRow(t, func() bool { return len(fx.audits(t)) == 1 })
		stop()
		<-done
	})
	t.Run("A person cancels the task run", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, step, session := fx.linked(t)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), taskAdmissionAccepted)
		fx.cancelledBy(t, session, "alice")
		fx.round(t, nil)
		other, _, foreign := fx.linked(t)
		// A name with the form of another run is not the build of this row.
		fx.cancelledBy(t, foreign, "run:acme/"+run.id.String())
		fx.round(t, nil)
		fx.cancelWorker(&taskRunner{}).writeOwedAudits(ctx)
		if n := len(fx.audits(t)); n != 0 {
			t.Fatalf("%d events for the cancel of a person", n)
		}
		if fx.oneRow(t, run).CancelAuditedAt != nil || fx.oneRow(t, other).CancelAuditedAt != nil {
			t.Fatal("a row that owes no event has an audit time")
		}
	})
	t.Run("A missing partition is made", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, _ := fx.cancelledRun(t)
		name := "varroa.activity_" + time.Now().UTC().Format("200601")
		if _, err := fx.db.Exec(`DROP TABLE IF EXISTS ` + name); err != nil {
			t.Fatal(err)
		}
		fx.cancelWorker(&taskRunner{}).writeOwedAudits(ctx)
		if n := len(fx.audits(t)); n != 1 || fx.oneRow(t, run).CancelAuditedAt == nil {
			t.Fatalf("events = %d", n)
		}
	})
}
