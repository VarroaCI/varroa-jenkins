package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskbundle"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// newTaskRunFixture is the task write fixture with a start seam that records
// each request and returns *fail.
func newTaskRunFixture(t *testing.T) (f *tenantAgentFixture, source *fakeAgentTaskSource, sent *[]startreq.StartRequest, fail *error) {
	t.Helper()
	f, source, _ = newTaskWriteFixture(t)
	sent, fail = new([]startreq.StartRequest), new(error)
	f.deps.AgentTaskStart = func(_ context.Context, r startreq.StartRequest) error {
		if *fail != nil {
			return *fail
		}
		*sent = append(*sent, r)
		return nil
	}
	return f, source, sent, fail
}

func TestRunAgentTask(t *testing.T) {
	f, _, sent, _ := newTaskRunFixture(t)
	rec := f.do(t, f.writer, http.MethodPost, "/pipelines/team-a/tasks/review/run", map[string]any{"inputs": map[string]any{"path": "docs"}, "probe": true})
	if rec.Code != http.StatusAccepted || len(*sent) != 1 {
		t.Fatalf("run = %d %s, requests = %d", rec.Code, rec.Body, len(*sent))
	}
	id := decodeMap(t, rec)["requestId"]
	r := (*sent)[0]
	if r.TriggerKey != fmt.Sprintf("manual:%s", id) || r.TriggerType != "manual" || r.Namespace != "ns-a" || r.Name != "review" ||
		r.Tenant != "team-a" || r.TenantUID != "tenant-uid-team-a" || r.RequestedBy != "writer" || !r.Probe || r.Inputs["path"] != "docs" {
		t.Errorf("request = %+v for the id %v", r, id)
	}
	if len(f.events.events) != 1 {
		t.Fatalf("events = %+v, want one", f.events.events)
	}
	if e := f.events.events[0]; e.Type != "agent_task.run_requested" || e.Reason != "requested" || e.Tenant != "team-a" || e.Actor != "writer" {
		t.Errorf("event = %+v", e)
	}
	// The list joins the run to its request, and a cron run has no request.
	at := time.Now()
	for i, key := range []string{r.TriggerKey, startreq.CronKey("uid", 0, at)} {
		addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, at.Add(time.Duration(i)*time.Second), func(s *agent.Session) {
			s.Context["trigger"] = map[string]any{"key": key}
			s.State, s.SkipReason, s.LeaseOwner = agent.StateSkipped, agent.SkipSandboxUnavailable, ""
		})
	}
	items := decodeMap(t, f.do(t, f.reader, http.MethodGet, "/pipelines/team-a/tasks/review/runs", nil))["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("runs = %v, want two", items)
	}
	cron := items[0].(map[string]any)
	if got, present := cron["requestId"]; !present || got != nil {
		t.Errorf("requestId of the cron run = %v, present = %v; want null", got, present)
	}
	if got := items[1].(map[string]any)["requestId"]; got != id {
		t.Errorf("requestId of the manual run = %v, want %v", got, id)
	}
	// A body is optional.
	if rec := f.do(t, f.writer, http.MethodPost, "/pipelines/team-a/tasks/review/run", nil); rec.Code != http.StatusAccepted {
		t.Errorf("run with no body = %d %s", rec.Code, rec.Body)
	}
}

