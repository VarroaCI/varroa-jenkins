package recordstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	taskTestCell       = "cell-a"
	taskTestGeneration = int64(8)
)

// taskFixture is one database with the placement of the test tenant, and the
// handlers of the three task kinds on it.
type taskFixture struct {
	pool *pgxpool.Pool
	db   *sql.DB
	g    *Ingester
	deps AgentTaskDeps
	sent *captureSend
	// reservations counts the calls of OnReservation.
	reservations int
}

// taskTestRun is one run whose build calls the step.
type taskTestRun struct {
	id  uuid.UUID
	key string
}

// newTaskFixture places the test tenant on taskTestCell with the instance
// runningOwnerInstance and the generation of the runs of the fixture.
func newTaskFixture(t *testing.T) *taskFixture {
	t.Helper()
	fx := newUnplacedTaskFixture(t)
	seedTenantPlacement(t, fx.db, testTenant, testNamespace, taskTestCell, cellRunGeneration,
		runningOwnerInstance, runningOwnerInstance, nil)
	return fx
}

func newUnplacedTaskFixture(t *testing.T) *taskFixture {
	t.Helper()
	pool, db := setupLedgerPool(t)
	fx := &taskFixture{pool: pool, db: db, g: NewIngester(pool, nil, nil)}
	var notifier *RunNotifier
	notifier, fx.sent, _ = newCaptureNotifier(t)
	// Each notification is then sent at once, so a test can count them.
	notifier.interval = 0
	fx.deps = AgentTaskDeps{
		AgentTasks: true, Cluster: testCluster, DashboardURL: "https://varroa.example.test/",
		Runs: notifier, OnReservation: func() { fx.reservations++ },
	}
	return fx
}

// markStarted writes the start mark of a run.
func (fx *taskFixture) markStarted(t *testing.T, runID uuid.UUID) {
	t.Helper()
	fx.exec(t, `UPDATE varroa.run_intents SET start_marked_at = now() WHERE run_id = $1`, runID)
}

func (fx *taskFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	res, err := fx.db.Exec(query, args...)
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		t.Fatalf("the statement changed no row: %s", query)
	}
}

// push stores the flow program and the build record of one push.
func (fx *taskFixture) push(t *testing.T, run taskTestRun, instance string, epoch, generation int64) {
	t.Helper()
	program := meshPush(epoch, generation)
	record := meshPush(epoch, generation)
	record.RelPath = meshBuildRecordPath
	applyMeshPush(t, fx.g, run.id, run.key, instance, program)
	applyMeshPush(t, fx.g, run.id, run.key, instance, record)
}

// newRunOf gives a RUNNING run with a start mark, the provenance record payload,
// and the stored state of the generation taskTestGeneration.
func (fx *taskFixture) newRunOf(t *testing.T, payload RunProvenancePayload) taskTestRun {
	t.Helper()
	id, key := seedOwnedRun(t, fx.pool, runningOwnerInstance, cellRunGeneration)
	run := taskTestRun{id, key}
	fx.markStarted(t, id)
	mustApply(t, fx.g, provenanceEnvelope(t, id, key, runningOwnerInstance, payload))
	fx.push(t, run, runningOwnerInstance, meshPusherEpoch, taskTestGeneration)
	return run
}

func (fx *taskFixture) newRun(t *testing.T) taskTestRun {
	t.Helper()
	return fx.newRunOf(t, trustedPayload())
}

// taskRequestOf builds the request of a kind that the owner of run sends.
func taskRequestOf(kind string, run taskTestRun, stepID string) CrossTenantRequest {
	req := CrossTenantRequest{
		Kind: kind, Cluster: testCluster, Namespace: testNamespace, Cell: taskTestCell,
		CallerTenant: testTenant, PlacementGeneration: cellRunGeneration,
		CallerInstance: runningOwnerInstance, CallerJobPath: testJobPath, CallerRunID: run.id.String(),
		StepID: stepID, Attempt: 1,
	}
	if kind == CrossTenantKindTaskStart {
		req.StateEpoch, req.StateGeneration = meshPusherEpoch, taskTestGeneration
		req.Task, req.Inputs = "review", json.RawMessage(`{"path":"docs","level":"high"}`)
		req.Wait = new(bool)
		*req.Wait = true
		req.StageID = "12"
	}
	return req
}

var taskKinds = []string{CrossTenantKindTaskStart, CrossTenantKindTaskStatus, CrossTenantKindTaskCancel}

// call sends one request through the dispatch of the responder.
func (fx *taskFixture) call(t *testing.T, req CrossTenantRequest) CrossTenantResponse {
	t.Helper()
	resp := dispatchCrossTenant(context.Background(), CrossTenantDeps{Pool: fx.pool, AgentTaskDeps: fx.deps}, req)
	if resp.Error != "" || resp.Code != "" {
		t.Fatalf("%s answers the fault %s: %s", req.Kind, resp.Code, resp.Error)
	}
	if resp.Kind != req.Kind {
		t.Fatalf("answer kind = %q, want %q", resp.Kind, req.Kind)
	}
	return resp
}

func (fx *taskFixture) wantRefusal(t *testing.T, req CrossTenantRequest, reason string) CrossTenantResponse {
	t.Helper()
	resp := fx.call(t, req)
	if resp.ReasonCode != reason || resp.Message == "" || resp.Task != nil {
		t.Fatalf("%s answers reason %q, message %q, task %+v; want the reason %s and no task",
			req.Kind, resp.ReasonCode, resp.Message, resp.Task, reason)
	}
	return resp
}

