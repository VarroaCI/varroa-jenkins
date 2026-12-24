package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/approval"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/followup"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskbundle"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

const reviewRuns = "/pipelines/team-a/tasks/review/runs/"

func taskEvent(t *testing.T, kind agent.EventType, payload any) agent.EventInput {
	t.Helper()
	ev, err := agent.NewEvent(kind, payload)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

// addTaskRunEvents stores one run of the task review with its events.
func addTaskRunEvents(t *testing.T, f *tenantAgentFixture, edit func(*agent.Session), events ...agent.EventInput) string {
	t.Helper()
	sess := agent.Session{
		Kind: agent.KindAgentTask, Principal: reviewPrincipal, Tenant: "team-a", Cluster: "core", Trigger: "manual",
		KeySource: agent.KeySourceTenant, DataSharing: agent.DataMetadata, State: agent.StateRunning, LeaseOwner: "a", StartedAt: time.Now(),
		Context: taskRunContext("tenant-uid-team-a"),
	}
	if edit != nil {
		edit(&sess)
	}
	created, _, err := f.mem.CreateSession(context.Background(), sess, events)
	if err != nil {
		t.Fatal(err)
	}
	return created.ID.String()
}

func TestGetAgentTaskRun(t *testing.T) {
	f, source := newAgentTaskFixture(t, nil)
	source.in.MaxPerTenant = 0 // A task that is not accepted can still have a run.
	out := func(stream, text string) agent.EventInput {
		return taskEvent(t, agent.EventOutput, agent.OutputPayload{Stream: stream, Text: text})
	}
	run := addTaskRunEvents(t, f, func(s *agent.Session) { s.Context["inputs"] = map[string]any{"path": "docs"} },
		taskEvent(t, agent.EventTaskStatus, agent.TaskStatusPayload{Phase: agent.PhaseStarted}),
		out("stdout", "\x1b[2J\x1b]0;title\x07one\r\npart"),
		out("stderr", "10%\r20%\u009b1m \x08two\x00\n"),
		taskEvent(t, agent.EventResult, agent.ResultPayload{Result: map[string]any{"summary": "text", "count": 9007199254740993}}),
		taskEvent(t, agent.EventResult, agent.BundlePayload{Size: 3, SHA256: "aa"}),
		out("stderr", "\n\x1b[31mlast"),
	)
	exit := 3
	if _, err := f.mem.SetExitCode(context.Background(), uuid.MustParse(run), exit, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.mem.EndSession(context.Background(), uuid.MustParse(run), store.EndInput{
		From: []agent.SessionState{agent.StateRunning}, State: agent.StateFailed,
		Events: []agent.EventInput{taskEvent(t, agent.EventError, agent.ErrorPayload{Code: agent.CodeExitNonzero, Message: "the \x1b[1mcommand ended"})},
	}); err != nil {
		t.Fatal(err)
	}

	var got AgentTaskRunDetail
	decodeBody(t, f.do(t, f.reader, http.MethodGet, reviewRuns+run, nil), &got)
	if got.ID != run || got.State != "failed" || got.ErrorCode == nil || *got.ErrorCode != "exit_nonzero" || got.ExitCode == nil || *got.ExitCode != exit || got.EndedAt == nil {
		t.Errorf("run = %+v", got.AgentTaskRunView)
	}
	if got.ErrorMessage == nil || *got.ErrorMessage != "the command ended" || got.Inputs["path"] != "docs" || got.Approval != nil || got.Omitted != nil {
		t.Errorf("message = %v, inputs = %v, approval = %+v, omitted = %v", got.ErrorMessage, got.Inputs, got.Approval, got.Omitted)
	}
	if string(got.Result) != `{"count":9007199254740993,"summary":"text"}` {
		t.Errorf("result = %s, want the file and not the bundle", got.Result)
	}
	// A new stream starts a line, and no control character is left.
	want := TextWindow{Text: "one\npart\n10% 20%1m two\n\nlast", TotalLines: 5, StartLine: 1, EndLine: 5}
	if got.Transcript != want {
		t.Errorf("transcript = %+v, want %+v", got.Transcript, want)
	}
	for query, want := range map[string]TextWindow{
		"?lines=1":            {Text: "last", TotalLines: 5, StartLine: 5, EndLine: 5},
		"?fromLine=2&lines=1": {Text: "part", TotalLines: 5, StartLine: 2, EndLine: 2},
		"?fromLine=9":         {TotalLines: 5},
	} {
		var got AgentTaskRunDetail
		decodeBody(t, f.do(t, f.reader, http.MethodGet, reviewRuns+run+query, nil), &got)
		if got.Transcript != want {
			t.Errorf("%s = %+v, want %+v", query, got.Transcript, want)
		}
	}
	// The stored transcript keeps its bytes.
	if evs := runEvents(t, f, uuid.MustParse(run)); !strings.Contains(string(evs[1].Payload), `\u001b[2J`) {
		t.Errorf("stored output = %s", evs[1].Payload)
	}
	for _, query := range []string{"?lines=0", "?lines=501", "?lines=x", "?fromLine=0", "?fromLine=x"} {
		if rec := f.do(t, f.reader, http.MethodGet, reviewRuns+run+query, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", query, rec.Code)
		}
	}
}

// TestGetAgentTaskRunRefusals proves that a run answers only below its own task,
// and only to a caller who may read its Tenant.
func TestGetAgentTaskRunRefusals(t *testing.T) {
	f, _ := newAgentTaskFixture(t, nil)
	run := addTaskRunEvents(t, f, nil)
	other := addTaskRun(t, f, agent.KindAgentTask, "agent:ns-a/team-a/tasks/third", time.Now(), nil)
	tenantAgent := addTaskRun(t, f, agent.KindTenantAgent, tenantAgentPrincipal, time.Now(), nil)
	for _, tc := range []struct {
		name   string
		claims *auth.Claims
		path   string
		want   int
	}{
		{"a reader", f.reader, reviewRuns + run, http.StatusOK},
		{"a stranger", f.stranger, reviewRuns + run, http.StatusNotFound},
		{"a run of another task", f.reader, reviewRuns + other, http.StatusNotFound},
		{"another session", f.reader, reviewRuns + tenantAgent, http.StatusNotFound},
		{"no run id", f.reader, reviewRuns + "bad", http.StatusNotFound},
		{"no such run", f.reader, reviewRuns + uuid.NewString(), http.StatusNotFound},
		{"another task", f.reader, "/pipelines/team-a/tasks/third/runs/" + run, http.StatusNotFound},
		{"another tenant", f.auditor, "/pipelines/team-m/tasks/member/runs/" + run, http.StatusNotFound},
		{"two namespaces", f.reader, "/pipelines/team-a/tasks/triage/runs/" + run, http.StatusConflict},
	} {
		if rec := f.do(t, tc.claims, http.MethodGet, tc.path, nil); rec.Code != tc.want {
			t.Errorf("%s = %d %s, want %d", tc.name, rec.Code, rec.Body, tc.want)
		}
	}
}

// TestGetAgentTaskRunReadsEachPage reads a transcript with more events than one
// page of the store.
func TestGetAgentTaskRunReadsEachPage(t *testing.T) {
	f, _ := newAgentTaskFixture(t, nil)
	events := make([]agent.EventInput, 0, 2*taskEventPageSize)
	for i := range cap(events) {
		events = append(events, taskEvent(t, agent.EventOutput, agent.OutputPayload{Stream: "stdout", Text: fmt.Sprintf("line %d\n", i+1)}))
	}
	run := addTaskRunEvents(t, f, nil, events...)
	var got AgentTaskRunDetail
	decodeBody(t, f.do(t, f.reader, http.MethodGet, reviewRuns+run+"?lines=2", nil), &got)
	if want := (TextWindow{Text: "line 1999\nline 2000", TotalLines: 2000, StartLine: 1999, EndLine: 2000}); got.Transcript != want {
		t.Errorf("transcript = %+v, want %+v", got.Transcript, want)
	}
}

func TestGetAgentTaskRunApproval(t *testing.T) {
	f := newTaskApproval(t)
	args, err := json.Marshal(approval.Arguments{
		Repo: "https://git.example.org/acme/app", Base: "release", Branch: "varroa/review-1", Title: "Fix\x1b[2J", Body: "why\x07\nmore", SHA256: "bundle-sha",
		Commits: []forgeapi.BundleCommit{{SHA: "c1", Subject: "first\x1b[1m"}}, Files: []string{"a.go"}, Insertions: 4, Deletions: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	second := f.newApproval(t, args)
	read := func(run uuid.UUID) AgentTaskRunDetail {
		t.Helper()
		rec := f.do(t, f.reader, http.MethodGet, reviewRuns+run.String(), nil)
		matchSchema(t, rec, "AgentTaskRunDetail")
		var got AgentTaskRunDetail
		decodeBody(t, rec, &got)
		return got
	}
	if got := read(f.run); got.State != "waiting_approval" || got.Approval == nil || got.Approval.Title != "Fix" || got.Approval.URL != "" {
		t.Errorf("without a dashboard address: %+v", got.Approval)
	}
	f.deps.DashboardURL = "https://varroa.example.com"
	got := read(second).Approval
	if got == nil || got.URL != "https://varroa.example.com/pipelines/team-a/tasks/review?namespace=ns-a&tab=approvals" {
		t.Fatalf("approval = %+v, want the page of the approvals", got)
	}
	if got.Title != "Fix" || got.Body != "why\nmore" || got.Commits[0].Subject != "first" || got.Commits[0].SHA != "c1" ||
		!slices.Equal(got.Files, []string{"a.go"}) || got.Insertions != 4 || got.Deletions != 2 || got.Branch != "varroa/review-1" || got.Base != "release" ||
		got.Repository != "https://git.example.org/acme/app" || got.ExpiresAt.IsZero() {
		t.Errorf("approval = %+v", got)
	}

	if code, body := f.decide(f.writer, "deny"); code != http.StatusOK {
		t.Fatalf("deny = %d %v", code, body)
	}
	if got := read(f.run); got.State != "cancelled" || got.Approval != nil {
		t.Errorf("after the decision: state = %s, approval = %+v", got.State, got.Approval)
	}

	// The approval of a follow-up names its pull request, and its file in conflict.
	ff := newTaskFollowUpApproval(t)
	rec := ff.do(t, ff.reader, http.MethodGet, reviewRuns+ff.run.String(), nil)
	matchSchema(t, rec, "AgentTaskRunDetail")
	var follow AgentTaskRunDetail
	decodeBody(t, rec, &follow)
	if a := follow.Approval; a == nil || a.Tool != approval.ToolUpdate || a.PullRequestNumber != 58 || a.PullRequestURL != taskPullURL ||
		!slices.Equal(a.Conflicts, []string{"a.go"}) {
		t.Errorf("follow-up approval = %+v", a)
	}
}

// newApproval stores a second run that waits for a person, with args.
func (f *taskApprovalFixture) newApproval(t *testing.T, args json.RawMessage) uuid.UUID {
	t.Helper()
	run := uuid.MustParse(addTaskRunEvents(t, f.tenantAgentFixture, nil))
	id := uuid.New()
	if out, err := f.mem.CreateTaskApproval(context.Background(), run, agent.Approval{
		ID: id, CallID: "call-2", Tool: approval.Tool, TargetKind: agent.TargetNone, Arguments: args, ExpiresAt: f.now.Add(time.Hour),
	}, taskEvent(t, agent.EventApprovalRequested, agent.ApprovalRequestedPayload{ApprovalID: id.String()})); err != nil || out != store.TaskApprovalCreated {
		t.Fatalf("approval = %s, %v", out, err)
	}
	return run
}

// TestAgentTaskRunBounded proves that a bounded read keeps its size, leaves the
// largest texts out, and names them.
func TestAgentTaskRunBounded(t *testing.T) {
	f, _ := newAgentTaskFixture(t, nil)
	big := strings.Repeat("<&>", 6000)
	run := addTaskRunEvents(t, f, func(s *agent.Session) { s.Context["inputs"] = map[string]any{"path": "docs"} },
		taskEvent(t, agent.EventResult, agent.ResultPayload{Result: big}),
		taskEvent(t, agent.EventOutput, agent.OutputPayload{Stream: "stdout", Text: strings.Repeat("<<<<<<<<<<<<<<<<<<<<\n", 2000)}),
	)
	read := AgentTaskRunRead{Lines: 500, MaxBytes: RunLogTextMaxBytes}
	got, serr := NewServer(f.deps).GetAgentTaskRun(context.Background(), f.reader, "team-a", "review", "", run, read)
	if serr != nil {
		t.Fatal(serr)
	}
	if size := jsonSize(got); size > RunLogTextMaxBytes+200 || size < RunLogTextMaxBytes/2 {
		t.Errorf("size = %d, want at most %d", size, RunLogTextMaxBytes)
	}
	if !slices.Equal(got.Omitted, []string{"result"}) || got.Result != nil || got.Inputs["path"] != "docs" || !got.Transcript.Truncated || got.Transcript.EndLine != 2000 {
		t.Errorf("omitted = %v, inputs = %v, end line = %d; want only the result left out", got.Omitted, got.Inputs, got.Transcript.EndLine)
	}
	read.MaxBytes = 0
	if got, serr = NewServer(f.deps).GetAgentTaskRun(context.Background(), f.reader, "team-a", "review", "", run, read); serr != nil || len(got.Result) == 0 || got.Omitted != nil {
		t.Errorf("a whole read left out %v, %v", got.Omitted, serr)
	}

	// The conflict names of an approval are left out before the approval itself.
	conflicts := make([]string, 8000)
	for i := range conflicts {
		conflicts[i] = fmt.Sprintf("conflict-%05d.go", i)
	}
	args, err := json.Marshal(approval.Arguments{Repo: "https://git.example.org/acme/app", Base: "main", Branch: "varroa/review-1", Conflicts: conflicts})
	if err != nil {
		t.Fatal(err)
	}
	pending := uuid.MustParse(addTaskRunEvents(t, f, nil))
	id := uuid.New()
	if out, err := f.mem.CreateTaskApproval(context.Background(), pending, agent.Approval{
		ID: id, CallID: "call-3", Tool: approval.Tool, TargetKind: agent.TargetNone, Arguments: args, ExpiresAt: time.Now().Add(time.Hour),
	}, taskEvent(t, agent.EventApprovalRequested, agent.ApprovalRequestedPayload{ApprovalID: id.String()})); err != nil || out != store.TaskApprovalCreated {
		t.Fatalf("approval = %s, %v", out, err)
	}
	got, serr = NewServer(f.deps).GetAgentTaskRun(context.Background(), f.reader, "team-a", "review", "", pending.String(), AgentTaskRunRead{Lines: 500, MaxBytes: RunLogTextMaxBytes})
	if serr != nil || !slices.Contains(got.Omitted, "approval.conflicts") {
		t.Errorf("omitted = %v, %v; want approval.conflicts", got.Omitted, serr)
	}
}

// TestPullRequestState reads the state of the pull request of a run. A run that works on it
// names the run. Each other case answers no state.
func TestPullRequestState(t *testing.T) {
	const repo = "https://git.example.org/acme/app"
	snap := snapshot.Snapshot{Task: snapshot.Task{UID: "uid-ns-a-review"}, TenantUID: "tenant-uid-team-a"}
	state := func(t *testing.T, f *tenantAgentFixture, sess agent.Session, snap snapshot.Snapshot) *AgentTaskPullRequestState {
		t.Helper()
		out, serr := NewServer(f.deps).pullRequestState(context.Background(), sess, snap)
		if serr != nil {
			t.Fatal(serr)
		}
		return out
	}

	f, _, _ := followUpFixture(t)
	running := recordRun(t, f, agent.StateRunning, "uid-ns-a-review", repo)
	sess := agent.Session{Principal: reviewPrincipal, PullRequest: &[]int{58}[0]}
	got := state(t, f, sess, snap)
	if got == nil || got.Number != 58 || got.URL != repo+"/pulls/58" || got.ActiveRun != running.String() {
		t.Errorf("active run = %+v; want the number, the address, and the run %s", got, running)
	}

	g, _, _ := followUpFixture(t)
	recordRun(t, g, agent.StateCompleted, "uid-ns-a-review", repo)
	got = state(t, g, sess, snap)
	if got == nil || got.Number != 58 || got.ActiveRun != "" {
		t.Errorf("no active run = %+v; want the number and no run", got)
	}
	if got := state(t, g, agent.Session{Principal: reviewPrincipal}, snap); got != nil {
		t.Errorf("a run with no number = %+v, want nil", got)
	}
	if got := state(t, g, agent.Session{Principal: reviewPrincipal, PullRequest: &[]int{99}[0]}, snap); got != nil {
		t.Errorf("no row = %+v, want nil", got)
	}
	other := snap
	other.TenantUID = "other-tenant"
	if got := state(t, g, sess, other); got != nil {
		t.Errorf("another Tenant object = %+v, want nil", got)
	}
}

// TestPullRequestStateBehindSkippedRows checks that sixty skipped rows do not hide the
// round limit. The state counts three rounds and waits for a person.
func TestPullRequestStateBehindSkippedRows(t *testing.T) {
	const repo = "https://git.example.org/acme/app"
	snap := snapshot.Snapshot{Task: snapshot.Task{UID: "uid-ns-a-review"}, TenantUID: "tenant-uid-team-a"}
	f, _, _ := followUpFixture(t)
	record := recordRun(t, f, agent.StateCompleted, "uid-ns-a-review", repo)
	rec := agent.PullRequest{
		Repository: repo, Number: 58, URL: repo + "/pulls/58", Branch: taskbundle.Branch("review", record.String()),
		Base: "main", OpenedBy: record.String(), Head: "head-1", Round: followup.MaxRounds,
	}
	if err := f.mem.SetPullRequest(context.Background(), record, rec); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(time.Hour)
	skipped := func(reason agent.SkipReason, when time.Time) {
		t.Helper()
		addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, when, func(s *agent.Session) {
			n := 58
			s.Context["cause"] = agent.CauseRequest
			s.State, s.SkipReason, s.PullRequest = agent.StateSkipped, reason, &n
		})
	}
	skipped(agent.SkipFollowUpLimit, at)
	for i := range 60 {
		skipped(agent.SkipNotPermitted, at.Add(time.Duration(i+1)*time.Second))
	}
	out, serr := NewServer(f.deps).pullRequestState(context.Background(), agent.Session{Principal: reviewPrincipal, PullRequest: &[]int{58}[0]}, snap)
	if serr != nil || out == nil {
		t.Fatalf("state = %+v, %v", out, serr)
	}
	if out.Rounds != 3 || out.MaxRounds != followup.MaxRounds || !out.WaitsForPerson || out.ActiveRun != "" {
		t.Errorf("state = rounds %d of %d, waits %t, active run %q; want 3 of 3, waits, and no run", out.Rounds, out.MaxRounds, out.WaitsForPerson, out.ActiveRun)
	}
}

// TestPullRequestStateOfAMissingRecord answers nil when the store holds no row.
func TestPullRequestStateOfAMissingRecord(t *testing.T) {
	f, _, _ := followUpFixture(t)
	f.deps.Assistant.Store = &recordGone{Store: f.deps.Assistant.Store}
	sess := agent.Session{Principal: reviewPrincipal, PullRequest: &[]int{58}[0]}
	out, serr := NewServer(f.deps).pullRequestState(context.Background(), sess, snapshot.Snapshot{Task: snapshot.Task{UID: "uid-ns-a-review"}})
	if serr != nil || out != nil {
		t.Errorf("state = %+v, %v; want nil and no error", out, serr)
	}
}