func TestRunAgentTaskRefusals(t *testing.T) {
	f, source, sent, fail := newTaskRunFixture(t)
	off := false
	source.in.Tasks[2].Spec.Enabled = &off // ns-a/triage
	many := map[string]any{}
	for i := range 17 {
		many[fmt.Sprint(i)] = i
	}
	run := func(claims *auth.Claims, task string, inputs any) (int, string) {
		t.Helper()
		var body any
		if inputs != nil {
			body = map[string]any{"inputs": inputs}
		}
		rec := f.do(t, claims, http.MethodPost, "/pipelines/team-a/tasks/"+task+"/run", body)
		return rec.Code, rec.Body.String()
	}
	for _, tc := range []struct {
		name   string
		claims *auth.Claims
		task   string
		inputs any
		want   int
	}{
		{"a reader", f.reader, "review", nil, 403},
		{"a stranger", f.stranger, "review", nil, 404},
		{"an absent task", f.writer, "none", nil, 404},
		{"a disabled task", f.writer, "triage", nil, 409},
		{"17 keys", f.writer, "review", many, 422},
		{"5 KiB", f.writer, "review", map[string]any{"a": strings.Repeat("x", 5<<10)}, 422},
		{"a list", f.writer, "review", []int{1}, 400},
	} {
		if code, body := run(tc.claims, tc.task, tc.inputs); code != tc.want {
			t.Errorf("%s = %d %s, want %d", tc.name, code, body, tc.want)
		}
	}
	source.in.MaxPerTenant = 0
	if code, body := run(f.writer, "review", nil); code != 409 || !strings.Contains(body, "not accepted") {
		t.Errorf("a task that is not accepted = %d %s, want 409", code, body)
	}
	source.in.MaxPerTenant = 4

	// The default policy is Skip with one run.
	addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), nil)
	if code, body := run(f.writer, "review", nil); code != 409 || !strings.Contains(body, "limit of 1") {
		t.Errorf("a task at its limit = %d %s, want 409", code, body)
	}
	if len(*sent) != 0 || len(f.events.events) != 0 {
		t.Errorf("a refused run sent %+v and published %+v", *sent, f.events.events)
	}
	source.in.Tasks[3].Spec.Limits.ConcurrencyPolicy = v1alpha1.AgentTaskConcurrencyReplace
	if code, body := run(f.writer, "review", nil); code != 202 {
		t.Errorf("Replace at the limit = %d %s, want 202", code, body)
	}
	*fail = errors.New("no stream")
	if code, body := run(f.writer, "review", nil); code != 503 {
		t.Errorf("a failed publish = %d %s, want 503", code, body)
	}
	if len(f.events.events) != 1 {
		t.Errorf("events = %+v, want the event of the stored request only", f.events.events)
	}
}

func sessionState(t *testing.T, f *tenantAgentFixture, id string) agent.SessionState {
	t.Helper()
	s, err := f.mem.GetSession(context.Background(), uuid.MustParse(id))
	if err != nil {
		t.Fatal(err)
	}
	return s.State
}

// TestCancelTaskRun covers the task route and the assistant route, which give the
// same answers.
func TestCancelTaskRun(t *testing.T) {
	f, source, _, _ := newTaskRunFixture(t)
	source.in.MaxPerTenant = 0 // A task that is not accepted can still have a run.
	waiting := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), func(s *agent.Session) {
		s.State, s.LeaseOwner = agent.StateWaitingApproval, ""
	})
	other := addTaskRun(t, f, agent.KindAgentTask, "agent:ns-a/team-a/tasks/third", time.Now(), nil)
	tenantAgent := addTaskRun(t, f, agent.KindTenantAgent, tenantAgentPrincipal, time.Now(), nil)
	const runs = "/pipelines/team-a/tasks/review/runs/"
	for _, run := range []string{other, tenantAgent, "bad", uuid.NewString()} {
		if rec := f.do(t, f.writer, http.MethodPost, runs+run+"/cancel", nil); rec.Code != http.StatusNotFound {
			t.Errorf("cancel of %s = %d, want 404", run, rec.Code)
		}
	}
	for i, path := range []string{runs + "%/cancel", "/assistant/sessions/%/cancel"} {
		running := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), nil)
		cancel := func(claims *auth.Claims, id string) int {
			return f.do(t, claims, http.MethodPost, strings.Replace(path, "%", id, 1), nil).Code
		}
		if code := cancel(f.writer, waiting); code != http.StatusConflict {
			t.Errorf("%s of a waiting run = %d, want 409", path, code)
		}
		// Only the error of the assistant route has a code.
		rec := f.do(t, f.writer, http.MethodPost, strings.Replace(path, "%", waiting, 1), nil)
		if got := strings.Contains(rec.Body.String(), `"code"`); got != (i == 1) {
			t.Errorf("%s of a waiting run = %s, has a code = %t", path, rec.Body, got)
		}
		for name, claims := range map[string]*auth.Claims{
			"a reader": f.reader, "a stranger": f.stranger, "the task": {Subject: reviewPrincipal, IssuedAt: time.Now()},
		} {
			if code := cancel(claims, running); code != http.StatusForbidden && code != http.StatusNotFound {
				t.Errorf("%s for %s = %d, want a refusal", path, name, code)
			}
		}
		if state := sessionState(t, f, running); state != agent.StateRunning {
			t.Fatalf("a refused cancel left the state %s", state)
		}
		if code := cancel(f.writer, running); code != http.StatusAccepted {
			t.Fatalf("%s = %d, want 202", path, code)
		}
		if state := sessionState(t, f, running); state != agent.StateCancelled {
			t.Errorf("state = %s, want cancelled", state)
		}
		if row, err := f.mem.GetSession(context.Background(), uuid.MustParse(running)); err != nil || row.TaskReport().CancelledBy != ActorFrom(f.writer) {
			t.Errorf("cancelled by %q, %v; want the person", row.TaskReport().CancelledBy, err)
		}
		events, err := f.mem.Events(context.Background(), uuid.MustParse(running), 0, 10)
		if err != nil || len(events) != 1 || events[0].Type != agent.EventDone {
			t.Errorf("events = %+v, %v; want one done event", events, err)
		}
		if code := cancel(f.writer, running); code != http.StatusConflict {
			t.Errorf("%s of an ended run = %d, want 409", path, code)
		}
		if len(f.events.events) != i+1 || f.events.events[i].Reason != "cancelled" || f.events.events[i].Tenant != "team-a" {
			t.Errorf("activity = %+v, want one cancel for each route", f.events.events)
		}
	}
	if state := sessionState(t, f, waiting); state != agent.StateWaitingApproval {
		t.Errorf("the waiting run is %s", state)
	}
}

