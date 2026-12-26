package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/openapi"
	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskbundle"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

// reportCall sends one request as the credential kind of the session sid.
func reportCall(f *tenantAgentFixture, kind auth.CredentialKind, sid, method, path, body string) *httptest.ResponseRecorder {
	return serve(f, reportRequest(kind, sid, method, path, strings.NewReader(body)))
}

func reportRequest(kind auth.CredentialKind, sid, method, path string, body io.Reader) *http.Request {
	req := httptest.NewRequest(method, "/api/v1/task-runs/"+path, body)
	ctx := auth.ContextWithClaims(req.Context(), &auth.Claims{Subject: reviewPrincipal})
	return req.WithContext(auth.ContextWithCredential(auth.ContextWithAgentSession(ctx, sid), auth.Credential{Kind: kind}))
}

func serve(f *tenantAgentFixture, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	return rec
}

// taskReports returns a fixture with one running run, and a function that sends a
// report with the token of that run and answers the status.
func taskReports(t *testing.T) (*tenantAgentFixture, uuid.UUID, func(method, path, body string) int) {
	t.Helper()
	f, _ := newAgentTaskFixture(t, nil)
	values := taskRunContext("tenant-uid-team-a")
	values["trigger"] = map[string]any{"type": "manual"}
	id := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), func(s *agent.Session) { s.Context = values })
	return f, uuid.MustParse(id), func(method, path, body string) int {
		return reportCall(f, auth.CredentialAgentTask, id, method, id+"/"+path, body).Code
	}
}

