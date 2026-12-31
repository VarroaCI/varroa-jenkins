package recordstore

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	agentstore "github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/starts"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
)

func TestReservation(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	fx.exec(t, `UPDATE varroa.tenant_placements SET incarnation = 'uid-1' WHERE tenant = $1`, testTenant)

	t.Run("A start reserves a row", func(t *testing.T) {
		run := fx.newRun(t)
		fx.exec(t, `UPDATE varroa.run_intents SET incarnation = 'uid-1' WHERE run_id = $1`, run.id)
		step := uuid.NewString()
		got := fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStart, run, step), taskAdmissionPending)
		if want := (TaskAnswer{Admission: taskAdmissionPending, Task: "review", Tenant: testTenant}); !sameJSON(t, got, want) {
			t.Fatalf("answer = %+v, want %+v", got, want)
		}
		var row struct {
			admission, mode, tenant, task, uid, stage, job, cluster, request, evidence string
			waited, window, runTime, noSession, noAsk                                  bool
		}
		if err := fx.db.QueryRow(`
			SELECT t.admission, t.start_mode, t.task_tenant, t.task_name, t.task_tenant_uid, t.stage_id, t.job_path,
			       t.cluster, t.request::text, t.evidence::text, t.waited, t.ask_deadline = t.created_at + interval '2 minutes',
			       t.run_created_at = i.created_at, t.session_id IS NULL, t.ask_token IS NULL AND t.ask_leased_until IS NULL
			  FROM varroa.run_agent_tasks t JOIN varroa.run_intents i USING (run_id)
			 WHERE t.run_id = $1 AND t.step_id = $2 AND t.attempt = 1`, run.id, step).Scan(
			&row.admission, &row.mode, &row.tenant, &row.task, &row.uid, &row.stage, &row.job,
			&row.cluster, &row.request, &row.evidence, &row.waited, &row.window, &row.runTime, &row.noSession, &row.noAsk); err != nil {
			t.Fatalf("read the row: %v", err)
		}
		if row.admission != "pending" || row.mode != "waited" || row.tenant != testTenant || row.task != "review" ||
			row.uid != "uid-1" || row.stage != "12" || row.job != testJobPath || row.cluster != testCluster {
			t.Errorf("row = %+v", row)
		}
		if !row.waited || !row.window || !row.runTime || !row.noSession || !row.noAsk {
			t.Errorf("row = %+v, want a waited row with a window of 2 minutes and no ask", row)
		}
		wantJSON(t, row.request, `{"task":"review","inputs":{"path":"docs","level":"high"},"wait":true}`)
		wantJSON(t, row.evidence, `{"class":"not_change_request","branch":"main","trusted_revision":
			{"repository":"https://git.example.com/acme/app","ref":"refs/heads/main","commit":"aaa111"}}`)
	})

	for _, name := range []string{"The same key with another request", "Another request for the same key is a conflict"} {
		t.Run(name, func(t *testing.T) {
			run := fx.newRun(t)
			step := fx.reserve(t, run)
			before := fx.rows(t, run)
			for _, edit := range []func(*CrossTenantRequest){
				func(r *CrossTenantRequest) { r.Inputs = json.RawMessage(`{"path":"docs","level":"low"}`) },
				func(r *CrossTenantRequest) { r.Inputs = nil },
				func(r *CrossTenantRequest) { r.Task = "other" },
			} {
				req := taskRequestOf(CrossTenantKindTaskStart, run, step)
				edit(&req)
				fx.wantRefusal(t, req, ReasonConflict)
			}
			fx.wantSameRows(t, run, before)
		})
	}

	t.Run("A lost answer makes no second task run", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		before := fx.rows(t, run)
		again := taskRequestOf(CrossTenantKindTaskStart, run, step)
		// The order of the keys and an absent wait are the same request.
		again.Inputs, again.Wait = json.RawMessage(`{ "level":"high", "path":"docs" }`), nil
		// A repeat needs no checkpoint.
		again.StateEpoch, again.StateGeneration = 0, 0
		fx.wantAdmission(t, again, taskAdmissionPending)
		fx.wantSameRows(t, run, before)
	})
	t.Run("Evidence that changed does not make a conflict", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		before := fx.rows(t, run)
		fx.exec(t, `UPDATE varroa.runs SET build_class = 'fork', source_branch = 'x' WHERE run_id = $1`, run.id)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStart, run, step), taskAdmissionPending)
		fx.wantSameRows(t, run, before)
	})
	t.Run("A new attempt takes a new row", func(t *testing.T) {
		run := fx.newRun(t)
		req := taskRequestOf(CrossTenantKindTaskStart, run, fx.reserve(t, run))
		req.Attempt = 2
		fx.wantAdmission(t, req, taskAdmissionPending)
		fx.wantRows(t, run, 2)
	})
	t.Run("The row 200 is the last one", func(t *testing.T) {
		run := fx.newRun(t)
		fx.fillRows(t, run, taskRowLimit-2)
		step := fx.reserve(t, run)
		fx.reserve(t, run)
		fx.wantRefusal(t, taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString()), ReasonCapped)
		fx.wantRows(t, run, taskRowLimit)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStart, run, step), taskAdmissionPending)
	})
	t.Run("Two starts reach the last place", func(t *testing.T) {
		run := fx.newRun(t)
		fx.fillRows(t, run, taskRowLimit-1)
		// The callback counts with no lock, so the parallel calls go without it.
		deps := fx.deps
		deps.OnReservation = nil
		answers := make([]CrossTenantResponse, 2)
		var wg sync.WaitGroup
		for i := range answers {
			wg.Go(func() {
				answers[i] = dispatchCrossTenant(context.Background(), CrossTenantDeps{Pool: fx.pool, AgentTaskDeps: deps},
					taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString()))
			})
		}
		wg.Wait()
		admitted, capped := 0, 0
		for _, a := range answers {
			switch {
			case a.Task != nil && a.Task.Admission == taskAdmissionPending:
				admitted++
			case a.ReasonCode == ReasonCapped:
				capped++
			}
		}
		if admitted != 1 || capped != 1 {
			t.Fatalf("answers = %+v, want one admission and one CAPPED", answers)
		}
		fx.wantRows(t, run, taskRowLimit)
	})
	t.Run("A change of the facts is no conflict", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		fx.exec(t, `UPDATE varroa.tenant_placements SET generation = 7, cell = 'cell-z', incarnation = 'uid-2' WHERE tenant = $1`, testTenant)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStart, run, step), taskAdmissionPending)
	})
}