// TestNoAgentCancelsARunOfABuild covers the session of a second run and the session of a
// Tenant agent. Neither one cancels a run that a build started, and a query or a body that
// names the build changes nothing.
func TestNoAgentCancelsARunOfABuild(t *testing.T) {
	f, _, _, _ := newTaskRunFixture(t)
	const build = "run:team-a/r1"
	id := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), func(s *agent.Session) {
		s.Trigger = "pipeline"
		s.Context["requestedBy"] = build
	})
	addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), nil)
	for name, claims := range map[string]*auth.Claims{
		"a task session": {Subject: reviewPrincipal, IssuedAt: time.Now()},
		"a Tenant agent": {Subject: tenantAgentPrincipal, IssuedAt: time.Now()},
	} {
		for _, path := range []string{"/pipelines/team-a/tasks/review/runs/" + id + "/cancel", "/assistant/sessions/" + id + "/cancel"} {
			body := map[string]any{"canceller": build, "by": build}
			if code := f.do(t, claims, http.MethodPost, path+"?canceller="+build, body).Code; code != http.StatusForbidden && code != http.StatusNotFound {
				t.Errorf("%s on %s = %d, want a refusal", name, path, code)
			}
		}
		// The MCP tool calls this function.
		if _, serr := NewServer(f.deps).CancelAgentTaskRun(context.Background(), claims, "team-a", "review", "", id); serr == nil {
			t.Errorf("the tool of %s cancelled the run", name)
		}
	}
	row, err := f.mem.GetSession(context.Background(), uuid.MustParse(id))
	if err != nil || row.State != agent.StateRunning || row.TaskReport().CancelledBy != "" || row.TaskReport().CancelRequested {
		t.Errorf("run = %s, %+v, %v; want a running run with no canceller", row.State, row.TaskReport(), err)
	}
}