func runEvents(t *testing.T, f *tenantAgentFixture, id uuid.UUID) []agent.Event {
	t.Helper()
	evs, err := f.mem.Events(context.Background(), id, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func runRow(t *testing.T, f *tenantAgentFixture, id uuid.UUID) agent.Session {
	t.Helper()
	sess, err := f.mem.GetSession(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

var reportRoutes = []struct{ method, path, body string }{
	{"GET", "task", ""},
	{"POST", "output", `{"seq":1,"stream":"stdout","text":"x"}`},
	{"POST", "heartbeat", ""},
	{"PUT", "result", `{"summary":"x"}`},
	{"PUT", "usage", `{"tokens":1}`},
	{"POST", "exit", `{"code":0}`},
}

// allReportRoutes adds the bundle route, which accepts only a run with a pull
// request output.
var allReportRoutes = append(slices.Clone(reportRoutes), struct{ method, path, body string }{"PUT", "bundle", "x"})

// TestTaskReportsNeedTheTokenOfTheRun covers a user token, the token of another
// run, and a Tenant agent session. Each refusal writes nothing.
func TestTaskReportsNeedTheTokenOfTheRun(t *testing.T) {
	f, id, _ := taskReports(t)
	run := id.String()
	for _, r := range allReportRoutes {
		for name, rec := range map[string]*httptest.ResponseRecorder{
			"a user":         f.do(t, f.admin, r.method, "/task-runs/"+run+"/"+r.path, nil),
			"another run":    reportCall(f, auth.CredentialAgentTask, uuid.NewString(), r.method, run+"/"+r.path, r.body),
			"a tenant agent": reportCall(f, auth.CredentialTenantAgent, run, r.method, run+"/"+r.path, r.body),
			"no run id":      reportCall(f, auth.CredentialAgentTask, "x", r.method, "x/"+r.path, r.body),
		} {
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s: %s %s = %d, want 403", name, r.method, r.path, rec.Code)
			}
		}
	}
	if got := runRow(t, f, id); got.ReportedAt != nil || got.ExitCode != nil || len(runEvents(t, f, id)) != 0 {
		t.Errorf("a refused report changed the run: %+v", got)
	}
}

func TestTaskReportsFollowTheFeature(t *testing.T) {
	f, id, call := taskReports(t)
	f.deps.AgentTasks = false
	f.router = NewRouter(f.deps)
	for _, r := range allReportRoutes {
		if code := call(r.method, r.path, r.body); code != http.StatusNotFound {
			t.Errorf("%s with the feature off = %d, want 404", r.path, code)
		}
	}
	f.deps.AgentTasks, f.deps.Assistant = true, nil
	f.router = NewRouter(f.deps)
	for _, r := range allReportRoutes {
		if code := call(r.method, r.path, r.body); code != http.StatusServiceUnavailable {
			t.Errorf("%s of %s with no session store = %d, want 503", r.path, id, code)
		}
	}
}

// TestTaskReportsRecordTheTime checks that each accepted call sets reported_at,
// and that a run that ended accepts none.
func TestTaskReportsRecordTheTime(t *testing.T) {
	for _, r := range reportRoutes {
		f, id, call := taskReports(t)
		if code := call(r.method, r.path, r.body); code != http.StatusOK && code != http.StatusNoContent {
			t.Errorf("%s = %d", r.path, code)
		}
		if runRow(t, f, id).ReportedAt == nil {
			t.Errorf("%s did not set reported_at", r.path)
		}
		done, _ := agent.NewEvent(agent.EventDone, agent.DonePayload{State: agent.StateCancelled})
		if _, err := f.mem.EndSession(context.Background(), id, store.EndInput{
			From: []agent.SessionState{agent.StateRunning}, State: agent.StateCancelled, Events: []agent.EventInput{done},
		}); err != nil {
			t.Fatal(err)
		}
		before := len(runEvents(t, f, id))
		for _, late := range reportRoutes {
			if code := call(late.method, late.path, late.body); code != http.StatusConflict {
				t.Errorf("%s after the end = %d, want 409", late.path, code)
			}
		}
		if got := len(runEvents(t, f, id)); got != before {
			t.Errorf("%d events follow the done event", got-before)
		}
	}
}

// TestTaskOutputIsStoredOneTime covers the scenario of a repeated chunk, the
// replacement of a NUL character, and a chunk that no log line holds.
func TestTaskOutputIsStoredOneTime(t *testing.T) {
	f, id, call := taskReports(t)
	var logs bytes.Buffer
	f.deps.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.router = NewRouter(f.deps)
	const text = "tenant-content"
	for range 2 {
		if code := call("POST", "output", `{"seq":7,"stream":"stderr","text":"`+text+`\u0000"}`); code != http.StatusNoContent {
			t.Fatalf("output = %d", code)
		}
	}
	evs := runEvents(t, f, id)
	if len(evs) != 1 || evs[0].Type != agent.EventOutput {
		t.Fatalf("events = %+v, want one output event", evs)
	}
	var p agent.OutputPayload
	if err := json.Unmarshal(evs[0].Payload, &p); err != nil || p != (agent.OutputPayload{Chunk: 7, Stream: "stderr", Text: text + "\uFFFD"}) {
		t.Errorf("payload = %+v, %v", p, err)
	}
	f.deps.Assistant.Store = failingReports{f.deps.Assistant.Store}
	if code := call("POST", "output", `{"seq":8,"stream":"stdout","text":"`+text+`"}`); code != http.StatusInternalServerError {
		t.Errorf("output with a store fault = %d, want 500", code)
	}
	if logs.Len() == 0 || strings.Contains(logs.String(), text) {
		t.Errorf("log = %q, want a line without the text of the chunk", logs.String())
	}
}

type failingReports struct{ store.Store }

func (failingReports) AppendOutput(context.Context, uuid.UUID, int64, string, string, store.OutputLimit) (bool, bool, error) {
	return false, false, errors.New("fault")
}

func TestTaskOutputIsCutOneTime(t *testing.T) {
	for key, value := range map[string]int{"outputBytes": taskOutputMaxTotal - 1, "outputChunks": taskOutputMaxChunks} {
		f, id, call := taskReports(t)
		if err := f.mem.SetTaskContext(context.Background(), id, []string{agent.CtxReport, key}, value); err != nil {
			t.Fatal(err)
		}
		for _, seq := range []string{"1", "2", "3"} {
			if code := call("POST", "output", `{"seq":`+seq+`,"stream":"stdout","text":"abc"}`); code != http.StatusNoContent {
				t.Fatalf("output = %d", code)
			}
		}
		evs := runEvents(t, f, id)
		if len(evs) != 1 || !strings.Contains(string(evs[0].Payload), "transcript is cut") {
			t.Errorf("%s: events = %+v, want one event that names the cut", key, evs)
		}
	}
}

func TestTaskReportBodies(t *testing.T) {
	big := func(n int) string { return `{"seq":1,"stream":"stdout","text":"` + strings.Repeat("a", n) + `"}` }
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"POST", "output", big(taskOutputMaxBody - 64), 204},
		{"POST", "output", big(taskOutputMaxBody), 413},
		{"POST", "output", `{"seq":0,"stream":"stdout","text":"x"}`, 422},
		{"POST", "output", `{"seq":9007199254740992,"stream":"stdout","text":"x"}`, 204},
		{"POST", "output", `{"seq":9007199254740993,"stream":"stdout","text":"x"}`, 422},
		{"POST", "output", `{"seq":1,"stream":"other","text":"x"}`, 422},
		{"POST", "output", `{"seq":1,"stream":"stdout","text":""}`, 422},
		{"POST", "output", `{"seq":"1"}`, 422},
		{"PUT", "result", big(taskResultMaxBody), 413},
		{"PUT", "result", `not json`, 422},
		{"PUT", "result", `{} {}`, 422},
		{"PUT", "result", ``, 422},
		{"PUT", "result", `"text"`, 204},
		{"PUT", "result", `{"a":[1e999]}`, 422},
		{"PUT", "usage", big(taskUsageMaxBody), 413},
		{"PUT", "usage", `{`, 422},
		{"PUT", "usage", `{"a":1e999}`, 422},
		{"POST", "exit", `{}`, 422},
		{"POST", "exit", `{"code":256}`, 422},
		{"POST", "exit", `{"code":-1}`, 422},
		{"POST", "exit", `{"code":255}`, 204},
	} {
		f, id, call := taskReports(t)
		if got := call(tc.method, tc.path, tc.body); got != tc.want {
			t.Errorf("%s %.40s = %d, want %d", tc.path, tc.body, got, tc.want)
		}
		if accepted := runRow(t, f, id).ReportedAt != nil; accepted != (tc.want == 204) {
			t.Errorf("%s %.40s: reported_at set = %t", tc.path, tc.body, accepted)
		}
	}
}

// TestTaskResultNumberIsADouble checks that the row and the event stream hold the
// same value for an integer above 2^53.
func TestTaskResultNumberIsADouble(t *testing.T) {
	f, id, call := taskReports(t)
	if code := call("PUT", "result", `{"id":12345678901234567}`); code != http.StatusNoContent {
		t.Fatalf("result = %d", code)
	}
	evs := runEvents(t, f, id)
	const want = `"result":{"id":12345678901234568}`
	if len(evs) != 1 || string(evs[0].Payload) != "{"+want+"}" {
		t.Fatalf("events = %+v, want %s", evs, want)
	}
	if frame, err := assistantEventFrame(evs[0], true); err != nil || !strings.Contains(string(frame), want) {
		t.Errorf("frame = %s, %v; want %s", frame, err, want)
	}
}

// TestTaskReportsOnce covers the reports that a run sends one time.
func TestTaskReportsOnce(t *testing.T) {
	f, id, call := taskReports(t)
	for _, step := range []struct {
		method, path, body string
		want               int
	}{
		{"PUT", "result", `{"summary":"one\u0000"}`, 204},
		{"PUT", "result", `{"summary":"two"}`, 409},
		{"PUT", "usage", `{"tokens":12}`, 204},
		{"PUT", "usage", `{"tokens":13}`, 409},
		{"POST", "exit", `{"code":3}`, 204},
		{"POST", "exit", `{"code":0}`, 409},
	} {
		if got := call(step.method, step.path, step.body); got != step.want {
			t.Errorf("%s %s = %d, want %d", step.path, step.body, got, step.want)
		}
	}
	evs := runEvents(t, f, id)
	if len(evs) != 1 || evs[0].Type != agent.EventResult || string(evs[0].Payload) != `{"result":{"summary":"one`+"\uFFFD"+`"}}` {
		t.Errorf("events = %+v, want one result", evs)
	}
	row := runRow(t, f, id)
	if row.ExitCode == nil || *row.ExitCode != 3 {
		t.Errorf("exit code = %v, want 3", row.ExitCode)
	}
	usage := map[string]any{"tokens": float64(12)}
	if got := row.TaskReport().Usage; !reflect.DeepEqual(got, usage) {
		t.Errorf("usage = %v, want %v", got, usage)
	}
	var page AgentTaskRunPage
	decodeBody(t, f.do(t, f.reader, http.MethodGet, "/pipelines/team-a/tasks/review/runs", nil), &page)
	if len(page.Items) != 1 || !reflect.DeepEqual(page.Items[0].Usage, usage) {
		t.Errorf("runs = %+v, want the usage report", page.Items)
	}
}

// TestTaskFile checks the task file against the snapshot and the contract. The
// file names no Secret.
func TestTaskFile(t *testing.T) {
	f, _ := newAgentTaskFixture(t, nil)
	f.deps.AgentTaskProbeCanaryHost = "private.example.com"
	f.router = NewRouter(f.deps)
	secret := v1alpha1.AgentTaskSecretRef{Name: "model-key", Key: "value"}
	snap := snapshot.Snapshot{
		Goal: "Read the runs.", Model: "m1", Trigger: snapshot.Trigger{Type: "cron", Key: "cron:1"}, Inputs: map[string]any{"a": "b"}, Probe: true,
		Limits:    v1alpha1.AgentTaskLimits{Timeout: &metav1.Duration{Duration: time.Hour}, Concurrency: 1},
		Workspace: &v1alpha1.AgentTaskWorkspace{Repository: "https://git.example.com/a/b", Ref: "main"},
		Outputs:   v1alpha1.AgentTaskOutputs{PullRequest: &v1alpha1.AgentTaskPullRequest{}},
		Reach: []v1alpha1.AgentTaskReach{
			{Host: "api.example.com", Env: "API_KEY", Credential: &v1alpha1.AgentTaskReachCredential{SecretRef: &secret}},
			{Host: "b.example.com", Env: "API_KEY"}, {Host: "c.example.com"},
		},
	}
	get := func(snap snapshot.Snapshot) *httptest.ResponseRecorder {
		values, err := snap.Context()
		if err != nil {
			t.Fatal(err)
		}
		id := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), func(s *agent.Session) { s.Context = values })
		return reportCall(f, auth.CredentialAgentTask, id, http.MethodGet, id+"/task", "")
	}
	doc, err := (&openapi3.Loader{IsExternalRefsAllowed: false}).LoadFromData(openapi.SpecJSON)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []snapshot.Snapshot{snap, {Trigger: snapshot.Trigger{Type: "manual"}}} {
		rec := get(s)
		var body any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("task file = %d %s", rec.Code, rec.Body)
		}
		if err := doc.Components.Schemas["components_schemas_TaskFile"].Value.VisitJSON(body); err != nil {
			t.Errorf("the task file does not match the contract: %v", err)
		}
		if strings.Contains(rec.Body.String(), secret.Name) {
			t.Error("the task file names a Secret")
		}
	}
	var got TaskFile
	decodeBody(t, get(snap), &got)
	if got.Goal != taskProbeGoal || got.PrivateCanaryHost != "private.example.com" || got.Model != "m1" || got.Trigger.Type != "cron" || got.Inputs["a"] != "b" || !got.Probe || !got.PullRequest ||
		got.Limits.Timeout.Duration != time.Hour || *got.Workspace != (TaskFileWorkspace{Repository: snap.Workspace.Repository}) ||
		!slices.Equal(got.ReachEnv, []string{"API_KEY"}) {
		t.Errorf("task file = %+v", got)
	}
	fork := snap
	fork.Fork = true
	decodeBody(t, get(fork), &got)
	if got.PullRequest {
		t.Error("the task file of a run for a fork asks for a pull request")
	}
	snap.Probe = false
	if rec := get(snap); !strings.Contains(rec.Body.String(), snap.Goal) || strings.Contains(rec.Body.String(), "anary") {
		t.Errorf("the file of a run that is no probe = %s", rec.Body)
	}
	snap.Goal = strings.Repeat("a", taskFileMaxBytes)
	if rec := get(snap); rec.Code != http.StatusInternalServerError {
		t.Errorf("a task file above the limit = %d, want 500", rec.Code)
	}

	// A follow-up names its pull request, and the target head of its workspace.
	follow := snapshot.Snapshot{
		Goal: "Fix it.", Model: "m1", Trigger: snapshot.Trigger{Type: "manual"},
		Workspace: &v1alpha1.AgentTaskWorkspace{Repository: "https://git.example.com/a/b", Ref: "main"},
		Outputs:   v1alpha1.AgentTaskOutputs{PullRequest: &v1alpha1.AgentTaskPullRequest{}},
		Cause:     agent.CauseRequest,
		PullRequest: &agent.PullRequest{
			Repository: "https://git.example.com/a/b", Number: 58, URL: "https://git.example.com/a/b/pulls/58",
			Branch: "varroa/review/abc123", Base: "main", StartHead: "head-1", Head: "head-1", TargetHead: "target-1",
		},
	}
	rec := get(follow)
	var fileFollow TaskFile
	decodeBody(t, rec, &fileFollow)
	if fileFollow.FollowUp == nil || fileFollow.FollowUp.Cause != agent.CauseRequest || fileFollow.FollowUp.Round != 0 ||
		fileFollow.FollowUp.PullRequest.Number != 58 || fileFollow.FollowUp.PullRequest.URL != follow.PullRequest.URL ||
		fileFollow.FollowUp.TargetBranch != taskbundle.TargetBranch || fileFollow.Workspace == nil || fileFollow.Workspace.TargetCommit != "target-1" {
		t.Errorf("follow-up task file = %+v, %+v", fileFollow.FollowUp, fileFollow.Workspace)
	}
	var anyBody any
	if err := json.Unmarshal(rec.Body.Bytes(), &anyBody); err != nil {
		t.Fatal(err)
	}
	if err := doc.Components.Schemas["components_schemas_TaskFile"].Value.VisitJSON(anyBody); err != nil {
		t.Errorf("the follow-up task file does not match the contract: %v", err)
	}
	// A follow-up of a failed build names the build in the task file.
	built := follow
	built.Cause = agent.CauseBuildFailed
	built.Event = &snapshot.FollowUpEvent{Build: &snapshot.FailedBuild{Run: "run-7", Job: "team-a/build", Number: 7}}
	rec = get(built)
	var fileBuilt TaskFile
	decodeBody(t, rec, &fileBuilt)
	if fileBuilt.FollowUp == nil || fileBuilt.FollowUp.Cause != agent.CauseBuildFailed || fileBuilt.FollowUp.Build == nil ||
		fileBuilt.FollowUp.Build.Run != "run-7" || fileBuilt.FollowUp.Build.Job != "team-a/build" || fileBuilt.FollowUp.Build.Number != 7 {
		t.Errorf("build follow-up task file = %+v", fileBuilt.FollowUp)
	}
	var builtBody any
	if err := json.Unmarshal(rec.Body.Bytes(), &builtBody); err != nil {
		t.Fatal(err)
	}
	if err := doc.Components.Schemas["components_schemas_TaskFile"].Value.VisitJSON(builtBody); err != nil {
		t.Errorf("the build follow-up task file does not match the contract: %v", err)
	}
}