// sameJSON compares the encoded forms of two answers.
func sameJSON(t *testing.T, a, b any) bool {
	t.Helper()
	left, err := json.Marshal(a)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	right, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	return string(left) == string(right)
}

func wantJSON(t *testing.T, got, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("decode %s: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("decode %s: %v", want, err)
	}
	if !sameJSON(t, g, w) {
		t.Errorf("value = %s, want %s", got, want)
	}
}

func TestRepeatAfterADay(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	for name, age := range map[string]string{
		"A repeat after 24 hours gets the same task run": "24 hours",
		"A build repeats its start after 30 hours":       "30 hours",
	} {
		t.Run(name, func(t *testing.T) {
			run := fx.newRun(t)
			step := fx.reserve(t, run)
			key := "pipeline:" + run.id.String() + ":" + step + ":a1"
			session := fx.link(t, run, step, taskSession{state: "running",
				context: map[string]any{"trigger": map[string]any{"type": "pipeline", "key": key}}})
			fx.exec(t, `UPDATE varroa.run_agent_tasks SET created_at = created_at - $2::interval,
				ask_deadline = ask_deadline - $2::interval WHERE run_id = $1`, run.id, age)
			fx.exec(t, `UPDATE varroa.agent_sessions SET started_at = started_at - $2::interval WHERE id = $1`, session, age)
			before, calls, sent := fx.rows(t, run), fx.reservations, fx.sent.count()

			got := fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStart, run, step), taskAdmissionAccepted)
			if got.TaskRun != session.String() || got.State != "running" {
				t.Fatalf("answer = %+v, want the first task run", got)
			}
			fx.wantSameRows(t, run, before)
			if fx.reservations != calls || fx.sent.count() != sent {
				t.Fatal("a repeat woke the start worker or sent a notification")
			}
			var sessions int
			if err := fx.db.QueryRow(`SELECT count(*) FROM varroa.agent_sessions WHERE context->'trigger'->>'key' = $1`, key).Scan(&sessions); err != nil || sessions != 1 {
				t.Fatalf("sessions of the key = %d, error %v, want 1", sessions, err)
			}
		})
	}
}