// TestTaskSessionOnTheAssistantRoutes proves that the tenant grants alone decide
// on a task run.
func TestTaskSessionOnTheAssistantRoutes(t *testing.T) {
	f, source, _, _ := newTaskRunFixture(t)
	id := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), nil)
	path := "/assistant/sessions/" + id
	srv := NewServer(f.deps)
	sess, err := f.mem.GetSession(context.Background(), uuid.MustParse(id))
	if err != nil {
		t.Fatal(err)
	}
	if !srv.assistantGateAllows(f.stranger, sess) {
		t.Error("the assistant gate applies to a task run")
	}
	agentClaims := &auth.Claims{Subject: reviewPrincipal, IssuedAt: time.Now()}
	for _, tc := range []struct {
		name               string
		claims             *auth.Claims
		view, decide, full grantDecision
	}{
		{"reader", f.reader, grantAllowed, grantRefused, grantAllowed},
		{"writer", f.writer, grantAllowed, grantAllowed, grantAllowed},
		{"stranger", f.stranger, grantRefused, grantRefused, grantRefused},
		{"assistant admin", f.admin, grantRefused, grantRefused, grantRefused},
		{"the task itself", agentClaims, grantRefused, grantRefused, grantAllowed},
	} {
		ctx := context.Background()
		view, decide := srv.sessionDecision(ctx, tc.claims, sess, sessionView), srv.sessionDecision(ctx, tc.claims, sess, sessionDecide)
		full := srv.transcriptFullDecision(ctx, tc.claims, sess)
		if view != tc.view || decide != tc.decide || full != tc.full {
			t.Errorf("%s: view = %v, decide = %v, full = %v; want %v, %v, %v", tc.name, view, decide, full, tc.view, tc.decide, tc.full)
		}
	}

	rec := f.do(t, f.writer, http.MethodPost, path+"/messages", map[string]any{"message": "hello"})
	if rec.Code != http.StatusConflict || decodeMap(t, rec)["code"] != assistantErrAgentTask {
		t.Errorf("message = %d %s, want 409 %s", rec.Code, rec.Body, assistantErrAgentTask)
	}
	if events, err := f.mem.Events(context.Background(), sess.ID, 0, 10); err != nil || len(events) != 0 {
		t.Errorf("a refused message wrote %+v, %v", events, err)
	}

	// The list holds the sessions of the caller only.
	if rec := f.do(t, f.writer, http.MethodGet, "/assistant/sessions", nil); strings.Contains(rec.Body.String(), id) {
		t.Error("the assistant list holds a task run")
	}

	source.unsynced = true
	if got := srv.sessionDecision(context.Background(), f.reader, sess, sessionView); got != grantUnknown {
		t.Errorf("decision with no cache = %v, want unknown", got)
	}
	source.unsynced = false

	// With the feature off, the rules of an assistant session apply.
	f.deps.AgentTasks = false
	if srv.assistantGateAllows(f.stranger, sess) || srv.sessionDecision(context.Background(), f.reader, sess, sessionView) != grantRefused {
		t.Error("the task rules apply with the feature off")
	}
}

// TestTaskSessionFence hides a run that is older than the Tenant object.
func TestTaskSessionFence(t *testing.T) {
	created := time.Unix(1700000000, 0)
	f, _ := newAgentTaskFixture(t, []*v1alpha1.Tenant{{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a", CreationTimestamp: metav1.NewTime(created)},
		Spec:       v1alpha1.TenantSpec{Namespaces: []string{"ns-a"}, Pipelines: &v1alpha1.TenantPipelinesSpec{}},
	}})
	for age, want := range map[time.Duration]int{-time.Hour: http.StatusNotFound, time.Hour: http.StatusOK} {
		id := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, created.Add(age), nil)
		if rec := f.do(t, f.reader, http.MethodGet, "/assistant/sessions/"+id, nil); rec.Code != want {
			t.Errorf("a run %s after the Tenant = %d, want %d", age, rec.Code, want)
		}
	}
}

// followUpFixture is a run route fixture of the review task with a pull request output,
// a workspace, and a manual trigger. Each record below belongs to that task.
func followUpFixture(t *testing.T) (*tenantAgentFixture, *[]startreq.StartRequest, *fakeAgentTaskSource) {
	t.Helper()
	f, source, sent, _ := newTaskRunFixture(t)
	review := &source.in.Tasks[3]
	review.Spec.Outputs.PullRequest = &v1alpha1.AgentTaskPullRequest{}
	review.Spec.Workspace = &v1alpha1.AgentTaskWorkspace{Repository: "https://git.example.org/acme/app"}
	review.Spec.Triggers = []v1alpha1.AgentTaskTrigger{{Type: "manual"}}
	return f, sent, source
}

