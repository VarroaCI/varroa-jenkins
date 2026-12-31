package recordstore

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
)

// wantSent runs fn and tests the count of the notifications that it sends. Each
// one must name run and hold no fact of the task.
func (fx *taskFixture) wantSent(t *testing.T, run taskTestRun, want int, fn func()) {
	t.Helper()
	before := fx.sent.count()
	fn()
	if got := fx.sent.count() - before; got != want {
		t.Fatalf("%d notifications, want %d", got, want)
	}
	for i := before; i < fx.sent.count(); i++ {
		n := fx.sent.payload(i)
		n.Seq, n.At = 0, fx.sent.payload(0).At
		want := RunNotification{Kind: "task", Cluster: testCluster, Tenant: testTenant, JobPath: testJobPath, RunID: run.id.String(), At: n.At}
		if n != want {
			t.Fatalf("notification = %+v, want %+v", n, want)
		}
	}
}

func TestTaskNotification(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	t.Run("A link publishes one notification", func(t *testing.T) {
		run := fx.newRun(t)
		fx.buildSession(t, run, fx.reserve(t, run), "running", nil)
		fx.wantSent(t, run, 1, func() { fx.round(t, nil) })
		fx.wantSent(t, run, 0, func() { fx.round(t, nil) })
	})
	t.Run("A rolled-back link publishes nothing", func(t *testing.T) {
		run := fx.newRun(t)
		session := fx.buildSession(t, run, fx.reserve(t, run), "running", nil)
		fx.refuseCommits(t)
		fx.wantSent(t, run, 0, func() {
			if _, err := applyTaskNotice(context.Background(), fx.pool, session, fx.workerDeps().logger()); err == nil {
				t.Error("the link did not roll back")
			}
		})
		fx.allowCommits(t)
		fx.round(t, nil)
	})
	t.Run("A cancel request publishes", func(t *testing.T) {
		run, _, _ := fx.linked(t)
		fx.completeWith(t, run, "FAILURE")
		// The lock of the round is free when the notification leaves.
		var free bool
		send := fx.deps.Runs.send
		fx.deps.Runs.send = func(subject string, data []byte) error {
			fx.holdRoundLock(t)()
			free = true
			return send(subject, data)
		}
		defer func() { fx.deps.Runs.send = send }()
		fx.wantSent(t, run, 1, func() { fx.round(t, nil) })
		if !free || subjectOf(fx) != "runs.core.acme" {
			t.Fatalf("subject = %s", subjectOf(fx))
		}
	})
	t.Run("A repeated cancel publishes nothing", func(t *testing.T) {
		run, step, _ := fx.linked(t)
		cancel := taskRequestOf(CrossTenantKindTaskCancel, run, step)
		fx.wantSent(t, run, 1, func() { fx.wantAdmission(t, cancel, taskAdmissionAccepted) })
		fx.wantSent(t, run, 0, func() { fx.wantAdmission(t, cancel, taskAdmissionAccepted) })
		fx.completeWith(t, run, "ABORTED")
		fx.wantSent(t, run, 0, func() { fx.round(t, nil) })
	})
	t.Run("A lease publishes nothing", func(t *testing.T) {
		run := fx.newRun(t)
		fx.reserve(t, run)
		fx.wantSent(t, run, 0, func() {
			if n := doJobs(fx.startWorker(&taskRunner{}).next); n != 1 {
				t.Fatalf("asks = %d", n)
			}
		})
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET admission = 'refused' WHERE run_id = $1`, run.id)
	})
	t.Run("The audit time and the scan time publish nothing", func(t *testing.T) {
		audited, _ := fx.cancelledRun(t)
		scanned := fx.newRun(t)
		fx.reserve(t, scanned)
		fx.wantSent(t, audited, 0, func() {
			fx.cancelWorker(&taskRunner{}).writeOwedAudits(context.Background())
			fx.round(t, nil)
		})
		if fx.oneRow(t, audited).CancelAuditedAt == nil || fx.oneRow(t, scanned).KeyScannedAt == nil {
			t.Fatal("the two times are not written")
		}
	})
	t.Run("The next time of a cancel publishes nothing", func(t *testing.T) {
		run, step, _ := fx.linked(t)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, step), taskAdmissionAccepted)
		fx.wantSent(t, run, 0, func() { doJobs(fx.cancelWorker(&taskRunner{}).next) })
	})
	t.Run("A marker row publishes nothing", func(t *testing.T) {
		run := fx.newRun(t)
		fx.wantSent(t, run, 0, func() {
			fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskCancel, run, uuid.NewString()), taskAdmissionCancelled)
			fx.round(t, nil)
		})
	})
	t.Run("A task run ends after its build", func(t *testing.T) {
		run, _, session := fx.linked(t)
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET start_mode = 'started', waited = false WHERE run_id = $1`, run.id)
		fx.completeWith(t, run, "SUCCESS")
		// The end of the build stores no cancel on the live task run.
		fx.wantSent(t, run, 0, func() { fx.round(t, nil) })
		fx.endSession(t, session, "completed")
		fx.wantSent(t, run, 1, func() { fx.round(t, nil) })
	})
	t.Run("A task notification carries identity and no task facts", func(t *testing.T) {
		run, _, session := fx.linked(t)
		fx.endSession(t, session, "failed")
		fx.wantSent(t, run, 1, func() { fx.round(t, nil) })
		raw, err := json.Marshal(fx.sent.payload(fx.sent.count() - 1))
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		if body["status"] != "" || body["result"] != "" || body["state"] != nil {
			t.Errorf("body = %s", raw)
		}
		if text := string(raw); strings.Contains(text, "review") || strings.Contains(text, session.String()) || strings.Contains(text, "failed") {
			t.Errorf("the body holds a fact of the task: %s", raw)
		}
	})
}