func TestReservationOrder(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// raceStart sends a start while a transaction that ran statement still holds
	// its locks. It commits that transaction after the start waits for them.
	raceStart := func(t *testing.T, run taskTestRun, reason string, statements ...string) {
		t.Helper()
		tx, err := fx.pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		for _, statement := range statements {
			if _, err := tx.Exec(ctx, statement, run.id); err != nil {
				t.Fatalf("exec: %v", err)
			}
		}
		done := make(chan struct{})
		var resp CrossTenantResponse
		go func() {
			defer close(done)
			resp = dispatchCrossTenant(ctx, CrossTenantDeps{Pool: fx.pool, AgentTaskDeps: fx.deps},
				taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString()))
		}()
		waitForLockWaiters(ctx, t, fx.db, 1, done)
		select {
		case <-done:
			t.Fatalf("the start did not wait for the other writer: %+v", resp)
		default:
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit: %v", err)
		}
		<-done
		if resp.ReasonCode != reason || resp.Task != nil {
			t.Fatalf("answer = %+v, want %s", resp, reason)
		}
		fx.wantRows(t, run, 0)
	}

	t.Run("The run ends before the commit", func(t *testing.T) {
		raceStart(t, fx.newRun(t), ReasonRunEnded,
			`SELECT 1 FROM varroa.run_intents WHERE run_id = $1 FOR UPDATE`,
			`UPDATE varroa.runs SET status = 'COMPLETED', result = 'SUCCESS', ended_at = now() WHERE run_id = $1`)
	})
	t.Run("The run moves before the commit", func(t *testing.T) {
		raceStart(t, fx.newRun(t), ReasonNotOwner,
			`UPDATE varroa.run_intents SET cell = 'cell-b', cell_instance = 'pod-live' WHERE run_id = $1`)
	})
	t.Run("A writer with no intent lock is ordered too", func(t *testing.T) {
		raceStart(t, fx.newRun(t), ReasonRunEnded,
			`UPDATE varroa.runs SET status = 'DUPLICATE' WHERE run_id = $1`)
	})
	t.Run("The run ends after the commit", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		before := fx.rows(t, run)
		fx.complete(t, run)
		fx.wantSameRows(t, run, before)
		fx.wantRefusal(t, taskRequestOf(CrossTenantKindTaskStatus, run, step), ReasonRunEnded)
	})
	t.Run("No tenant grant stands behind a start by a build", func(t *testing.T) {
		// The recorder reads no person. The build of a person with tenant write
		// gets the same reservation, and the task itself decides later.
		run := fx.newRun(t)
		fx.exec(t, `UPDATE varroa.run_intents SET actor = 'writer' WHERE run_id = $1`, run.id)
		step := fx.reserve(t, run)
		var request, evidence string
		if err := fx.db.QueryRow(`SELECT request::text, evidence::text FROM varroa.run_agent_tasks WHERE step_id = $1`, step).Scan(&request, &evidence); err != nil {
			t.Fatalf("read the row: %v", err)
		}
		wantJSON(t, request, `{"task":"review","inputs":{"path":"docs","level":"high"},"wait":true}`)
		var facts map[string]any
		if err := json.Unmarshal([]byte(evidence), &facts); err != nil {
			t.Fatalf("decode the evidence: %v", err)
		}
		for name := range facts {
			if name != "class" && name != "branch" && name != "trusted_revision" {
				t.Errorf("the evidence holds %q", name)
			}
		}
	})
}

