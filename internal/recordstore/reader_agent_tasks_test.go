package recordstore

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// runTasks reads the task runs of run through r.
func (fx *taskFixture) runTasks(t *testing.T, r Reader, run taskTestRun) []RunAgentTask {
	t.Helper()
	var created time.Time
	if err := fx.db.QueryRow(`SELECT created_at FROM varroa.run_intents WHERE run_id = $1`, run.id).Scan(&created); err != nil {
		t.Fatalf("read the creation time of the run: %v", err)
	}
	got, err := r.ListRunAgentTasks(context.Background(), run.id.String(), created)
	if err != nil {
		t.Fatalf("ListRunAgentTasks: %v", err)
	}
	return got
}

// deleteSession copies the end and the result of session to its link row, and it
// deletes the session in the same transaction.
func (fx *taskFixture) deleteSession(t *testing.T, session uuid.UUID, result string) {
	t.Helper()
	tx, err := fx.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []struct {
		query string
		args  []any
	}{
		{`UPDATE varroa.run_agent_tasks t SET ` + taskCopySQL + `, result = NULLIF($2, '')::jsonb
		    FROM (` + taskSessionFactsSQL + `) f WHERE f.id = t.session_id AND t.session_id = $1`, []any{session, result}},
		{`DELETE FROM varroa.agent_session_events WHERE session_id = $1`, []any{session}},
		{`DELETE FROM varroa.agent_sessions WHERE id = $1`, []any{session}},
	} {
		if _, err := tx.Exec(stmt.query, stmt.args...); err != nil {
			t.Fatalf("delete the session: %v", err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// afterFirstRead runs do at the end of the first statement of a pool that reads
// the link rows.
type afterFirstRead struct {
	do    func()
	reads atomic.Int32
}

type tracedRead struct{}

func (a *afterFirstRead) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(data.SQL, "run_agent_tasks") && !strings.Contains(data.SQL, "agent_session") {
		return ctx
	}
	return context.WithValue(ctx, tracedRead{}, a.reads.Add(1))
}

func (a *afterFirstRead) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if n, _ := ctx.Value(tracedRead{}).(int32); n == 1 {
		a.do()
	}
}

func TestListRunAgentTasks(t *testing.T) {
	t.Parallel()
	const result = `{"summary": "one"}`

	t.Run("a live session gives its present facts", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		exit := 0
		session := fx.link(t, run, step, taskSession{
			state: "running", exitCode: &exit, result: result, errorCode: "exit_nonzero", context: map[string]any{"tenantUID": "uid-live"},
		})
		got := fx.runTasks(t, NewReader(fx.pool), run)
		if len(got) != 1 {
			t.Fatalf("tasks = %+v, want one", got)
		}
		live := got[0]
		if live.StepID != step || live.Attempt != 1 || live.StageID != "12" || live.Task != "review" || live.TaskTenant != testTenant ||
			!live.TaskAccepted() || live.StartMode != "waited" || !live.Waited || live.State != "running" || live.TaskTenantUID != "uid-live" ||
			live.SessionID == nil || *live.SessionID != session || live.SessionStartedAt == nil || live.ExitCode == nil || *live.ExitCode != 0 {
			t.Errorf("task = %+v", live)
		}
		if live.Result != nil || live.ErrorCode != "" || live.EndedAt != nil {
			t.Errorf("a running task run has the result %s, the error code %q, and the end %v", live.Result, live.ErrorCode, live.EndedAt)
		}
		fx.cancelledBy(t, session, "a.person")
		ended := fx.runTasks(t, NewReader(fx.pool), run)[0]
		if ended.State != "cancelled" || string(ended.Result) != result || ended.ErrorCode != "exit_nonzero" || ended.EndedAt == nil || ended.CancelledBy != "a.person" {
			t.Errorf("ended task = %+v", ended)
		}
	})

	t.Run("A null result and an absent result", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		for _, text := range []string{"null", ""} {
			session := fx.link(t, run, fx.reserve(t, run), taskSession{state: "completed", result: text})
			row := fx.runTasks(t, NewReader(fx.pool), run)
			if got := string(row[len(row)-1].Result); got != text {
				t.Errorf("the live result = %q, want %q", got, text)
			}
			fx.deleteSession(t, session, text)
			row = fx.runTasks(t, NewReader(fx.pool), run)
			if got := string(row[len(row)-1].Result); got != text {
				t.Errorf("the stored result = %q, want %q", got, text)
			}
		}
	})

	// A start with no accepted task run never shows a late session, before the
	// retention deletes that session and after it.
	for _, tc := range []struct {
		name, admission string
		want            int
	}{
		{"A refused start with a late session gives no entry", taskAdmissionRefused, 0},
		{"A marker row with a late session gives no entry", taskAdmissionCancelled, 0},
		{"a lost start with a late session gives the start alone", taskAdmissionStartLost, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newTaskFixture(t)
			run := fx.newRun(t)
			step := fx.reserve(t, run)
			session := fx.link(t, run, step, taskSession{state: "cancelled", result: result})
			fx.exec(t, `UPDATE varroa.run_agent_tasks SET admission = $2 WHERE run_id = $1`, run.id, tc.admission)
			check := func(when string) {
				t.Helper()
				got := fx.runTasks(t, NewReader(fx.pool), run)
				if len(got) != tc.want {
					t.Fatalf("%s: tasks = %+v, want %d", when, got, tc.want)
				}
				for _, row := range got {
					if want := (RunAgentTask{StepID: step, Attempt: 1, StageID: "12", Task: "review", TaskTenant: testTenant,
						Admission: tc.admission, StartMode: "waited"}); fmt.Sprintf("%+v", row) != fmt.Sprintf("%+v", want) {
						t.Errorf("%s: task = %+v, want %+v", when, row, want)
					}
				}
			}
			check("before the delete")
			fx.deleteSession(t, session, result)
			check("after the delete")
		})
	}

	t.Run("A refused start gives no entry", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		fx.reserve(t, run)
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET admission = 'refused' WHERE run_id = $1`, run.id)
		if got := fx.runTasks(t, NewReader(fx.pool), run); len(got) != 0 {
			t.Errorf("tasks = %+v, want none", got)
		}
	})

	t.Run("A marker row gives no entry", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		live := fx.reserve(t, run)
		fx.link(t, run, live, taskSession{state: "running"})
		// A cancel before its start writes the marker row.
		fx.call(t, taskRequestOf(CrossTenantKindTaskCancel, run, uuid.NewString()))
		fx.wantRows(t, run, 2)
		got := fx.runTasks(t, NewReader(fx.pool), run)
		if len(got) != 1 || got[0].StepID != live || got[0].State != "running" {
			t.Errorf("tasks = %+v, want the running one alone", got)
		}
	})

	t.Run("A marker row counts and does not show", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		fx.fillRows(t, run, taskRowLimit-1)
		fx.call(t, taskRequestOf(CrossTenantKindTaskCancel, run, uuid.NewString()))
		fx.wantRefusal(t, taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString()), ReasonCapped)
		if got := fx.runTasks(t, NewReader(fx.pool), run); len(got) != taskRowLimit-1 {
			t.Errorf("tasks = %d, want %d", len(got), taskRowLimit-1)
		}
	})

	t.Run("The order of the entries", func(t *testing.T) {
		fx := newTaskFixture(t)
		run, other := fx.newRun(t), fx.newRun(t)
		fx.reserve(t, other)
		at := time.Now().Truncate(time.Second)
		// The inserts are in an order that no key of the answer has.
		for _, row := range []struct {
			step    string
			attempt int
			at      time.Time
		}{{"b", 1, at}, {"a", 2, at}, {"c", 1, at.Add(-time.Minute)}, {"a", 1, at}} {
			fx.exec(t, `
				INSERT INTO varroa.run_agent_tasks
					(run_id, run_created_at, step_id, attempt, cluster, tenant, job_path, admission, start_mode, created_at)
				SELECT run_id, created_at, $2, $3, cluster, tenant, job_path, 'pending', 'started', $4
				  FROM varroa.run_intents WHERE run_id = $1`, run.id, row.step, row.attempt, row.at)
		}
		for range 2 {
			got := make([]string, 0, 4)
			for _, row := range fx.runTasks(t, NewReader(fx.pool), run) {
				got = append(got, fmt.Sprintf("%s%d", row.StepID, row.Attempt))
			}
			if want := []string{"c1", "a1", "a2", "b1"}; !slices.Equal(got, want) {
				t.Errorf("order = %q, want %q", got, want)
			}
		}
	})

	// The delete commits between the first statement of the first read and all that
	// follows it. A read with a second statement for the session loses the result.
	t.Run("A read before a delete and a read after it", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		session := fx.link(t, run, fx.reserve(t, run), taskSession{state: "completed", result: result})
		hook := &afterFirstRead{do: func() { fx.deleteSession(t, session, result) }}
		cfg := fx.pool.Config()
		cfg.ConnConfig.Tracer = hook
		pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		reader := NewReader(pool)
		for _, when := range []string{"before the delete", "after the delete"} {
			got := fx.runTasks(t, reader, run)
			if len(got) != 1 || got[0].State != "completed" || string(got[0].Result) != result {
				t.Errorf("%s: tasks = %+v, want the state and the result", when, got)
			}
		}
		if n := hook.reads.Load(); n != 2 {
			t.Errorf("two reads ran %d statements, want 2", n)
		}
	})
}

func TestGetRunRow(t *testing.T) {
	t.Parallel()
	fx := newTaskFixture(t)
	run := fx.newRun(t)
	cfg := fx.pool.Config()
	count := &countReads{}
	cfg.ConnConfig.Tracer = count
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	reader := NewReader(pool)
	want, _, err := reader.GetRun(context.Background(), run.id.String())
	if err != nil {
		t.Fatal(err)
	}
	count.runs.Store(0)
	got, err := reader.GetRunRow(context.Background(), run.id.String())
	if err != nil || got.RunID != run.id.String() || !reflect.DeepEqual(got, want) {
		t.Errorf("GetRunRow = %+v, %v; want the row of GetRun %+v", got, err, want)
	}
	if n := count.runs.Load(); n != 1 {
		t.Errorf("one read ran %d statements on the run tables, want 1", n)
	}
	if _, err := reader.GetRunRow(context.Background(), uuid.NewString()); !errors.Is(err, ErrRunNotFound) {
		t.Errorf("an unknown run = %v, want ErrRunNotFound", err)
	}
}

// countReads counts the statements that read a table of runs.
type countReads struct{ runs atomic.Int32 }

func (c *countReads) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "varroa.run") {
		c.runs.Add(1)
	}
	return ctx
}

func (c *countReads) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