func subjectOf(fx *taskFixture) string {
	fx.sent.mu.Lock()
	defer fx.sent.mu.Unlock()
	return fx.sent.subjects[len(fx.sent.subjects)-1]
}

// refuseCommits makes the database refuse the commit of each change of a link row.
func (fx *taskFixture) refuseCommits(t *testing.T) {
	t.Helper()
	if _, err := fx.db.Exec(`
		CREATE OR REPLACE FUNCTION varroa.refuse_commit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'the test refuses the commit'; END $$;
		CREATE CONSTRAINT TRIGGER refuse_commit AFTER INSERT OR UPDATE ON varroa.run_agent_tasks
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION varroa.refuse_commit()`); err != nil {
		t.Fatalf("refuse the commits: %v", err)
	}
}

func (fx *taskFixture) allowCommits(t *testing.T) {
	t.Helper()
	if _, err := fx.db.Exec(`DROP TRIGGER refuse_commit ON varroa.run_agent_tasks`); err != nil {
		t.Fatal(err)
	}
}

// taskWriterCases gives one case for each path that owes a notification. A case
// prepares its rows and answers the run and the write.
func taskWriterCases() map[string]func(t *testing.T, fx *taskFixture) (taskTestRun, func()) {
	ctx := context.Background()
	reserved := func(t *testing.T, fx *taskFixture) (taskTestRun, string) {
		run := fx.newRun(t)
		return run, fx.reserve(t, run)
	}
	round := func(fx *taskFixture) { _ = RunTaskLinkRound(ctx, fx.pool, TaskLinkConfig{Runs: fx.deps.Runs}) }
	dispatch := func(fx *taskFixture, req CrossTenantRequest) {
		dispatchCrossTenant(ctx, CrossTenantDeps{Pool: fx.pool, AgentTaskDeps: fx.deps}, req)
	}
	notice := func(fx *taskFixture, session uuid.UUID) {
		(&taskNotices{deps: fx.workerDeps()}).handle(ctx, taskNotice(session, "agent_task"))
	}
	return map[string]func(t *testing.T, fx *taskFixture) (taskTestRun, func()){
		"a reservation": func(t *testing.T, fx *taskFixture) (taskTestRun, func()) {
			run := fx.newRun(t)
			return run, func() { dispatch(fx, taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString())) }
		},
		"the cancel request of a step": func(t *testing.T, fx *taskFixture) (taskTestRun, func()) {
			run, step, _ := fx.linked(t)
			return run, func() { dispatch(fx, taskRequestOf(CrossTenantKindTaskCancel, run, step)) }
		},
		"a join": func(t *testing.T, fx *taskFixture) (taskTestRun, func()) {
			run, step, _ := fx.started(t)
			return run, func() { dispatch(fx, joinRequest(run, step, joinA)) }
		},
		"the stop of a join": func(t *testing.T, fx *taskFixture) (taskTestRun, func()) {
			run, step, _ := fx.started(t)
			return run, func() { dispatch(fx, stopRequest(run, step, joinA)) }
		},
		"the link of an answer": func(t *testing.T, fx *taskFixture) (taskTestRun, func()) {
			run, step := reserved(t, fx)
			session := fx.buildSession(t, run, step, "running", nil)
			w := fx.startWorker(&taskRunner{onStart: func(pipeapi.StartAsk) (pipeapi.StartReply, error) {
				return sessionReply(pipeapi.OutcomeCreated, session), nil
			}})
			ask, err := w.lease(ctx)
			if err != nil || ask == nil {
				t.Fatalf("lease: %v, %v", ask, err)
			}
			return run, func() { w.ask(ctx, *ask) }
		},
		"a refusal": func(t *testing.T, fx *taskFixture) (taskTestRun, func()) {
			run, _ := reserved(t, fx)
			w := fx.startWorker(&taskRunner{onStart: refused(pipeapi.ReasonExpired)})
			ask, err := w.lease(ctx)
			if err != nil || ask == nil {
				t.Fatalf("lease: %v, %v", ask, err)
			}
			return run, func() { w.ask(ctx, *ask) }
		},
		"the link of a notice": func(t *testing.T, fx *taskFixture) (taskTestRun, func()) {
			run, step := reserved(t, fx)
			session := fx.buildSession(t, run, step, "running", nil)
			return run, func() { notice(fx, session) }
		},
		"the link of the scan": func(t *testing.T, fx *taskFixture) (taskTestRun, func()) {
			run, step := reserved(t, fx)
			fx.buildSession(t, run, step, "completed", nil)
			return run, func() { round(fx) }
		},
		"the row of an orphan": func(t *testing.T, fx *taskFixture) (taskTestRun, func()) {
			run := fx.newRun(t)
			fx.buildSession(t, run, uuid.NewString(), "running", nil)
			return run, func() { round(fx) }
		},
		"a lost start": func(t *testing.T, fx *taskFixture) (taskTestRun, func()) {
			run, _ := reserved(t, fx)
			fx.passDeadline(t)
			return run, func() { round(fx) }
		},
		"the follow of a notice": func(t *testing.T, fx *taskFixture) (taskTestRun, func()) {
			run, _, session := fx.linked(t)
			fx.endSession(t, session, "completed")
			return run, func() { notice(fx, session) }
		},
		"the follow of a cancel": func(t *testing.T, fx *taskFixture) (taskTestRun, func()) {
			run, _, session := fx.linked(t)
			fx.endSession(t, session, "cancelled")
			w := fx.cancelWorker(&taskRunner{onCancel: answer(pipeapi.AnswerEnded)})
			return run, func() {
				w.send(ctx, taskCancelAsk{session: session, reason: "step_stopped", tenant: testTenant, runID: run.id})
			}
		},
		"the follow of the round": func(t *testing.T, fx *taskFixture) (taskTestRun, func()) {
			run, _, session := fx.linked(t)
			fx.endSession(t, session, "completed")
			return run, func() { round(fx) }
		},
		"the copy of the session retention": func(t *testing.T, fx *taskFixture) (taskTestRun, func()) {
			run, _, session := fx.linked(t)
			fx.endSession(t, session, "completed")
			return run, func() { _, _ = fx.deleteSessions(fx.deps.Runs) }
		},
		"the cancel request of the round": func(t *testing.T, fx *taskFixture) (taskTestRun, func()) {
			run, _, _ := fx.linked(t)
			fx.completeWith(t, run, "FAILURE")
			return run, func() { round(fx) }
		},
	}
}