func TestReservationCallback(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	run := fx.newRun(t)
	step := uuid.NewString()
	seen := -1
	count := fx.deps.OnReservation
	fx.deps.OnReservation = func() {
		// Another connection reads the row, so the commit is done.
		seen = len(fx.rows(t, run))
		count()
	}

	t.Run("a reservation", func(t *testing.T) {
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStart, run, step), taskAdmissionPending)
		if fx.reservations != 1 || seen != 1 {
			t.Fatalf("callbacks = %d, rows at the callback = %d, want 1 and 1", fx.reservations, seen)
		}
		if fx.sent.count() != 1 {
			t.Fatalf("notifications = %d, want 1", fx.sent.count())
		}
		got := fx.sent.payload(0)
		got.Seq, got.At = 0, time.Time{}
		want := RunNotification{Kind: "task", Cluster: testCluster, Tenant: testTenant, JobPath: testJobPath, RunID: run.id.String()}
		if got != want {
			t.Fatalf("notification = %+v, want %+v", got, want)
		}
	})
	t.Run("a repeat and a refusal", func(t *testing.T) {
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStart, run, step), taskAdmissionPending)
		refused := taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString())
		refused.StateGeneration = 99
		fx.wantRefusal(t, refused, ReasonNotReady)
		if fx.reservations != 1 || fx.sent.count() != 1 {
			t.Fatalf("callbacks = %d, notifications = %d, want 1 and 1", fx.reservations, fx.sent.count())
		}
	})
	t.Run("a rollback", func(t *testing.T) {
		if _, err := fx.db.Exec(`
			CREATE FUNCTION varroa.refuse_commit() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'refused at the commit'; END $$;
			CREATE CONSTRAINT TRIGGER refuse_commit AFTER INSERT ON varroa.run_agent_tasks
			DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION varroa.refuse_commit()`); err != nil {
			t.Fatalf("create the trigger: %v", err)
		}
		resp := dispatchCrossTenant(context.Background(), CrossTenantDeps{Pool: fx.pool, AgentTaskDeps: fx.deps},
			taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString()))
		if resp.Code != CodeInternal || resp.Task != nil {
			t.Fatalf("answer = %+v, want a fault and no task", resp)
		}
		if fx.reservations != 1 || fx.sent.count() != 1 {
			t.Fatalf("callbacks = %d, notifications = %d after a rollback, want 1 and 1", fx.reservations, fx.sent.count())
		}
		fx.wantRows(t, run, 1)
		if _, err := fx.db.Exec(`DROP TRIGGER refuse_commit ON varroa.run_agent_tasks`); err != nil {
			t.Fatalf("drop the trigger: %v", err)
		}
	})
	t.Run("no callback and no notifier", func(t *testing.T) {
		fx.deps.OnReservation, fx.deps.Runs = nil, nil
		step := fx.reserve(t, run)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), taskAdmissionPending)
	})
}

// exportsOf replaces the exports of the tenant beta, which has the Tenant object
// uid. The first call places the tenant.
func (fx *taskFixture) exportsOf(t *testing.T, uid, exports string) {
	t.Helper()
	fx.exec(t, `
		INSERT INTO varroa.tenant_placements (cluster, tenant, namespace, cell, generation, incarnation, policy)
		VALUES ($1, 'beta', 'jenkins', 'cell-beta', 1, $2, jsonb_build_object('exports', $3::jsonb))
		ON CONFLICT (cluster, tenant) DO UPDATE SET incarnation = EXCLUDED.incarnation, policy = EXCLUDED.policy`,
		testCluster, uid, exports)
}

