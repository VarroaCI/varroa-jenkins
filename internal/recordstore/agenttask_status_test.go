package recordstore

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/token"
	"github.com/varroaci/varroa-jenkins/internal/secrets/secretstest"
)

func TestTaskStatusAdmissionFirst(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	exit := 0

	t.Run("A late session does not turn a failure into a success", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		fx.link(t, run, step, taskSession{state: "completed", exitCode: &exit, result: `{"ok":true}`})
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET admission = 'start_lost', admission_reason = 'NO_ANSWER' WHERE run_id = $1`, run.id)
		want := TaskAnswer{Admission: taskAdmissionStartLost, AdmissionReason: "NO_ANSWER", Task: "review", Tenant: testTenant}
		for _, kind := range taskKinds {
			if got := fx.wantAdmission(t, taskRequestOf(kind, run, step), taskAdmissionStartLost); !sameJSON(t, got, want) {
				t.Fatalf("%s answers %+v, want %+v", kind, got, want)
			}
		}
	})
	t.Run("A forged handle reads nothing", func(t *testing.T) {
		victim, run := fx.newRun(t), fx.newRun(t)
		step := fx.reserve(t, victim)
		fx.link(t, victim, step, taskSession{state: "completed", exitCode: &exit, result: `{"ok":true}`})
		fx.wantRefusal(t, taskRequestOf(CrossTenantKindTaskStatus, run, step), ReasonNotFound)
	})
	t.Run("Only an accepted row gives a state", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		status := taskRequestOf(CrossTenantKindTaskStatus, run, step)
		if got := fx.wantAdmission(t, status, taskAdmissionPending); got.State != "" || got.TaskRun != "" || got.URL != "" {
			t.Fatalf("a pending row answers %+v", got)
		}
		session := fx.link(t, run, step, taskSession{state: "running", context: map[string]any{
			"report": map[string]any{"pull_request_url": "https://git.example.com/acme/app/pulls/4"}}})
		got := fx.wantAdmission(t, status, taskAdmissionAccepted)
		wantURL := "https://varroa.example.test/pipelines/acme/tasks/review?namespace=ns-acme&run=" + session.String()
		if got.State != "running" || got.TaskRun != session.String() || got.URL != wantURL || got.StartedAt == nil || got.EndedAt != nil ||
			got.PullRequestURL != "https://git.example.com/acme/app/pulls/4" {
			t.Fatalf("a running task run answers %+v", got)
		}
	})
	t.Run("The end of a task run", func(t *testing.T) {
		run := fx.newRun(t)
		code := 3
		failed := fx.reserve(t, run)
		fx.link(t, run, failed, taskSession{state: "failed", exitCode: &code, errorCode: "exit_nonzero"})
		got := fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStatus, run, failed), taskAdmissionAccepted)
		if got.State != "failed" || got.ExitCode == nil || *got.ExitCode != 3 || got.ErrorCode != "exit_nonzero" || got.EndedAt == nil || got.Result != nil {
			t.Fatalf("a failed task run answers %+v", got)
		}
		skipped := fx.reserve(t, run)
		fx.link(t, run, skipped, taskSession{state: "skipped", skipReason: "concurrency"})
		got = fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStatus, run, skipped), taskAdmissionAccepted)
		if got.State != "skipped" || got.SkipReason != "concurrency" {
			t.Fatalf("a skipped task run answers %+v", got)
		}
	})
	t.Run("The copy of the row answers after the delete of the session", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		session := fx.link(t, run, step, taskSession{state: "failed"})
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET state = 'failed', exit_code = 2, error_code = 'deadline',
			pull_request_url = 'https://git.example.com/p/1', started_at = now(), ended_at = now(), result = '[1]' WHERE run_id = $1`, run.id)
		fx.exec(t, `DELETE FROM varroa.agent_sessions WHERE id = $1`, session)
		got := fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStatus, run, step), taskAdmissionAccepted)
		if got.State != "failed" || *got.ExitCode != 2 || got.ErrorCode != "deadline" || string(got.Result) != "[1]" ||
			got.PullRequestURL == "" || got.TaskRun != session.String() || got.EndedAt == nil {
			t.Fatalf("answer = %+v, want the copy of the row", got)
		}
	})
	t.Run("A poll reads one snapshot", func(t *testing.T) {
		run, step := fx.newRun(t), uuid.NewString()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		tx, err := fx.pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		// The poll reads its owner, and then it waits for this lock.
		if _, err := tx.Exec(ctx, `LOCK TABLE varroa.run_agent_tasks IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatalf("lock the table: %v", err)
		}
		var resp CrossTenantResponse
		done := make(chan struct{})
		go func() {
			defer close(done)
			resp = dispatchCrossTenant(ctx, CrossTenantDeps{Pool: fx.pool, AgentTaskDeps: fx.deps},
				taskRequestOf(CrossTenantKindTaskStatus, run, step))
		}()
		waitForLockWaiters(ctx, t, fx.db, 1, done)
		// The run moves, and its new owner reserves the step.
		if _, err := tx.Exec(ctx, `UPDATE varroa.run_intents SET cell = 'cell-b', cell_instance = 'pod-live' WHERE run_id = $1`, run.id); err != nil {
			t.Fatalf("move the run: %v", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO varroa.run_agent_tasks
				(run_id, run_created_at, step_id, attempt, cluster, tenant, job_path, admission, start_mode, waited)
			SELECT run_id, created_at, $2, 1, cluster, tenant, job_path, 'pending', 'waited', true
			  FROM varroa.run_intents WHERE run_id = $1`, run.id, step); err != nil {
			t.Fatalf("reserve the step: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit: %v", err)
		}
		<-done
		if resp.Error != "" || resp.ReasonCode != ReasonNotFound || resp.Task != nil {
			t.Fatalf("the earlier owner reads %+v, want NOT_FOUND and no task", resp)
		}
		fx.wantRefusal(t, taskRequestOf(CrossTenantKindTaskStatus, run, step), ReasonNotOwner)
	})
	t.Run("A plain poll waits for no writer", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		tx, err := fx.pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		for _, table := range []string{"run_intents", "runs", "run_agent_tasks"} {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM varroa.`+table+` WHERE run_id = $1 FOR UPDATE`, run.id); err != nil {
				t.Fatalf("lock %s: %v", table, err)
			}
		}
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStatus, run, step), taskAdmissionPending)
	})
}

// TestTaskEndStates compares the final states of an answer with the ones that
// the retention deletes.
func TestTaskEndStates(t *testing.T) {
	t.Parallel()

	var final []string
	for _, state := range []string{"running", "waiting_approval", "completed", "failed", "cancelled", "skipped", "expired", ""} {
		if (taskEnd{state: state}).ended() {
			final = append(final, "'"+state+"'")
		}
	}
	if got := strings.Join(final, ","); got != agentFinalStates {
		t.Fatalf("final states = %s, want %s", got, agentFinalStates)
	}
}

func TestTaskResultBounds(t *testing.T) {
	t.Parallel()

	fx := newTaskFixture(t)
	answer := func(t *testing.T, s taskSession) (TaskAnswer, uuid.UUID, CrossTenantRequest) {
		t.Helper()
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		id := fx.link(t, run, step, s)
		req := taskRequestOf(CrossTenantKindTaskStatus, run, step)
		return fx.wantAdmission(t, req, taskAdmissionAccepted), id, req
	}
	nested := func(levels int) string {
		return strings.Repeat("[", levels) + "1" + strings.Repeat("]", levels)
	}

	t.Run("A running task gives no result", func(t *testing.T) {
		for _, state := range []string{"running", "waiting_approval"} {
			if got, _, _ := answer(t, taskSession{state: state, result: `{"ok":true}`}); got.Result != nil || got.ResultOmitted != "" {
				t.Fatalf("%s answers %+v", state, got)
			}
		}
	})
	t.Run("A result that is too large does not fail the step", func(t *testing.T) {
		// Each character of the file has six bytes in the answer.
		got, _, _ := answer(t, taskSession{state: "completed", result: `"` + strings.Repeat("<", 50<<10) + `"`})
		if got.Result != nil || got.ResultOmitted != taskResultTooLarge || got.State != "completed" {
			t.Fatalf("result of %d bytes, omitted %q", len(got.Result), got.ResultOmitted)
		}
		got, _, _ = answer(t, taskSession{state: "completed", result: `"` + strings.Repeat("<", 40<<10) + `"`})
		if got.Result == nil || got.ResultOmitted != "" {
			t.Fatalf("a result of 240 KiB: omitted %q", got.ResultOmitted)
		}
	})
	t.Run("A result that is too deep does not fail the step", func(t *testing.T) {
		if got, _, _ := answer(t, taskSession{state: "completed", result: nested(65)}); got.Result != nil || got.ResultOmitted != taskResultTooDeep {
			t.Fatalf("65 levels answer %+v", got)
		}
		if got, _, _ := answer(t, taskSession{state: "completed", result: nested(64)}); string(got.Result) != nested(64) || got.ResultOmitted != "" {
			t.Fatalf("64 levels answer %+v", got)
		}
	})
	t.Run("A null result is not an omitted result", func(t *testing.T) {
		got, session, req := answer(t, taskSession{state: "completed", result: `null`})
		check := func(got TaskAnswer) {
			t.Helper()
			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("encode the answer: %v", err)
			}
			if !strings.Contains(string(raw), `"result":null`) || got.ResultOmitted != "" {
				t.Fatalf("answer = %s, want the result null", raw)
			}
			// A relay decodes the answer and encodes it again.
			var relayed TaskAnswer
			if err := json.Unmarshal(raw, &relayed); err != nil || !sameJSON(t, relayed, got) {
				t.Fatalf("the relayed answer is %+v, error %v", relayed, err)
			}
		}
		check(got)
		fx.exec(t, `UPDATE varroa.run_agent_tasks SET state = 'completed', ended_at = now(), result = 'null' WHERE session_id = $1`, session)
		fx.exec(t, `DELETE FROM varroa.agent_sessions WHERE id = $1`, session)
		check(fx.wantAdmission(t, req, taskAdmissionAccepted))
	})
	t.Run("A bundle is no result", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		id := fx.link(t, run, step, taskSession{state: "completed"})
		fx.event(t, id, "result", `{"bundle":{"bytes":7}}`)
		req := taskRequestOf(CrossTenantKindTaskStatus, run, step)
		if got := fx.wantAdmission(t, req, taskAdmissionAccepted); got.Result != nil || got.ResultOmitted != "" {
			t.Fatalf("answer = %+v, want no result", got)
		}
		fx.event(t, id, "result", `{"result":"text"}`)
		if got := fx.wantAdmission(t, req, taskAdmissionAccepted); string(got.Result) != `"text"` {
			t.Fatalf("result = %s", got.Result)
		}
	})
}

// taskAnswerKeys is each JSON key that an answer to a build can hold.
var taskAnswerKeys = []string{
	"admission", "admission_reason", "ended_at", "error_code", "exit_code", "pull_request_url", "result",
	"result_omitted", "skip_reason", "started_at", "state", "task", "task_run", "tenant", "url",
}

func TestTaskAnswerFields(t *testing.T) {
	t.Parallel()

	t.Run("the keys of the type", func(t *testing.T) {
		typ := reflect.TypeFor[TaskAnswer]()
		keys := make([]string, 0, typ.NumField())
		for i := range typ.NumField() {
			keys = append(keys, strings.TrimSuffix(typ.Field(i).Tag.Get("json"), ",omitempty"))
		}
		slices.Sort(keys)
		if !slices.Equal(keys, taskAnswerKeys) {
			t.Fatalf("keys = %v, want %v", keys, taskAnswerKeys)
		}
	})

	fx := newTaskFixture(t)
	t.Run("The answer holds no other data of the task run", func(t *testing.T) {
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		exit := 0
		const secret = "transcript-marker"
		id := fx.link(t, run, step, taskSession{state: "completed", exitCode: &exit, result: `{"ok":true}`,
			context: map[string]any{"goal": secret, "report": map[string]any{"usage": secret, "bundle_stored": true}}})
		for kind, payload := range map[string]string{
			"user": `{"text":"` + secret + `"}`, "output": `{"stream":"stdout","text":"` + secret + `"}`,
			"assistant": `{"text":"` + secret + `"}`, "result": `{"bundle":{"key":"` + secret + `"}}`,
		} {
			fx.event(t, id, kind, payload)
		}
		resp := fx.call(t, taskRequestOf(CrossTenantKindTaskStatus, run, step))
		raw, err := json.Marshal(resp)
		if err != nil {
			t.Fatalf("encode the answer: %v", err)
		}
		if strings.Contains(string(raw), secret) {
			t.Fatalf("the answer holds data of the task run: %s", raw)
		}
		var outer map[string]json.RawMessage
		var inner map[string]json.RawMessage
		if err := json.Unmarshal(raw, &outer); err != nil {
			t.Fatalf("decode the answer: %v", err)
		}
		if err := json.Unmarshal(outer["task"], &inner); err != nil {
			t.Fatalf("decode the task: %v", err)
		}
		if len(outer) != 2 || len(outer["kind"]) == 0 {
			t.Fatalf("the answer holds the keys of %s, want kind and task", raw)
		}
		for key := range inner {
			if !slices.Contains(taskAnswerKeys, key) {
				t.Errorf("the answer holds the key %q", key)
			}
		}
	})
}

// TestTaskAnswerHoldsNoCredential reads the serialized answers of the three kinds.
// The session holds an environment value and the references to a credential, and
// no answer holds one of them. The provider and the token issuer hold the values
// that the egress gateway gets. No code of the recorder asks the two, and the test
// delivers nothing to a task. So their markers prove only that the ledger gives no
// such value to an answer.
func TestTaskAnswerHoldsNoCredential(t *testing.T) {
	t.Parallel()

	const providerMarker, keyMarker, envMarker = "provider-marker-1", "issuer-marker-2", "env-marker-3"
	const secretPath, secretName, declaration = "kv/data/acme/forge", "forge-token-secret", "forge-declaration"
	engine := secretstest.NewMemory(time.Now)
	engine.Write(secretPath, map[string]any{"token": providerMarker})

	fx := newTaskFixture(t)
	run := fx.newRun(t)
	step := fx.reserve(t, run)
	exit := 0
	session := fx.link(t, run, step, taskSession{state: "running", exitCode: &exit, result: `{"ok":true}`,
		context: map[string]any{
			"task": map[string]any{"namespace": "ns-acme", "name": "review"},
			"env":  []any{map[string]any{"name": "SETTING", "value": envMarker}},
			"reach": []any{map[string]any{"host": "git.example.com", "credential": map[string]any{
				"secretRef": map[string]any{"name": secretName, "key": "token"}, "credentialsId": declaration}}},
		}})
	minted, _, err := token.Mint([]byte(strings.Repeat(keyMarker, 3)), "agent:ns-acme/acme/tasks/review", "uid-1", session, time.Now())
	if err != nil {
		t.Fatalf("mint the session token: %v", err)
	}

	check := func(t *testing.T) {
		t.Helper()
		for _, kind := range taskKinds {
			raw, err := json.Marshal(fx.call(t, taskRequestOf(kind, run, step)))
			if err != nil {
				t.Fatalf("encode the answer: %v", err)
			}
			for _, bad := range []string{providerMarker, keyMarker, envMarker, minted, secretPath, secretName, declaration} {
				if strings.Contains(string(raw), bad) {
					t.Errorf("the answer of %s holds a value of the task", kind)
				}
			}
			if !strings.Contains(string(raw), session.String()) {
				t.Errorf("the answer of %s does not name the task run", kind)
			}
		}
	}
	t.Run("a live task run", check)
	fx.endSession(t, session, "completed")
	t.Run("an ended task run", check)
	t.Run("a dashboard address with a credential", func(t *testing.T) {
		for _, address := range []string{"https://user:" + providerMarker + "@varroa.example.test", "https://varroa.example.test?token=" + providerMarker, "https://varroa.example.test/" + providerMarker} {
			fx.deps.DashboardURL = address
			check(t)
			if got := fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStatus, run, step), taskAdmissionAccepted); got.URL != "" {
				t.Errorf("the answer holds the link %s", got.URL)
			}
		}
	})
}

func TestTaskDashboard(t *testing.T) {
	t.Parallel()

	const marker = "dashboard-marker"
	for address, want := range map[string]string{
		"https://varroa.example.test":                   "https://varroa.example.test",
		"http://localhost:8080/":                        "http://localhost:8080",
		"https://varroa.example.test/base/":             "",
		"https://varroa.example.test/t/" + marker + "/": "",
		"https://varroa.example.test//":                 "",
		"https://varroa.example.test/%2F":               "",
		"":                                              "",
		"varroa.example.test/" + marker:                 "",
		"javascript://varroa.example.test/" + marker:    "",
		"https:///" + marker:                            "",
		"https://" + marker + "@varroa.example.test":    "",
		"https://u:" + marker + "@varroa.example.test":  "",
		"https://varroa.example.test/?t=" + marker:      "",
		"https://varroa.example.test/#" + marker:        "",
		"https://varroa.example.test/%zz" + marker:      "",
	} {
		got, ok := taskDashboard(address)
		if got != want || ok != (want != "") {
			t.Errorf("taskDashboard(%q) = %q, %v, want %q", address, got, ok, want)
		}
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		logTaskDashboard(logger, AgentTaskDeps{DashboardURL: address})
		if logs.Len() != 0 {
			t.Errorf("the feature is off, and the log holds %q", logs.String())
		}
		logTaskDashboard(logger, AgentTaskDeps{AgentTasks: true, DashboardURL: address})
		lines := 0
		if want == "" && address != "" {
			lines = 1
		}
		if strings.Count(logs.String(), "level=ERROR") != lines || strings.Contains(logs.String(), marker) {
			t.Errorf("address %q gives the log %q, want %d lines with no address", address, logs.String(), lines)
		}
	}
}