// recordRun adds a run of the review task that holds the record of pull request 58. The run
// has the state, and the record has the task UID, the Tenant UID, and the repository.
func recordRun(t *testing.T, f *tenantAgentFixture, state agent.SessionState, taskUID, repo string) uuid.UUID {
	t.Helper()
	id := uuid.MustParse(addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), func(s *agent.Session) {
		s.Context = map[string]any{
			"task":      map[string]any{"uid": taskUID},
			"tenantUID": "tenant-uid-team-a",
		}
		s.State = state
	}))
	rec := agent.PullRequest{
		Repository: repo, Number: 58, URL: repo + "/pulls/58", Branch: taskbundle.Branch("review", id.String()),
		Base: "main", OpenedBy: id.String(), Head: "head-1",
	}
	if err := f.mem.SetPullRequest(context.Background(), id, rec); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestRunAgentTaskFollowUp starts a follow-up of pull request 58 with the route. The sent
// request names the number and the cause.
func TestRunAgentTaskFollowUp(t *testing.T) {
	f, sent, _ := followUpFixture(t)
	recordRun(t, f, agent.StateCompleted, "uid-ns-a-review", "https://git.example.org/acme/app")
	rec := f.do(t, f.writer, http.MethodPost, "/pipelines/team-a/tasks/review/run", map[string]any{"pullRequest": 58})
	if rec.Code != http.StatusAccepted || len(*sent) != 1 {
		t.Fatalf("run = %d %s, requests = %d", rec.Code, rec.Body, len(*sent))
	}
	if r := (*sent)[0]; r.PullRequest != 58 || r.Cause != agent.CauseRequest {
		t.Errorf("request = pullRequest %d, cause %q; want 58 and request", r.PullRequest, r.Cause)
	}
	t.Run("an update", func(t *testing.T) {
		f, sent, _ := followUpFixture(t)
		recordRun(t, f, agent.StateCompleted, "uid-ns-a-review", "https://git.example.org/acme/app")
		rec := f.do(t, f.writer, http.MethodPost, "/pipelines/team-a/tasks/review/run", map[string]any{"pullRequest": 58, "update": true})
		if rec.Code != http.StatusAccepted || len(*sent) != 1 {
			t.Fatalf("run = %d %s, requests = %d", rec.Code, rec.Body, len(*sent))
		}
		if r := (*sent)[0]; r.PullRequest != 58 || r.Cause != agent.CauseUpdate {
			t.Errorf("request = pullRequest %d, cause %q; want 58 and update", r.PullRequest, r.Cause)
		}
	})
}