// foreignSession is the session of the tenant beta that the agent runner makes for the
// start of req.
func (fx *taskFixture) foreignSession(t *testing.T, run taskTestRun, req CrossTenantRequest) uuid.UUID {
	t.Helper()
	id := fx.buildSession(t, run, req.StepID, "running", nil)
	fx.exec(t, `UPDATE varroa.agent_sessions SET tenant = 'beta', principal = 'agent:ns-beta/beta/tasks/review',
		context = context || '{"tenant":"beta","tenantUID":"uid-beta","task":{"namespace":"ns-beta","name":"review","uid":"task-uid"}}'
		WHERE id = $1`, id)
	return id
}

// startOf is the start of the named task from a new step of run.
func startOf(run taskTestRun, task string) CrossTenantRequest {
	req := taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString())
	req.Task = task
	return req
}

func TestExportedTaskStart(t *testing.T) {
	t.Parallel()

	const reviewToAcme = `[{"tasks":["review"],"callers":["acme"]}]`
	fx := newTaskFixture(t)
	fx.exec(t, `UPDATE varroa.tenant_placements SET incarnation = 'uid-acme' WHERE tenant = $1`, testTenant)
	fx.exportsOf(t, "uid-beta", reviewToAcme)

	target := func(t *testing.T, run taskTestRun) (tenant, name, uid, caller, request string) {
		t.Helper()
		fx.wantRows(t, run, 1)
		if err := fx.db.QueryRow(`SELECT task_tenant, task_name, task_tenant_uid, tenant, request->>'task'
			FROM varroa.run_agent_tasks WHERE run_id = $1`, run.id).Scan(&tenant, &name, &uid, &caller, &request); err != nil {
			t.Fatal(err)
		}
		return tenant, name, uid, caller, request
	}

	t.Run("An exported task starts", func(t *testing.T) {
		run := fx.newRun(t)
		req := startOf(run, "beta/review")
		want := TaskAnswer{Admission: taskAdmissionPending, Task: "review", Tenant: "beta"}
		// The second call is the repeat of the same step.
		for range 2 {
			if got := fx.wantAdmission(t, req, taskAdmissionPending); !sameJSON(t, got, want) {
				t.Fatalf("answer = %+v, want %+v", got, want)
			}
		}
		if tenant, name, uid, caller, request := target(t, run); tenant != "beta" || name != "review" || uid != "uid-beta" ||
			caller != testTenant || request != "beta/review" {
			t.Errorf("row = task %s/%s of %s, caller %s, request %s", tenant, name, uid, caller, request)
		}
	})
	t.Run("The own tenant needs no export", func(t *testing.T) {
		run := fx.newRun(t)
		fx.exec(t, `UPDATE varroa.run_intents SET incarnation = 'uid-acme' WHERE run_id = $1`, run.id)
		fx.wantAdmission(t, startOf(run, testTenant+"/fix"), taskAdmissionPending)
		if tenant, name, uid, _, _ := target(t, run); tenant != testTenant || name != "fix" || uid != "uid-acme" {
			t.Errorf("row = task %s/%s of %s", tenant, name, uid)
		}
	})
	for _, name := range []string{"A task with no export is refused", "The message tells nothing about the other tenant", "A task with no export gives no hint"} {
		t.Run(name, func(t *testing.T) {
			fx.exec(t, `UPDATE varroa.tenant_placements SET policy = '{"exports":[{"tasks":["scan"],"callers":["acme"]}]}' WHERE tenant = 'beta'`)
			defer fx.exportsOf(t, "uid-beta", reviewToAcme)
			run := fx.newRun(t)
			first := fx.wantRefusal(t, startOf(run, "beta/review"), ReasonTaskNotAvailable)
			for _, task := range []string{"beta/absent", "ghost/review"} {
				got := fx.wantRefusal(t, startOf(run, task), ReasonTaskNotAvailable)
				if got.Message != first.Message || strings.Contains(got.Message, "beta") || strings.Contains(got.Message, "export") {
					t.Errorf("the message for %s = %q, and for beta/review = %q", task, got.Message, first.Message)
				}
			}
			fx.wantRows(t, run, 0)
		})
	}
	t.Run("The export ends during the task run", func(t *testing.T) {
		run := fx.newRun(t)
		req := startOf(run, "beta/review")
		fx.wantAdmission(t, req, taskAdmissionPending)
		session := fx.foreignSession(t, run, req)
		if !fx.linkSession(t, run, req.StepID, session) {
			t.Fatal("the session was not linked")
		}
		fx.exportsOf(t, "uid-beta", "[]")
		defer fx.exportsOf(t, "uid-beta", reviewToAcme)

		status := taskRequestOf(CrossTenantKindTaskStatus, run, req.StepID)
		if got := fx.wantAdmission(t, status, taskAdmissionAccepted); got.State != "running" {
			t.Fatalf("state = %q, want running", got.State)
		}
		fx.event(t, session, "result", `{"result":{"verdict":"ok"}}`)
		fx.endSession(t, session, "completed")
		got := fx.wantAdmission(t, status, taskAdmissionAccepted)
		if got.State != "completed" || got.Tenant != "beta" || got.Task != "review" {
			t.Errorf("answer = %+v, want the completed task beta/review", got)
		}
		wantJSON(t, string(got.Result), `{"verdict":"ok"}`)
		// A repeat of the start reads the row and no export.
		fx.wantAdmission(t, req, taskAdmissionAccepted)
		fx.wantRefusal(t, startOf(run, "beta/review"), ReasonTaskNotAvailable)
	})
	t.Run("The Tenant object of the task changes after the admission", func(t *testing.T) {
		// The worker asks for each pending row, and this test counts the reads of one ask.
		fx.exec(t, `DELETE FROM varroa.run_agent_tasks WHERE admission = 'pending'`)
		run := fx.newRun(t)
		req := startOf(run, "beta/review")
		fx.wantAdmission(t, req, taskAdmissionPending)
		fx.exportsOf(t, "uid-new", reviewToAcme)
		defer fx.exportsOf(t, "uid-beta", reviewToAcme)
		// The cache of the runner holds the old object. The API server has the new one.
		runner := &apiRunner{cached: "uid-beta", present: "uid-new"}
		doJobs(fx.startWorker(runner.start(t, fx)).next)
		if row := fx.oneRow(t, run); row.Admission != taskAdmissionRefused || row.AdmissionReason != ReasonTaskNotAvailable || row.SessionID != "" || fx.sessionsOf(t, run) != 0 {
			t.Errorf("row = %+v with %d sessions, want a refusal with no session", row, fx.sessionsOf(t, run))
		}
		if runner.reads != 1 {
			t.Errorf("%d reads of the API server, want 1", runner.reads)
		}

		// A reservation of the present object starts, also with the old one in the cache.
		run = fx.newRun(t)
		fx.wantAdmission(t, startOf(run, "beta/review"), taskAdmissionPending)
		doJobs(fx.startWorker(runner.start(t, fx)).next)
		if row := fx.oneRow(t, run); row.Admission != taskAdmissionAccepted || row.SessionID == "" || fx.sessionsOf(t, run) != 1 {
			t.Errorf("row = %+v with %d sessions, want one session", row, fx.sessionsOf(t, run))
		}
		if runner.reads != 3 {
			t.Errorf("%d reads of the API server, want one more before the lock and one under it", runner.reads)
		}
	})
}