// wantAdmission sends req and answers the task of an answer with admission.
func (fx *taskFixture) wantAdmission(t *testing.T, req CrossTenantRequest, admission string) TaskAnswer {
	t.Helper()
	resp := fx.call(t, req)
	if resp.ReasonCode != "" || resp.Task == nil || resp.Task.Admission != admission {
		t.Fatalf("%s answers reason %q (%s), task %+v; want the admission %s",
			req.Kind, resp.ReasonCode, resp.Message, resp.Task, admission)
	}
	return *resp.Task
}

// reserve starts one task from a new step of run and answers the step.
func (fx *taskFixture) reserve(t *testing.T, run taskTestRun) string {
	t.Helper()
	step := uuid.NewString()
	fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStart, run, step), taskAdmissionPending)
	return step
}

// rows answers each link row of run as JSON text, so a test can prove that no
// column changed.
func (fx *taskFixture) rows(t *testing.T, run taskTestRun) []string {
	t.Helper()
	found, err := fx.db.Query(`SELECT to_jsonb(t)::text FROM varroa.run_agent_tasks t WHERE run_id = $1 ORDER BY created_at, step_id`, run.id)
	if err != nil {
		t.Fatalf("read the link rows: %v", err)
	}
	defer func() { _ = found.Close() }()
	var out []string
	for found.Next() {
		var row string
		if err := found.Scan(&row); err != nil {
			t.Fatalf("scan a link row: %v", err)
		}
		out = append(out, row)
	}
	if err := found.Err(); err != nil {
		t.Fatalf("read the link rows: %v", err)
	}
	return out
}

func (fx *taskFixture) wantRows(t *testing.T, run taskTestRun, want int) []string {
	t.Helper()
	rows := fx.rows(t, run)
	if len(rows) != want {
		t.Fatalf("the run holds %d link rows, want %d", len(rows), want)
	}
	return rows
}

// wantSameRows fails unless the rows of run are before.
func (fx *taskFixture) wantSameRows(t *testing.T, run taskTestRun, before []string) {
	t.Helper()
	after := fx.wantRows(t, run, len(before))
	for i := range before {
		if after[i] != before[i] {
			t.Fatalf("a link row changed:\n%s\n%s", before[i], after[i])
		}
	}
}

// fillRows writes n rows of other steps to run.
func (fx *taskFixture) fillRows(t *testing.T, run taskTestRun, n int) {
	t.Helper()
	fx.exec(t, `
		INSERT INTO varroa.run_agent_tasks
			(run_id, run_created_at, step_id, attempt, cluster, tenant, job_path, admission, start_mode, waited)
		SELECT i.run_id, i.created_at, gen_random_uuid()::text, 1, i.cluster, i.tenant, i.job_path, 'accepted', 'waited', true
		  FROM varroa.run_intents i, generate_series(1, $2::int)
		 WHERE i.run_id = $1`, run.id, n)
}

// taskSession is the session of a task run in a test.
type taskSession struct {
	state      string
	skipReason string
	exitCode   *int
	context    map[string]any
	// result is the JSON text of the result event. An empty text is no event.
	result    string
	errorCode string
}

// link gives the row of step an accepted admission and a new session.
func (fx *taskFixture) link(t *testing.T, run taskTestRun, step string, s taskSession) uuid.UUID {
	t.Helper()
	id := fx.seedSession(t, s)
	fx.exec(t, `UPDATE varroa.run_agent_tasks
		   SET admission = 'accepted', session_id = $3, session_started_at = now(), task_namespace = 'ns-acme'
		 WHERE run_id = $1 AND step_id = $2`, run.id, step, id)
	return id
}

func (fx *taskFixture) seedSession(t *testing.T, s taskSession) uuid.UUID {
	t.Helper()
	id := uuid.Must(uuid.NewV7())
	if s.context == nil {
		s.context = map[string]any{}
	}
	raw, err := json.Marshal(s.context)
	if err != nil {
		t.Fatalf("encode the session context: %v", err)
	}
	var ended any
	if (taskEnd{state: s.state}).ended() {
		ended = time.Now()
	}
	fx.exec(t, `
		INSERT INTO varroa.agent_sessions
		  (id, kind, principal, tenant, cluster, trigger, provider, model, key_source, data_sharing,
		   context, state, skip_reason, exit_code, started_at, ended_at)
		VALUES ($1, 'agent_task', 'agent:ns-acme/acme/tasks/review', $2, $3, 'pipeline', '', '', 'chart', 'logs',
		        $4::jsonb, $5, NULLIF($6, ''), $7, now(), $8)`,
		id, testTenant, testCluster, string(raw), s.state, s.skipReason, s.exitCode, ended)
	if s.errorCode != "" {
		fx.event(t, id, "error", `{"code":"`+s.errorCode+`","message":"the text of the error"}`)
	}
	if s.result != "" {
		fx.event(t, id, "result", `{"result":`+s.result+`}`)
	}
	return id
}

func (fx *taskFixture) event(t *testing.T, session uuid.UUID, kind, payload string) {
	t.Helper()
	fx.exec(t, `
		INSERT INTO varroa.agent_session_events (session_id, seq, type, payload)
		SELECT $1, COALESCE(max(seq), 0) + 1, $2, $3::jsonb FROM varroa.agent_session_events WHERE session_id = $1`,
		session, kind, payload)
}

func (fx *taskFixture) endSession(t *testing.T, session uuid.UUID, state string) {
	t.Helper()
	fx.exec(t, `UPDATE varroa.agent_sessions SET state = $2, ended_at = now() WHERE id = $1`, session, state)
}