// A follow-up of a review names the review in the task file. The text keeps its line
// break, its quotation mark, and its control character, because it is data in JSON.
func TestTaskFileReview(t *testing.T) {
	f, _ := newAgentTaskFixture(t, nil)
	f.router = NewRouter(f.deps)
	doc, err := (&openapi3.Loader{IsExternalRefsAllowed: false}).LoadFromData(openapi.SpecJSON)
	if err != nil {
		t.Fatal(err)
	}
	const text = "line one\nsaid \"ok\"\x01 end"
	review := snapshot.Snapshot{
		Goal: "Fix it.", Model: "m1", Trigger: snapshot.Trigger{Type: "follow_up"},
		Workspace: &v1alpha1.AgentTaskWorkspace{Repository: "https://git.example.com/a/b", Ref: "main"},
		Outputs:   v1alpha1.AgentTaskOutputs{PullRequest: &v1alpha1.AgentTaskPullRequest{}},
		Cause:     agent.CauseChangesRequested,
		PullRequest: &agent.PullRequest{
			Repository: "https://git.example.com/a/b", Number: 58, URL: "https://git.example.com/a/b/pulls/58",
			Branch: "varroa/review/abc123", Base: "main", StartHead: "head-1", Head: "head-1", TargetHead: "target-1",
		},
		Event: &snapshot.FollowUpEvent{Review: &snapshot.Review{
			Author: "bob", Body: text, URL: "https://git.example.com/a/b/pulls/58#review",
			Comments: []forgeapi.ReviewComment{{Path: "a.go", Line: 3, Body: "why"}, {Path: "b.go", Line: 9, Body: "old"}},
		}},
	}
	values, err := review.Context()
	if err != nil {
		t.Fatal(err)
	}
	id := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), func(s *agent.Session) { s.Context = values })
	rec := reportCall(f, auth.CredentialAgentTask, id, http.MethodGet, id+"/task", "")
	var got TaskFile
	decodeBody(t, rec, &got)
	if got.FollowUp == nil || got.FollowUp.Cause != agent.CauseChangesRequested || got.FollowUp.Review == nil {
		t.Fatalf("follow-up task file = %+v", got.FollowUp)
	}
	r := got.FollowUp.Review
	if r.Body != text || r.Author != "bob" || r.URL != review.Event.Review.URL || !reflect.DeepEqual(r.Comments, review.Event.Review.Comments) {
		t.Errorf("review = %+v; want the text and the comments that the run got", r)
	}
	var body any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if err := doc.Components.Schemas["components_schemas_TaskFile"].Value.VisitJSON(body); err != nil {
		t.Errorf("the review task file does not match the contract: %v", err)
	}
}

// TestTaskFileRefusesUnknownRow reads the task file of a run with a part that this
// version does not know. The route answers 503, and the body names no value.
func TestTaskFileRefusesUnknownRow(t *testing.T) {
	f, _ := newAgentTaskFixture(t, nil)
	f.router = NewRouter(f.deps)
	values, err := snapshot.Snapshot{Goal: "private-goal", Trigger: snapshot.Trigger{Type: "manual"}}.Context()
	if err != nil {
		t.Fatal(err)
	}
	values["future"] = "private-value"
	id := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), func(s *agent.Session) { s.Context = values })
	rec := reportCall(f, auth.CredentialAgentTask, id, http.MethodGet, id+"/task", "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("task file = %d %s, want 503", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "private-") {
		t.Errorf("the body holds a value: %s", rec.Body)
	}
}