// TestStartWithNoTenantRead has an API server with no answer for the Tenant of an exported
// task.
func TestStartWithNoTenantRead(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T) (*taskFixture, taskTestRun, CrossTenantRequest, *apiRunner, *TaskStartWorker) {
		t.Helper()
		t.Parallel()
		fx := newTaskFixture(t)
		fx.exportsOf(t, "uid-beta", `[{"tasks":["review"],"callers":["acme"]}]`)
		run := fx.newRun(t)
		req := startOf(run, "beta/review")
		fx.wantAdmission(t, req, taskAdmissionPending)
		runner := &apiRunner{cached: "uid-beta", present: "uid-beta", fault: errors.New("the API server is down")}
		w := fx.startWorker(runner.start(t, fx))
		if n := doJobs(w.next); n != 1 {
			t.Fatalf("%d asks, want 1", n)
		}
		status := taskRequestOf(CrossTenantKindTaskStatus, run, req.StepID)
		fx.wantAdmission(t, status, taskAdmissionPending)
		if n := doJobs(w.next); n != 0 {
			t.Fatalf("%d asks inside the lease, want 0", n)
		}
		fx.endLeases(t)
		return fx, run, status, runner, w
	}
	t.Run("the next ask starts the task", func(t *testing.T) {
		fx, run, status, runner, w := setup(t)
		runner.fault = nil
		doJobs(w.next)
		fx.wantAdmission(t, status, taskAdmissionAccepted)
		if n := fx.sessionsOf(t, run); n != 1 {
			t.Errorf("%d sessions, want 1", n)
		}
	})
	t.Run("the deadline ends the start", func(t *testing.T) {
		fx, run, status, runner, w := setup(t)
		doJobs(w.next)
		fx.passDeadline(t)
		fx.endLeases(t)
		runner.fault = nil
		if n := doJobs(w.next); n != 0 {
			t.Errorf("%d asks after the deadline", n)
		}
		fx.round(t, nil)
		if got := fx.wantAdmission(t, status, taskAdmissionStartLost); got.AdmissionReason != "" {
			t.Errorf("reason = %q, want none", got.AdmissionReason)
		}
		if n := fx.sessionsOf(t, run); n != 0 {
			t.Errorf("%d sessions, want 0", n)
		}
	})
}