// TestRunAgentTaskFollowUpRefusals gives each refusal of the number its own case. No
// refusal sends a request.
func TestRunAgentTaskFollowUpRefusals(t *testing.T) {
	const notRecorded = "Varroa holds no record of pull request #58 for this task"
	cases := []struct {
		name  string
		setup func(t *testing.T, f *tenantAgentFixture, source *fakeAgentTaskSource)
		body  map[string]any
		code  int
		text  string
	}{
		{name: "zero", body: map[string]any{"pullRequest": 0}, code: 422, text: "pullRequest must be a number of 1 or more"},
		{name: "a negative number", body: map[string]any{"pullRequest": -1}, code: 422, text: "pullRequest must be a number of 1 or more"},
		{name: "a number above the limit", body: map[string]any{"pullRequest": 2147483648}, code: 422, text: "pullRequest must be a number of 1 or more"},
		{name: "a probe", body: map[string]any{"pullRequest": 58, "probe": true}, code: 422, text: "a probe run changes no pull request"},
		{name: "an update with no pull request", body: map[string]any{"update": true}, code: 422, text: "update needs pullRequest"},
		{name: "no pull request output", body: map[string]any{"pullRequest": 58}, code: 409, text: "the agent task has no pull request output",
			setup: func(_ *testing.T, _ *tenantAgentFixture, source *fakeAgentTaskSource) {
				source.in.Tasks[3].Spec.Outputs.PullRequest = nil
			}},
		{name: "no record", body: map[string]any{"pullRequest": 58}, code: 422, text: notRecorded},
		{name: "a record of another task", body: map[string]any{"pullRequest": 58}, code: 422, text: notRecorded,
			setup: func(t *testing.T, f *tenantAgentFixture, _ *fakeAgentTaskSource) {
				recordRun(t, f, agent.StateCompleted, "uid-ns-a-other", "https://git.example.org/acme/app")
			}},
		{name: "a record of another repository", body: map[string]any{"pullRequest": 58}, code: 422, text: notRecorded,
			setup: func(t *testing.T, f *tenantAgentFixture, _ *fakeAgentTaskSource) {
				recordRun(t, f, agent.StateCompleted, "uid-ns-a-review", "https://git.example.org/acme/other")
			}},
		{name: "a run that works on the pull request", body: map[string]any{"pullRequest": 58}, code: 409, text: "pull request #58; wait for its end or cancel it",
			setup: func(t *testing.T, f *tenantAgentFixture, _ *fakeAgentTaskSource) {
				recordRun(t, f, agent.StateRunning, "uid-ns-a-review", "https://git.example.org/acme/app")
			}},
		{name: "a run that waits for an approval", body: map[string]any{"pullRequest": 58}, code: 409, text: "pull request #58; wait for its end or cancel it",
			setup: func(t *testing.T, f *tenantAgentFixture, _ *fakeAgentTaskSource) {
				recordRun(t, f, agent.StateWaitingApproval, "uid-ns-a-review", "https://git.example.org/acme/app")
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, sent, source := followUpFixture(t)
			if c.setup != nil {
				c.setup(t, f, source)
			}
			rec := f.do(t, f.writer, http.MethodPost, "/pipelines/team-a/tasks/review/run", c.body)
			if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.text) {
				t.Errorf("run = %d %s, want %d with %q", rec.Code, rec.Body, c.code, c.text)
			}
			if len(*sent) != 0 {
				t.Errorf("a refused run sent %d requests", len(*sent))
			}
		})
	}

	t.Run("a store fault", func(t *testing.T) {
		f, sent, _ := followUpFixture(t)
		recordRun(t, f, agent.StateCompleted, "uid-ns-a-review", "https://git.example.org/acme/app")
		f.deps.Assistant.Store = &recordFault{Store: f.deps.Assistant.Store}
		f.router = NewRouter(f.deps)
		rec := f.do(t, f.writer, http.MethodPost, "/pipelines/team-a/tasks/review/run", map[string]any{"pullRequest": 58})
		if rec.Code != http.StatusServiceUnavailable || len(*sent) != 0 {
			t.Errorf("run = %d %s with %d requests, want 503 and none", rec.Code, rec.Body, len(*sent))
		}
	})
}

// TestRetentionEndsTheRecord deletes the only row of the record. The route then answers 422
// and sends no request.
func TestRetentionEndsTheRecord(t *testing.T) {
	f, sent, _ := followUpFixture(t)
	recordRun(t, f, agent.StateCompleted, "uid-ns-a-review", "https://git.example.org/acme/app")
	// The recorder deletes the row after the retention. The store answers no row.
	f.deps.Assistant.Store = &recordGone{Store: f.deps.Assistant.Store}
	f.router = NewRouter(f.deps)
	rec := f.do(t, f.writer, http.MethodPost, "/pipelines/team-a/tasks/review/run", map[string]any{"pullRequest": 58})
	if rec.Code != http.StatusUnprocessableEntity || len(*sent) != 0 {
		t.Errorf("run = %d %s with %d requests, want 422 and none", rec.Code, rec.Body, len(*sent))
	}
}

// recordFault answers a store fault for the record read of a pull request.
type recordFault struct{ store.Store }

func (recordFault) PullRequestRow(context.Context, string, int) (store.PullRequestRow, error) {
	return store.PullRequestRow{}, fmt.Errorf("read the record: %w", store.ErrUnavailable)
}

// recordGone answers no row for the record read of a pull request.
type recordGone struct{ store.Store }

func (recordGone) PullRequestRow(context.Context, string, int) (store.PullRequestRow, error) {
	return store.PullRequestRow{}, store.ErrNotFound
}
