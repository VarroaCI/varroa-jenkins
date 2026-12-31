package recordstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
	"github.com/varroaci/varroa-jenkins/internal/bus"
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
	// The placement of the fixture names no Tenant object, and an ask needs its UID.
	fx.exec(t, `UPDATE varroa.run_agent_tasks SET task_tenant_uid = 'uid-1' WHERE run_id = $1 AND step_id = $2`, run.id, step)
	return step
}

// startRequest is the start of step with wait: false.
func startRequest(run taskTestRun, step string) CrossTenantRequest {
	req := taskRequestOf(CrossTenantKindTaskStart, run, step)
	*req.Wait = false
	return req
}

// joinRequest is a poll of the join joinID, with the checkpoint of the fixture.
func joinRequest(run taskTestRun, step, joinID string) CrossTenantRequest {
	req := taskRequestOf(CrossTenantKindTaskStatus, run, step)
	req.Join, req.JoinID = true, joinID
	req.StateEpoch, req.StateGeneration = meshPusherEpoch, taskTestGeneration
	return req
}

// stopRequest is the stop of the join joinID.
func stopRequest(run taskTestRun, step, joinID string) CrossTenantRequest {
	req := taskRequestOf(CrossTenantKindTaskCancel, run, step)
	req.JoinID = joinID
	return req
}