// TestEachWriterNotifies runs each writer that owes a notification one time with a
// commit and one time with a rollback.
func TestEachWriterNotifies(t *testing.T) {
	t.Parallel()

	for name, prepare := range taskWriterCases() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fx := newTaskFixture(t)
			run, write := prepare(t, fx)
			before := fx.rows(t, run)
			fx.refuseCommits(t)
			fx.wantSent(t, run, 0, write)
			fx.wantSameRows(t, run, before)
			fx.allowCommits(t)
			fx.wantSent(t, run, 1, write)
			if after := fx.rows(t, run); slices.Equal(before, after) {
				t.Error("the write changed no row")
			}
		})
	}
}

// TestLinkRowWriters lists each statement that writes run_agent_tasks, by the file
// and the declaration that hold it. A statement that owes a notification names its
// case of TestEachWriterNotifies. A new statement fails this test until the list
// has it.
func TestLinkRowWriters(t *testing.T) {
	t.Parallel()

	// A bookkeeping statement changes no fact that a reader sees.
	const bookkeeping = ""
	want := map[string][]string{
		"agenttask_start.go reserveTaskRow":   {"a reservation"},
		"agenttask_cancel.go storeTaskCancel": {"the cancel request of a step"},
		// The stop of a join runs the same statement.
		"agenttask_join.go addTaskJoin":                    {"a join"},
		"agenttask_link.go linkTaskSession":                {"the link of an answer"},
		"agenttask_link.go followTaskSessionsSQL":          {"the follow of the round"},
		"agenttask_link.go repairTaskOrphan":               {"the row of an orphan"},
		"agenttask_start_worker.go TaskStartWorker.refuse": {"a refusal"},
		"agenttask_round.go taskLinkPass.loseStarts":       {"a lost start"},
		"agenttask_round.go cancelEndedTasksSQL":           {"the cancel request of the round"},

		"agenttask_cancel.go markCancelBeforeStart":           {bookkeeping},
		"agenttask_start_worker.go TaskStartWorker.lease":     {bookkeeping},
		"agenttask_round.go taskLinkPass.scanKeys":            {bookkeeping, bookkeeping},
		"agenttask_cancel_worker.go TaskCancelWorker.takeDue": {bookkeeping},
		"agenttask_audit.go writeTaskCancelAudit":             {bookkeeping},

		"retention_agent.go copyTaskEndsSQL": {"the copy of the session retention"},
		// The run of the row goes in the same transaction, so no reader has a row to
		// refresh.
		"retention_tenant.go purgeRunBatch":               {bookkeeping},
		"retention_partitions.go dropUnheldRunsPartition": {bookkeeping},
	}
	cases := taskWriterCases()
	for name, statements := range want {
		for _, c := range statements {
			if c != bookkeeping && cases[c] == nil {
				t.Errorf("%s names the case %q, which does not exist", name, c)
			}
		}
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]int{}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), entry.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for name, count := range linkRowWrites(file) {
			found[entry.Name()+" "+name] += count
		}
	}
	for name, count := range found {
		if count != len(want[name]) {
			t.Errorf("%s holds %d statements that write run_agent_tasks, and this list holds %d", name, count, len(want[name]))
		}
	}
	for name := range want {
		if found[name] == 0 {
			t.Errorf("%s holds no statement that writes run_agent_tasks", name)
		}
	}
}

var linkRowWrite = regexp.MustCompile(`(?i)(INSERT\s+INTO|UPDATE|DELETE\s+FROM|MERGE\s+INTO)\s+(ONLY\s+)?(varroa\.)?run_agent_tasks\b`)

// linkRowWrites counts the write statements of each declaration of file. The name
// of a method has its receiver.
func linkRowWrites(file *ast.File) map[string]int {
	found := map[string]int{}
	count := func(name string, node ast.Node) {
		ast.Inspect(node, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if writes := len(linkRowWrite.FindAllString(lit.Value, -1)); writes > 0 {
					found[name] += writes
				}
			}
			return true
		})
	}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			name := d.Name.Name
			if d.Recv != nil {
				recv := d.Recv.List[0].Type
				if star, ok := recv.(*ast.StarExpr); ok {
					recv = star.X
				}
				name = types.ExprString(recv) + "." + name
			}
			count(name, d)
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				if v, ok := spec.(*ast.ValueSpec); ok {
					count(v.Names[0].Name, v)
				}
			}
		}
	}
	return found
}