// sessionsOf counts the sessions that run started.
func (fx *taskFixture) sessionsOf(t *testing.T, run taskTestRun) (n int) {
	t.Helper()
	if err := fx.db.QueryRow(`SELECT count(*) FROM varroa.agent_sessions WHERE context #>> '{caller,runID}' = $1`, run.id.String()).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// staticObjects is a complete cache of the agent runner.
type staticObjects struct{ in accept.Input }

func (o staticObjects) Snapshot() accept.Input { return o.in }
func (o staticObjects) Synced() bool           { return true }

// apiRunner is the start check of the agent runner over the database of a fixture. Its
// cluster has the Tenant beta, which exports its task review to the tenant acme. The
// cache and the API server can hold two objects of that name.
type apiRunner struct {
	cached, present types.UID
	// fault is the answer of the API server in place of the object.
	fault error
	// reads counts the reads of the API server.
	reads int
}

func (r *apiRunner) tenant(uid types.UID) v1alpha1.Tenant {
	return v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "beta", UID: uid},
		Spec: v1alpha1.TenantSpec{Namespaces: []string{"ns-beta"}, Pipelines: &v1alpha1.TenantPipelinesSpec{
			Exports: []v1alpha1.TenantExport{{Tasks: []string{"review"}, Callers: []string{testTenant}}},
		}},
	}
}