// started gives one run with a task run that no step waits for.
func (fx *taskFixture) started(t *testing.T) (taskTestRun, string, uuid.UUID) {
	t.Helper()
	run, step := fx.newRun(t), uuid.NewString()
	fx.wantAdmission(t, startRequest(run, step), taskAdmissionPending)
	fx.exec(t, `UPDATE varroa.run_agent_tasks SET task_tenant_uid = 'uid-1' WHERE run_id = $1`, run.id)
	session := fx.buildSession(t, run, step, "running", nil)
	if !fx.linkSession(t, run, step, session) {
		t.Fatal("the session was not linked")
	}
	return run, step, session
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

// linkRow is the part of a link row that the tests of the workers and of the round
// read.
type linkRow struct {
	Admission         string     `json:"admission"`
	AdmissionReason   string     `json:"admission_reason"`
	StartMode         string     `json:"start_mode"`
	Waited            bool       `json:"waited"`
	Joins             []taskJoin `json:"joins"`
	SessionID         string     `json:"session_id"`
	TaskNamespace     string     `json:"task_namespace"`
	TaskUID           string     `json:"task_uid"`
	TaskName          string     `json:"task_name"`
	State             string     `json:"state"`
	SkipReason        string     `json:"skip_reason"`
	ExitCode          *int       `json:"exit_code"`
	ErrorCode         string     `json:"error_code"`
	PullRequestURL    string     `json:"pull_request_url"`
	EndedAt           *time.Time `json:"ended_at"`
	KeyScannedAt      *time.Time `json:"key_scanned_at"`
	CancelRequestedAt *time.Time `json:"cancel_requested_at"`
	CancelReason      string     `json:"cancel_reason"`
	CancelledBy       string     `json:"cancelled_by"`
	CancelAuditedAt   *time.Time `json:"cancel_audited_at"`
	// Result is nil for SQL null and for JSON null. A test that needs the
	// difference reads the column.
	Result json.RawMessage `json:"result"`
}

// oneRow reads the only link row of run.
func (fx *taskFixture) oneRow(t *testing.T, run taskTestRun) linkRow {
	t.Helper()
	var row linkRow
	if err := json.Unmarshal([]byte(fx.wantRows(t, run, 1)[0]), &row); err != nil {
		t.Fatalf("decode a link row: %v", err)
	}
	return row
}

// buildSession stores the session of a task run that step of run started, as the
// agent runner does. report is the report of its context.
func (fx *taskFixture) buildSession(t *testing.T, run taskTestRun, step, state string, report map[string]any) uuid.UUID {
	t.Helper()
	return fx.buildAttempt(t, run, step, 1, state, report)
}

// buildAttempt stores the session of one attempt of step.
func (fx *taskFixture) buildAttempt(t *testing.T, run taskTestRun, step string, attempt int, state string, report map[string]any) uuid.UUID {
	t.Helper()
	s := taskSession{state: state, context: map[string]any{
		"tenant": testTenant, "tenantUID": "uid-1",
		"task":    map[string]any{"namespace": "ns-acme", "name": "review", "uid": "task-uid"},
		"trigger": map[string]any{"type": "pipeline", "key": pipeapi.Key(run.id.String(), step, attempt)},
		"caller": map[string]any{"cluster": testCluster, "tenant": testTenant, "runID": run.id.String(),
			"stepID": step, "attempt": attempt, "wait": "waited"},
		"report": report,
	}}
	if state == "skipped" {
		s.skipReason = "concurrency"
	}
	return fx.seedSession(t, s)
}

// linked gives one run with an accepted row and a live session.
func (fx *taskFixture) linked(t *testing.T) (taskTestRun, string, uuid.UUID) {
	t.Helper()
	run := fx.newRun(t)
	step := fx.reserve(t, run)
	session := fx.buildSession(t, run, step, "running", nil)
	if !fx.linkSession(t, run, step, session) {
		t.Fatal("the session was not linked")
	}
	return run, step, session
}

func (fx *taskFixture) linkSession(t *testing.T, run taskTestRun, step string, session uuid.UUID) bool {
	t.Helper()
	changed := false
	err := inTaskTx(context.Background(), fx.pool, pgx.TxOptions{}, func(tx pgx.Tx) (_ bool, err error) {
		changed, err = linkTaskSession(context.Background(), tx, taskRowKey{run.id, step, 1}, session)
		return changed, err
	})
	if err != nil {
		t.Fatalf("link: %v", err)
	}
	return changed
}

// cancelledBy ends a session as cancelled, with the canceller in its report.
func (fx *taskFixture) cancelledBy(t *testing.T, session uuid.UUID, by string) {
	t.Helper()
	fx.exec(t, `UPDATE varroa.agent_sessions SET state = 'cancelled', ended_at = now(),
		context = context || jsonb_build_object('report', jsonb_build_object('cancelled_by', $2::text)) WHERE id = $1`, session, by)
}

// setEnd writes the end of run as the ledger stores it. An empty reason is none.
func (fx *taskFixture) setEnd(t *testing.T, run taskTestRun, status, result, reason string) {
	t.Helper()
	fx.exec(t, `UPDATE varroa.runs SET status = $2, result = NULLIF($3, ''),
		payload = CASE WHEN $4 = '' THEN COALESCE(payload, '{}') - 'interrupted_reason'
		               ELSE COALESCE(payload, '{}') || jsonb_build_object('interrupted_reason', $4::text) END
		WHERE run_id = $1`, run.id, status, result, reason)
}

// ownerGone lists the owner of the runs of the fixture as a gone pod. A nil
// confirmed is an entry with no proof.
func (fx *taskFixture) ownerGone(t *testing.T, confirmed *time.Time) {
	t.Helper()
	raw, err := json.Marshal([]TenantSyncDeadInstance{{
		Instance: runningOwnerInstance, LastSeenAt: time.Now().Add(-24 * time.Hour), ConfirmedGoneAt: confirmed,
	}})
	if err != nil {
		t.Fatal(err)
	}
	fx.exec(t, `UPDATE varroa.tenant_placements SET dead_instances = $1::jsonb`, string(raw))
}

func (fx *taskFixture) workerDeps() TaskWorkerDeps {
	return TaskWorkerDeps{Pool: fx.pool, Cluster: testCluster, Runs: fx.deps.Runs, Logger: slog.New(slog.DiscardHandler)}
}

// round runs one pass of the task link round.
func (fx *taskFixture) round(t *testing.T, cancels *TaskCancelWorker) {
	t.Helper()
	if err := RunTaskLinkRound(context.Background(), fx.pool, TaskLinkConfig{Runs: fx.deps.Runs, Cancels: cancels}); err != nil {
		t.Fatalf("task link round: %v", err)
	}
}

// passDeadline moves the deadline of each reservation to the past.
func (fx *taskFixture) passDeadline(t *testing.T) {
	t.Helper()
	fx.exec(t, `UPDATE varroa.run_agent_tasks SET ask_deadline = now() - interval '1 minute' WHERE admission = 'pending'`)
}

// endLeases ends the lease of each ask.
func (fx *taskFixture) endLeases(t *testing.T) {
	t.Helper()
	fx.exec(t, `UPDATE varroa.run_agent_tasks SET ask_leased_until = now() - interval '1 second'`)
}

// taskRunner is the agent runner of a test. It answers with answer and records
// each request.
type taskRunner struct {
	mu       sync.Mutex
	subjects []string
	starts   []pipeapi.StartAsk
	cancels  []pipeapi.CancelAsk
	// limits holds the time limit of each request.
	limits   []time.Duration
	onStart  func(pipeapi.StartAsk) (pipeapi.StartReply, error)
	onCancel func(pipeapi.CancelAsk) (pipeapi.CancelReply, error)
}

var errNoTaskAnswer = errors.New("no answer")

func (r *taskRunner) request(_ context.Context, subject string, data []byte, limit time.Duration) ([]byte, error) {
	r.mu.Lock()
	r.limits = append(r.limits, limit)
	r.mu.Unlock()
	switch subject {
	case bus.AgentTasksPipelineStartSubject:
		ask, err := pipeapi.DecodeStartAsk(data)
		if err != nil {
			return nil, err
		}
		r.mu.Lock()
		r.subjects, r.starts = append(r.subjects, subject), append(r.starts, ask)
		r.mu.Unlock()
		if r.onStart == nil {
			return nil, errNoTaskAnswer
		}
		reply, err := r.onStart(ask)
		if err != nil {
			return nil, err
		}
		return json.Marshal(reply)
	case bus.AgentTasksPipelineCancelSubject:
		ask, err := pipeapi.DecodeCancelAsk(data)
		if err != nil {
			return nil, err
		}
		r.mu.Lock()
		r.subjects, r.cancels = append(r.subjects, subject), append(r.cancels, ask)
		r.mu.Unlock()
		if r.onCancel == nil {
			return nil, errNoTaskAnswer
		}
		reply, err := r.onCancel(ask)
		if err != nil {
			return nil, err
		}
		return json.Marshal(reply)
	}
	return nil, errors.New("unknown subject")
}

func (fx *taskFixture) startWorker(r *taskRunner) *TaskStartWorker {
	w := NewTaskStartWorker(fx.workerDeps())
	w.request = r.request
	return w
}

func (fx *taskFixture) cancelWorker(r *taskRunner) *TaskCancelWorker {
	w := NewTaskCancelWorker(fx.workerDeps())
	w.request = r.request
	return w
}

// doJobs does each due job of a worker and answers their count.
func doJobs(next func(context.Context) taskJob) int {
	for n := 0; ; n++ {
		job := next(context.Background())
		if job == nil {
			return n
		}
		job(context.Background())
	}
}
