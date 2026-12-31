package recordstore

import (
	"context"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
	"github.com/varroaci/varroa-jenkins/internal/bus/bustest"
)

// holdRoundLock takes the lock of the round as another replica does. The answer
// frees it.
func (fx *taskFixture) holdRoundLock(t *testing.T) func() {
	t.Helper()
	conn, err := fx.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got bool
	if err := conn.QueryRowContext(context.Background(), `SELECT pg_try_advisory_lock($1)`, taskLinkLockKey).Scan(&got); err != nil || !got {
		t.Fatalf("take the lock: %v, %v", got, err)
	}
	return func() {
		_, _ = conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, taskLinkLockKey)
		_ = conn.Close()
	}
}

func TestTaskLinkRound(t *testing.T) {
	t.Parallel()

	t.Run("A missed notice", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, _, session := fx.linked(t)
		fx.exec(t, `UPDATE varroa.agent_sessions SET state = 'completed', exit_code = 0, ended_at = now() WHERE id = $1`, session)
		fx.round(t, nil)
		if row := fx.oneRow(t, run); row.State != "completed" || row.ExitCode == nil || *row.ExitCode != 0 || row.EndedAt == nil {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("A session and the deadline in one pass", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		// The session has already ended, so only the scan by the key finds it.
		session := fx.buildSession(t, run, fx.reserve(t, run), "completed", nil)
		fx.passDeadline(t)
		fx.round(t, nil)
		if row := fx.oneRow(t, run); row.Admission != "accepted" || row.SessionID != session.String() || row.KeyScannedAt == nil {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("A session after the scan wins against the deadline", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		fx.passDeadline(t)
		conn, err := fx.pool.Acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		pass := &taskLinkPass{conn: conn}
		if err := pass.scanKeys(context.Background()); err != nil {
			t.Fatal(err)
		}
		fx.buildSession(t, run, step, "running", nil)
		if err := pass.loseStarts(context.Background()); err != nil {
			t.Fatal(err)
		}
		if row := fx.oneRow(t, run); row.Admission != "pending" || len(pass.changed) != 0 {
			t.Fatalf("row = %+v, changed %d", row, len(pass.changed))
		}
		fx.round(t, nil)
		if row := fx.oneRow(t, run); row.Admission != "accepted" {
			t.Fatalf("admission = %s", row.Admission)
		}
	})
	t.Run("Two replicas start the round", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		fx.reserve(t, run)
		fx.passDeadline(t)
		before := fx.wantRows(t, run, 1)
		free := fx.holdRoundLock(t)
		fx.round(t, nil)
		fx.wantSameRows(t, run, before)
		free()
		fx.round(t, nil)
		if row := fx.oneRow(t, run); row.Admission != "start_lost" {
			t.Fatalf("admission = %s", row.Admission)
		}
		// The pass gave the lock back.
		fx.holdRoundLock(t)()
	})
	t.Run("A slow answer does not hold the lock", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, step, _ := fx.linked(t)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), taskAdmissionAccepted)
		fx.reserve(t, fx.newRun(t))
		release, waiting := make(chan struct{}), make(chan struct{}, 2)
		runner := &taskRunner{
			onStart: func(pipeapi.StartAsk) (pipeapi.StartReply, error) {
				waiting <- struct{}{}
				<-release
				return pipeapi.StartReply{}, errNoTaskAnswer
			},
			onCancel: func(pipeapi.CancelAsk) (pipeapi.CancelReply, error) {
				waiting <- struct{}{}
				<-release
				return pipeapi.CancelReply{}, errNoTaskAnswer
			},
		}
		starts, cancels := fx.startWorker(runner), fx.cancelWorker(runner)
		ctx, stop := context.WithCancel(context.Background())
		done := make(chan struct{}, 2)
		for _, run := range []func(context.Context){starts.Run, cancels.Run} {
			go func() {
				run(ctx)
				done <- struct{}{}
			}()
		}
		defer func() {
			stop()
			close(release)
			<-done
			<-done
		}()
		<-waiting
		<-waiting
		for range 3 {
			fx.round(t, cancels)
			fx.holdRoundLock(t)()
		}
	})
	t.Run("A cancel after the end changes nothing", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, step, session := fx.linked(t)
		fx.endSession(t, session, "completed")
		fx.round(t, nil)
		before := fx.wantRows(t, run, 1)
		answer := fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), taskAdmissionAccepted)
		if answer.State != "completed" {
			t.Fatalf("state = %q", answer.State)
		}
		fx.completeWith(t, run, "ABORTED")
		fx.round(t, nil)
		fx.wantSameRows(t, run, before)
	})
	t.Run("A scan reads each page", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		for i := range 7 {
			step := fx.reserve(t, run)
			if i%2 == 0 {
				fx.buildSession(t, run, step, "completed", nil)
			}
		}
		fx.passDeadline(t)
		if err := RunTaskLinkRound(context.Background(), fx.pool, TaskLinkConfig{scanLimit: 2}); err != nil {
			t.Fatal(err)
		}
		var accepted, lost, scanned int
		if err := fx.db.QueryRow(`SELECT count(*) FILTER (WHERE admission = 'accepted'), count(*) FILTER (WHERE admission = 'start_lost'),
			count(key_scanned_at) FROM varroa.run_agent_tasks`).Scan(&accepted, &lost, &scanned); err != nil {
			t.Fatal(err)
		}
		if accepted != 4 || lost != 3 || scanned != 7 {
			t.Fatalf("accepted %d, lost %d, scanned %d; want 4, 3, 7", accepted, lost, scanned)
		}
	})
	t.Run("The scan of a failed row stops after its hour", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		fx.reserve(t, run)
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET admission = 'refused', ask_deadline = now() - interval '50 minutes',
			key_scanned_at = now() - interval '1 minute'`)
		old := *fx.oneRow(t, run).KeyScannedAt
		fx.round(t, nil)
		if !fx.oneRow(t, run).KeyScannedAt.After(old) {
			t.Fatal("the round scans no failed row in its hour")
		}
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET ask_deadline = now() - interval '3 hours', key_scanned_at = now() - interval '2.5 hours'`)
		fx.round(t, nil)
		before := fx.wantRows(t, run, 1)
		// The database compares its own times, so a step of the clock of this process
		// has no effect.
		var after bool
		if err := fx.db.QueryRow(`SELECT key_scanned_at > ask_deadline + interval '1 hour' FROM varroa.run_agent_tasks`).Scan(&after); err != nil || !after {
			t.Fatalf("no scan ran after the hour: %v", err)
		}
		fx.round(t, nil)
		fx.wantSameRows(t, run, before)
	})
	t.Run("A fault on the last scan keeps the row in the scan", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		session := fx.buildSession(t, run, fx.reserve(t, run), "completed", nil)
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET admission = 'start_lost', ask_deadline = now() - interval '3 hours'`)
		// The scan can write, and the link fails.
		if _, err := fx.db.Exec(`
			CREATE FUNCTION varroa.refuse_link() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'the test refuses the link'; END $$;
			CREATE TRIGGER refuse_link BEFORE UPDATE ON varroa.run_agent_tasks FOR EACH ROW
			WHEN (OLD.session_id IS NULL AND NEW.session_id IS NOT NULL) EXECUTE FUNCTION varroa.refuse_link()`); err != nil {
			t.Fatal(err)
		}
		if err := RunTaskLinkRound(context.Background(), fx.pool, TaskLinkConfig{}); err == nil {
			t.Fatal("the round hides the fault")
		}
		if row := fx.oneRow(t, run); row.KeyScannedAt != nil || row.SessionID != "" {
			t.Fatalf("row = %+v", row)
		}
		if _, err := fx.db.Exec(`DROP TRIGGER refuse_link ON varroa.run_agent_tasks`); err != nil {
			t.Fatal(err)
		}
		fx.round(t, nil)
		if row := fx.oneRow(t, run); row.SessionID != session.String() || row.State != "completed" || row.KeyScannedAt == nil {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("A fault of one step does not stop the cancel", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, _, _ := fx.linked(t)
		fx.completeWith(t, run, "FAILURE")
		if _, err := fx.db.Exec(`ALTER TABLE varroa.run_agent_tasks RENAME COLUMN key_scanned_at TO gone_column`); err != nil {
			t.Fatal(err)
		}
		if err := RunTaskLinkRound(context.Background(), fx.pool, TaskLinkConfig{}); err == nil {
			t.Fatal("the round hides the fault")
		}
		if row := fx.oneRow(t, run); row.CancelReason != "build_ended" {
			t.Fatalf("row = %+v", row)
		}
		fx.holdRoundLock(t)()
	})
}

// TestTaskLinkScheduler proves that the first round needs no tick.
func TestTaskLinkScheduler(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	run := fx.newRun(t)
	fx.reserve(t, run)
	fx.passDeadline(t)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunTaskLinkScheduler(ctx, fx.pool, TaskLinkConfig{})
	}()
	bustest.Eventually(t, "no round ran", func() bool { return fx.oneRow(t, run).Admission == "start_lost" })
	stop()
	<-done
}