func (r *apiRunner) start(t *testing.T, fx *taskFixture) *taskRunner {
	t.Helper()
	pg, err := agentstore.FromPool(t.Context(), fx.pool, agentstore.Options{})
	if err != nil {
		t.Fatal(err)
	}
	objects := staticObjects{accept.Input{MaxPerTenant: 20, Tenants: []v1alpha1.Tenant{r.tenant(r.cached)}, Tasks: []v1alpha1.AgentTask{{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-beta", Name: "review", UID: "task-uid"},
		Spec: v1alpha1.AgentTaskSpec{
			TenantRef: v1alpha1.AgentTaskTenantRef{Name: "beta"}, Model: "m", Goal: "goal", Command: []string{"run"},
			Image:    "registry.example.com/agent@sha256:" + strings.Repeat("a", 64),
			Triggers: []v1alpha1.AgentTaskTrigger{{Type: v1alpha1.AgentTaskTriggerPipeline}},
		},
	}}}}
	quiet := slog.New(slog.DiscardHandler)
	responder := &starts.PipelineResponder{
		Creator: &starts.Creator{
			PG: pg, Cache: objects, Cluster: testCluster, Now: time.Now, Logger: quiet,
			ReadTenant: func(context.Context, string) (*v1alpha1.Tenant, error) {
				r.reads++
				if r.fault != nil {
					return nil, r.fault
				}
				tenant := r.tenant(r.present)
				return &tenant, nil
			},
			Settings:     func(context.Context, pgx.Tx) (agent.Settings, error) { return agent.Settings{}, nil },
			SandboxReady: func(context.Context, string) (bool, string) { return true, "" },
			Validate:     validate.Options{MaxTimeout: time.Hour, MaxCPU: resource.MustParse("2"), MaxMemory: resource.MustParse("4Gi")},
		},
		FollowUps: starts.FollowUps{Cache: objects, Records: pg, Cluster: testCluster},
		Runs:      pg, Now: time.Now, Logger: quiet,
	}
	return &taskRunner{onStart: func(ask pipeapi.StartAsk) (pipeapi.StartReply, error) {
		reply, ok := responder.Start(context.Background(), ask)
		if !ok {
			return pipeapi.StartReply{}, errNoTaskAnswer
		}
		return reply, nil
	}}
}

func TestMaskedVetoes(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	mp, reader := newTestMeterProvider(t)
	metrics, err := NewCrossTenantMetrics(mp)
	if err != nil {
		t.Fatal(err)
	}
	run := fx.newRun(t)
	refused := func(t *testing.T, exports string) string {
		t.Helper()
		fx.exportsOf(t, "uid-beta", exports)
		data, err := json.Marshal(startOf(run, "beta/review"))
		if err != nil {
			t.Fatal(err)
		}
		deps := CrossTenantDeps{Pool: fx.pool, Metrics: metrics, AgentTaskDeps: fx.deps}
		return string(handleCrossTenantBytes(slog.New(slog.DiscardHandler), deps, data))
	}
	jobOnly := refused(t, `[{"job":"review","callers":["acme"]}]`)
	notNamed := refused(t, `[{"tasks":["review"],"callers":["payments"]}]`)
	if jobOnly != notNamed || !strings.Contains(jobOnly, ReasonTaskNotAvailable) {
		t.Errorf("the answers differ or hold another reason:\n%s\n%s", jobOnly, notNamed)
	}
	for _, reason := range []string{denialReasonNoTaskExport, denialReasonCallerNotListed} {
		if got := fanoutMetricSum(t, reader, "recorder_crosstenant_grant_denied_total", map[string]string{"reason": reason}); got != 1 {
			t.Errorf("denials with the reason %s = %d, want 1", reason, got)
		}
	}
	fx.wantRows(t, run, 0)
}

func TestCallerAnswersAreNotMasked(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	// The task has no export, so only the order of the checks gives these answers.
	fx.exportsOf(t, "uid-beta", "[]")
	run := fx.newRun(t)

	stale := startOf(run, "beta/review")
	stale.PlacementGeneration--
	fx.wantRefusal(t, stale, ReasonNotReady)

	foreign := startOf(run, "beta/review")
	foreign.CallerRunID = uuid.NewString()
	fx.wantRefusal(t, foreign, ReasonNotFound)

	// The dispatch turns this error into the fault UNAVAILABLE, and the step calls again.
	facts := callerFacts{intent: &intentRow{tenant: testTenant}, placed: true}
	facts.placement = alphaPlacement(t)
	req := CrossTenantRequest{Cluster: "core", Namespace: "ns-alpha", Cell: "cell-alpha", PlacementGeneration: 3, Task: "beta/review"}
	if _, refusal, err := startTarget(context.Background(), noReadTx{}, req, facts); refusal != nil || classifyDBError(err) != CodeUnavailable {
		t.Errorf("a failed read of the export = refusal %+v, error %v; want the error alone", refusal, err)
	}
}

// noReadTx is a transaction that lost its database.
type noReadTx struct{ pgx.Tx }

func (noReadTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, context.DeadlineExceeded
}
