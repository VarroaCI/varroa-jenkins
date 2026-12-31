package recordstore

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/bus/bustest"
)

func refused(reason string) func(pipeapi.StartAsk) (pipeapi.StartReply, error) {
	return func(pipeapi.StartAsk) (pipeapi.StartReply, error) {
		return pipeapi.StartReply{Outcome: pipeapi.OutcomeRefused, Reason: reason}, nil
	}
}

func sessionReply(outcome string, session uuid.UUID) pipeapi.StartReply {
	return pipeapi.StartReply{Outcome: outcome, SessionID: session.String()}
}

func TestStartWorker(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	setup := func(t *testing.T) (*taskFixture, taskTestRun, string, *taskRunner, *TaskStartWorker) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		runner := &taskRunner{}
		return fx, run, step, runner, fx.startWorker(runner)
	}
	// create gives the first ask a session and each later ask the same one.
	create := func(t *testing.T, fx *taskFixture, run taskTestRun, step string) func(pipeapi.StartAsk) (pipeapi.StartReply, error) {
		var session uuid.UUID
		return func(pipeapi.StartAsk) (pipeapi.StartReply, error) {
			if session == uuid.Nil {
				session = fx.buildSession(t, run, step, "running", nil)
				return sessionReply(pipeapi.OutcomeCreated, session), nil
			}
			return sessionReply(pipeapi.OutcomeExisting, session), nil
		}
	}

	t.Run("A start gets its session", func(t *testing.T) {
		fx, run, step, runner, w := setup(t)
		runner.onStart = create(t, fx, run, step)
		if n := doJobs(w.next); n != 1 {
			t.Fatalf("asks = %d, want 1", n)
		}
		if !slices.Equal(runner.limits, []time.Duration{25 * time.Second}) {
			t.Errorf("limits = %v, want 25 s", runner.limits)
		}
		row := fx.oneRow(t, run)
		if row.Admission != "accepted" || row.SessionID == "" || row.State != "running" ||
			row.TaskNamespace != "ns-acme" || row.TaskUID != "task-uid" || row.CancelRequestedAt != nil {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("A skipped start keeps its reason", func(t *testing.T) {
		fx, run, step, runner, w := setup(t)
		runner.onStart = func(pipeapi.StartAsk) (pipeapi.StartReply, error) {
			return sessionReply(pipeapi.OutcomeSkipped, fx.buildSession(t, run, step, "skipped", nil)), nil
		}
		doJobs(w.next)
		row := fx.oneRow(t, run)
		if row.Admission != "accepted" || row.State != "skipped" || row.SkipReason != "concurrency" || row.EndedAt == nil {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("A refusal is stored", func(t *testing.T) {
		fx, run, step, runner, w := setup(t)
		runner.onStart = refused(pipeapi.ReasonFollowUpNotAllowed)
		doJobs(w.next)
		answer := fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStatus, run, step), taskAdmissionRefused)
		if answer.AdmissionReason != ReasonFollowUpNotAllowed {
			t.Fatalf("reason = %q", answer.AdmissionReason)
		}
	})
	t.Run("An unusable answer changes nothing", func(t *testing.T) {
		fx, run, _, runner, w := setup(t)
		for _, reply := range []pipeapi.StartReply{
			{Outcome: "later"}, {}, {Outcome: pipeapi.OutcomeRefused, Reason: "NEW_REASON"},
			{Outcome: pipeapi.OutcomeCreated, SessionID: "x"}, sessionReply(pipeapi.OutcomeCreated, uuid.New()),
			// A session of another key is not the session of this row.
			sessionReply(pipeapi.OutcomeExisting, fx.buildSession(t, run, uuid.NewString(), "running", nil)),
		} {
			runner.onStart = func(pipeapi.StartAsk) (pipeapi.StartReply, error) { return reply, nil }
			fx.endLeases(t)
			if n := doJobs(w.next); n != 1 {
				t.Fatalf("asks = %d, want 1", n)
			}
			if row := fx.oneRow(t, run); row.Admission != "pending" || row.SessionID != "" {
				t.Fatalf("%+v changed the row to %+v", reply, row)
			}
		}
	})
	t.Run("A lost answer", func(t *testing.T) {
		fx, run, step, runner, w := setup(t)
		first := fx.buildSession(t, run, step, "running", nil)
		doJobs(w.next)
		if row := fx.oneRow(t, run); row.Admission != "pending" {
			t.Fatalf("admission = %s after a lost answer", row.Admission)
		}
		if n := doJobs(w.next); n != 0 {
			t.Fatalf("%d more asks during the lease", n)
		}
		runner.onStart = func(pipeapi.StartAsk) (pipeapi.StartReply, error) {
			return sessionReply(pipeapi.OutcomeExisting, first), nil
		}
		fx.endLeases(t)
		doJobs(w.next)
		if row := fx.oneRow(t, run); row.Admission != "accepted" || row.SessionID != first.String() {
			t.Fatalf("row = %+v, want the first session", row)
		}
	})
	t.Run("An old refusal loses", func(t *testing.T) {
		fx, run, _, _, w := setup(t)
		old, err := w.lease(ctx)
		if err != nil || old == nil {
			t.Fatalf("lease: %v, %v", old, err)
		}
		fx.endLeases(t)
		newer, err := w.lease(ctx)
		if err != nil || newer == nil {
			t.Fatalf("second lease: %v, %v", newer, err)
		}
		reply := pipeapi.StartReply{Outcome: pipeapi.OutcomeRefused, Reason: pipeapi.ReasonExpired}
		if changed, err := w.apply(ctx, *old, reply); err != nil || changed {
			t.Fatalf("the old refusal: changed %v, %v", changed, err)
		}
		if row := fx.oneRow(t, run); row.Admission != "pending" {
			t.Fatalf("admission = %s", row.Admission)
		}
		if changed, err := w.apply(ctx, *newer, reply); err != nil || !changed {
			t.Fatalf("the refusal of the newest ask: changed %v, %v", changed, err)
		}
	})
	t.Run("A refusal arrives after the link", func(t *testing.T) {
		fx, run, step, runner, w := setup(t)
		var session uuid.UUID
		runner.onStart = func(ask pipeapi.StartAsk) (pipeapi.StartReply, error) {
			session = fx.buildSession(t, run, step, "running", nil)
			fx.linkSession(t, run, step, session)
			return refused(pipeapi.ReasonTaskNotAvailable)(ask)
		}
		doJobs(w.next)
		if row := fx.oneRow(t, run); row.Admission != "accepted" || row.SessionID != session.String() {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("The agent runner starts late", func(t *testing.T) {
		fx, run, step, runner, w := setup(t)
		doJobs(w.next)
		// The reservation is now 60 seconds old.
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET created_at = created_at - interval '60 seconds',
			ask_deadline = ask_deadline - interval '60 seconds', ask_leased_until = now() - interval '20 seconds'`)
		runner.onStart = create(t, fx, run, step)
		doJobs(w.next)
		if row := fx.oneRow(t, run); row.Admission != "accepted" {
			t.Fatalf("admission = %s", row.Admission)
		}
	})
	t.Run("A recorder that starts after the deadline", func(t *testing.T) {
		fx, run, step, runner, w := setup(t)
		runner.onStart = create(t, fx, run, step)
		fx.passDeadline(t)
		if n := doJobs(w.next); n != 0 {
			t.Fatalf("%d asks after the deadline", n)
		}
		fx.round(t, nil)
		if row := fx.oneRow(t, run); row.Admission != "start_lost" {
			t.Fatalf("admission = %s", row.Admission)
		}
	})
	t.Run("Two replicas and one row", func(t *testing.T) {
		fx, _, _, runner, first := setup(t)
		workers := []*TaskStartWorker{first, fx.startWorker(runner)}
		for lease := 1; lease <= 5; lease++ {
			var wg sync.WaitGroup
			for _, w := range workers {
				wg.Go(func() { doJobs(w.next) })
			}
			wg.Wait()
			if len(runner.starts) != lease {
				t.Fatalf("%d asks after %d leases", len(runner.starts), lease)
			}
			fx.endLeases(t)
		}
	})
	t.Run("Two asks of one reservation are equal", func(t *testing.T) {
		fx, _, _, runner, w := setup(t)
		doJobs(w.next)
		fx.endLeases(t)
		// The build moves, and its record of the revision is no longer the same.
		fx.exec(t, `UPDATE varroa.tenant_placements SET generation = generation + 1, cell = 'cell-b'`)
		fx.exec(t, `UPDATE varroa.runs SET source_branch = 'other', trusted_commit = 'bbb222'`)
		doJobs(w.next)
		if len(runner.starts) != 2 || !reflect.DeepEqual(runner.starts[0], runner.starts[1]) {
			t.Fatalf("asks = %+v", runner.starts)
		}
	})
	t.Run("A reservation with no answer fails the step", func(t *testing.T) {
		fx, run, step, _, w := setup(t)
		doJobs(w.next)
		fx.passDeadline(t)
		fx.round(t, nil)
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStatus, run, step), taskAdmissionStartLost)
	})
	t.Run("Each replica is older than the ask", func(t *testing.T) {
		fx, run, _, runner, w := setup(t)
		for range 3 {
			doJobs(w.next)
			fx.endLeases(t)
		}
		fx.passDeadline(t)
		if n := doJobs(w.next); n != 0 || len(runner.starts) != 3 {
			t.Fatalf("asks = %d, and %d after the deadline", len(runner.starts), n)
		}
		fx.round(t, nil)
		if row := fx.oneRow(t, run); row.Admission != "start_lost" || row.SessionID != "" {
			t.Fatalf("row = %+v", row)
		}
	})
	t.Run("A new row comes before a row with no answer", func(t *testing.T) {
		fx, run, _, runner, w := setup(t)
		doJobs(w.next)
		fx.endLeases(t)
		second := fx.reserve(t, run)
		w.next(ctx)(ctx)
		if got := runner.starts[len(runner.starts)-1].Caller.StepID; got != second {
			t.Fatalf("the worker asked for %s, want the new row %s", got, second)
		}
	})
}

// TestSlowStart holds one ask with no answer. Each other reservation must still
// get its session, also when there are more of them than slots.
func TestSlowStart(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	run := fx.newRun(t)
	const quick = 3 * taskWorkerSlots
	slow := fx.reserve(t, run)
	for range quick {
		fx.reserve(t, run)
	}
	fx.exec(t, `UPDATE varroa.run_agent_tasks SET ask_deadline = ask_deadline - interval '1 second' WHERE step_id = $1`, slow)
	release, held := make(chan struct{}), make(chan struct{})
	runner := &taskRunner{onStart: func(ask pipeapi.StartAsk) (pipeapi.StartReply, error) {
		if ask.Caller.StepID == slow {
			close(held)
			<-release
			return pipeapi.StartReply{}, errNoTaskAnswer
		}
		return sessionReply(pipeapi.OutcomeCreated, fx.buildSession(t, run, ask.Caller.StepID, "running", nil)), nil
	}}
	w := fx.startWorker(runner)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	t.Cleanup(func() {
		stop()
		<-done
	})
	defer close(release)
	<-held
	bustest.Eventually(t, "a slow ask holds the other reservations", func() bool {
		var accepted int
		return fx.db.QueryRow(`SELECT count(*) FROM varroa.run_agent_tasks WHERE admission = 'accepted'`).Scan(&accepted) == nil &&
			accepted == quick
	})
	// The handler of a call sends no ask, so a slow agent runner holds no call.
	fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStatus, run, slow), taskAdmissionPending)
}

// TestWorkerSlots proves the bound of the requests in flight.
func TestWorkerSlots(t *testing.T) {
	t.Parallel()

	var (
		mu                 sync.Mutex
		left               = 3 * taskWorkerSlots
		running, top, done int
	)
	release := make(chan struct{})
	s := newTaskSlots()
	s.next = func(context.Context) taskJob {
		mu.Lock()
		defer mu.Unlock()
		if left == 0 {
			return nil
		}
		left--
		return func(context.Context) {
			mu.Lock()
			running++
			top = max(top, running)
			mu.Unlock()
			<-release
			mu.Lock()
			running--
			done++
			mu.Unlock()
		}
	}
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		s.run(ctx)
	}()
	count := func(v *int) int {
		mu.Lock()
		defer mu.Unlock()
		return *v
	}
	bustest.Eventually(t, "not each slot works", func() bool { return count(&running) == taskWorkerSlots })
	s.Nudge()
	close(release)
	bustest.Eventually(t, "a job is lost", func() bool { return count(&done) == 3*taskWorkerSlots })
	stop()
	<-ended
	if top != taskWorkerSlots {
		t.Fatalf("%d jobs at one time, want %d", top, taskWorkerSlots)
	}
}

// TestStartAskMapsEachField changes one stored value at a time. Only the field of
// the ask that belongs to it can then change.
func TestStartAskMapsEachField(t *testing.T) {
	t.Parallel()

	if pipeapi.ClassChangeRequest != buildClassChangeRequest || pipeapi.ClassNotChangeRequest != buildClassNotChangeRequest ||
		pipeapi.WaitWaited != taskStartModeWaited || pipeapi.WaitStarted != taskStartModeStarted ||
		pipeapi.ReasonTaskNotAvailable != ReasonTaskNotAvailable || pipeapi.ReasonExpired != ReasonExpired ||
		pipeapi.ReasonFollowUpNotAllowed != ReasonFollowUpNotAllowed {
		t.Error("a stored value and its value in an ask differ")
	}

	fx := newTaskFixture(t)
	run := fx.newRun(t)
	step := fx.reserve(t, run)
	w := fx.startWorker(&taskRunner{})
	deadline := time.Date(2099, 1, 2, 3, 4, 5, 6000, time.UTC)
	fx.exec(t, `UPDATE varroa.run_agent_tasks SET ask_deadline = $1`, deadline)
	lease := func(t *testing.T) pipeapi.StartAsk {
		t.Helper()
		a, err := w.lease(context.Background())
		if err != nil || a == nil {
			t.Fatalf("lease: %v, %v", a, err)
		}
		fx.endLeases(t)
		return a.startAsk()
	}

	want := pipeapi.StartAsk{
		Trigger: "pipeline", Cause: "pipeline", Tenant: testTenant, TenantUID: "uid-1", Task: "review",
		Inputs: map[string]any{"path": "docs", "level": "high"},
		Caller: pipeapi.Caller{Cluster: testCluster, Tenant: testTenant, JobPath: testJobPath,
			RunID: run.id.String(), StepID: step, Attempt: 1, Wait: "waited"},
		BuildClass: "not_change_request", SourceBranch: "main",
		Trusted:  &pipeapi.Revision{Repository: "https://git.example.com/acme/app", Ref: "refs/heads/main", Commit: "aaa111"},
		Deadline: deadline,
	}
	got := lease(t)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ask = %+v\nwant  %+v", got, want)
	}
	// A new field of the ask must get a value and a case here.
	for _, v := range []reflect.Value{reflect.ValueOf(got), reflect.ValueOf(got.Caller), reflect.ValueOf(*got.Trusted)} {
		for i := range v.NumField() {
			if v.Field(i).IsZero() {
				t.Errorf("the ask has no value for %s.%s", v.Type(), v.Type().Field(i).Name)
			}
		}
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if decoded, err := pipeapi.DecodeStartAsk(data); err != nil || !reflect.DeepEqual(decoded, want) {
		t.Fatalf("the agent runner reads %+v, %v", decoded, err)
	}

	evidence := func(path, value string) string {
		return `evidence = jsonb_set(evidence, '` + path + `', '` + value + `')`
	}
	for _, tc := range []struct {
		field, set, back string
		change           func(*pipeapi.StartAsk)
	}{
		{"Tenant", `task_tenant = 'beta'`, `task_tenant = 'acme'`, func(a *pipeapi.StartAsk) { a.Tenant = "beta" }},
		{"TenantUID", `task_tenant_uid = 'uid-9'`, `task_tenant_uid = 'uid-1'`, func(a *pipeapi.StartAsk) { a.TenantUID = "uid-9" }},
		{"Task", `task_name = 'fix'`, `task_name = 'review'`, func(a *pipeapi.StartAsk) { a.Task = "fix" }},
		{"Inputs", `request = jsonb_set(request, '{inputs}', '{"a":"b"}')`,
			`request = jsonb_set(request, '{inputs}', '{"path":"docs","level":"high"}')`,
			func(a *pipeapi.StartAsk) { a.Inputs = map[string]any{"a": "b"} }},
		{"no Inputs", `request = jsonb_set(request, '{inputs}', '{}')`,
			`request = jsonb_set(request, '{inputs}', '{"path":"docs","level":"high"}')`,
			func(a *pipeapi.StartAsk) { a.Inputs = nil }},
		{"Caller.Tenant", `tenant = 'gamma'`, `tenant = 'acme'`, func(a *pipeapi.StartAsk) { a.Caller.Tenant = "gamma" }},
		{"Caller.JobPath", `job_path = 'acme/other'`, `job_path = 'acme/app'`, func(a *pipeapi.StartAsk) { a.Caller.JobPath = "acme/other" }},
		{"Caller.StepID", `step_id = 'other'`, `step_id = '` + step + `'`, func(a *pipeapi.StartAsk) { a.Caller.StepID = "other" }},
		{"Caller.Attempt", `attempt = 7`, `attempt = 1`, func(a *pipeapi.StartAsk) { a.Caller.Attempt = 7 }},
		{"Caller.Wait", `request = jsonb_set(request, '{wait}', 'false')`, `request = jsonb_set(request, '{wait}', 'true')`,
			func(a *pipeapi.StartAsk) { a.Caller.Wait = "started" }},
		{"BuildClass", evidence("{class}", `"change_request"`), evidence("{class}", `"not_change_request"`),
			func(a *pipeapi.StartAsk) { a.BuildClass = "change_request" }},
		{"SourceBranch", evidence("{branch}", `"dev"`), evidence("{branch}", `"main"`), func(a *pipeapi.StartAsk) { a.SourceBranch = "dev" }},
		{"Trusted.Repository", evidence("{trusted_revision,repository}", `"r"`),
			evidence("{trusted_revision,repository}", `"https://git.example.com/acme/app"`), func(a *pipeapi.StartAsk) { a.Trusted.Repository = "r" }},
		{"Trusted.Ref", evidence("{trusted_revision,ref}", `"refs/heads/x"`),
			evidence("{trusted_revision,ref}", `"refs/heads/main"`), func(a *pipeapi.StartAsk) { a.Trusted.Ref = "refs/heads/x" }},
		{"Trusted.Commit", evidence("{trusted_revision,commit}", `"ccc"`),
			evidence("{trusted_revision,commit}", `"aaa111"`), func(a *pipeapi.StartAsk) { a.Trusted.Commit = "ccc" }},
		{"Deadline", `ask_deadline = '2098-01-01T00:00:00Z'`, `ask_deadline = '2099-01-02T03:04:05.000006Z'`,
			func(a *pipeapi.StartAsk) { a.Deadline = time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }},
		{"no Trusted", `evidence = evidence - 'trusted_revision'`, `evidence = evidence`, func(a *pipeapi.StartAsk) { a.Trusted = nil }},
	} {
		t.Run(tc.field, func(t *testing.T) {
			fx.exec(t, `UPDATE varroa.run_agent_tasks SET `+tc.set)
			expected := want
			trusted := *want.Trusted
			expected.Trusted = &trusted
			tc.change(&expected)
			if got := lease(t); !reflect.DeepEqual(got, expected) {
				t.Errorf("ask = %+v\nwant  %+v", got, expected)
			}
			fx.exec(t, `UPDATE varroa.run_agent_tasks SET `+tc.back)
		})
	}
}

// TestAskUsesNoStream sends the ask over a real bus with JetStream.
func TestAskUsesNoStream(t *testing.T) {
	t.Parallel()

	t.Run("A pipeline start uses no stream", func(t *testing.T) {
		fx := newTaskFixture(t)
		srv := startIngestTestServer(t)
		nc, err := nats.Connect(srv.ClientURL())
		if err != nil {
			t.Fatal(err)
		}
		defer nc.Close()
		js, err := nc.JetStream()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := js.AddStream(startreq.StreamConfig(1)); err != nil {
			t.Fatalf("add the stream: %v", err)
		}
		run := fx.newRun(t)
		step := fx.reserve(t, run)

		subjects := make(chan string, 8)
		if _, err := nc.Subscribe("agenttasks.>", func(msg *nats.Msg) {
			subjects <- msg.Subject
			if msg.Subject != "agenttasks.pipeline.start" {
				return
			}
			ask, err := pipeapi.DecodeStartAsk(msg.Data)
			if err != nil {
				t.Errorf("decode the ask: %v", err)
				return
			}
			session := fx.seedSession(t, taskSession{state: "running", context: map[string]any{
				"trigger": map[string]any{"type": ask.Trigger, "key": pipeapi.Key(ask.Caller.RunID, ask.Caller.StepID, ask.Caller.Attempt)},
				"caller":  ask.Caller,
			}})
			out, _ := json.Marshal(sessionReply(pipeapi.OutcomeCreated, session))
			_ = msg.Respond(out)
		}); err != nil {
			t.Fatal(err)
		}
		if err := nc.Flush(); err != nil {
			t.Fatal(err)
		}

		conn, err := bus.Connect(srv.ClientURL())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		deps := fx.workerDeps()
		deps.Conn = conn
		w := NewTaskStartWorker(deps)
		if n := doJobs(w.next); n != 1 {
			t.Fatalf("asks = %d, want 1", n)
		}
		row := fx.oneRow(t, run)
		if row.Admission != "accepted" {
			t.Fatalf("row = %+v", row)
		}
		var key string
		if err := fx.db.QueryRow(`SELECT context->'trigger'->>'key' FROM varroa.agent_sessions WHERE id = $1`, row.SessionID).Scan(&key); err != nil {
			t.Fatal(err)
		}
		if want := "pipeline:" + run.id.String() + ":" + step + ":a1"; key != want {
			t.Errorf("key = %q, want %q", key, want)
		}
		if err := nc.Flush(); err != nil {
			t.Fatal(err)
		}
		var seen []string
		for len(subjects) > 0 {
			seen = append(seen, <-subjects)
		}
		if !slices.Equal(seen, []string{bus.AgentTasksPipelineStartSubject}) {
			t.Errorf("subjects = %v", seen)
		}
		info, err := js.StreamInfo(startreq.StreamName)
		if err != nil || info.State.LastSeq != 0 {
			t.Errorf("the stream holds %+v, %v", info, err)
		}
	})
}
