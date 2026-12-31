package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/approval"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/followup"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

const taskPullURL = "https://git.example.org/acme/app/pulls/1"

// pushRelay records each pull request. before runs inside the request.
type pushRelay struct {
	ForgeRelay
	pulls  []forgeapi.PullRequestRequest
	before func()
	reply  forgeapi.PullRequestReply
	err    error
}

func (p *pushRelay) PullRequest(ctx context.Context, _ string, req forgeapi.PullRequestRequest) (forgeapi.PullRequestReply, error) {
	p.pulls = append(p.pulls, req)
	if p.before != nil {
		p.before()
	}
	if ctx.Err() != nil {
		return forgeapi.PullRequestReply{}, ctx.Err()
	}
	return p.reply, p.err
}

type taskApprovalFixture struct {
	*tenantAgentFixture
	t      *testing.T
	relay  *pushRelay
	bucket *memBundles
	source *fakeAgentTaskSource
	run    uuid.UUID
	id     uuid.UUID
	now    time.Time
}

// followUpOpenedBy is the run that opened pull request 58 of a follow-up test.
const followUpOpenedBy = "01980000-0000-7000-8000-4d2a6c8e0f17"

// newTaskApproval returns a run that waits for a person, with its bundle.
func newTaskApproval(t *testing.T) *taskApprovalFixture {
	t.Helper()
	return newTaskApprovalFor(t, false)
}

// newTaskFollowUpApproval returns a follow-up of pull request 58 that waits for a person.
// Its approval has the tool update_pull_request.
func newTaskFollowUpApproval(t *testing.T) *taskApprovalFixture {
	t.Helper()
	return newTaskApprovalFor(t, true)
}

// newTaskApprovalFor applies edits to the snapshot of the run before it stores the run.
func newTaskApprovalFor(t *testing.T, followUp bool, edits ...func(*snapshot.Snapshot)) *taskApprovalFixture {
	t.Helper()
	inner, source, _, _ := newTaskRunFixture(t)
	f := &taskApprovalFixture{
		tenantAgentFixture: inner, t: t, source: source, bucket: &memBundles{objects: map[string][]byte{}}, now: time.Now().UTC(),
		relay: &pushRelay{reply: forgeapi.PullRequestReply{Status: forgeapi.Status{OK: true}, URL: taskPullURL, Number: 1}},
	}
	f.deps.AgentTaskBundles, f.deps.ForgeRelay = f.bucket, f.relay
	f.rt.Now = func() time.Time { return f.now }
	f.router = NewRouter(f.deps)
	snap := snapshot.Snapshot{
		Task: snapshot.Task{Namespace: "ns-a", Name: "review", UID: "task-uid"}, Tenant: "team-a", TenantUID: "tenant-uid-team-a",
		BaseCommit: "base-sha", Workspace: &v1alpha1.AgentTaskWorkspace{Repository: "https://git.example.org/acme/app"},
		Outputs: v1alpha1.AgentTaskOutputs{PullRequest: &v1alpha1.AgentTaskPullRequest{Base: "release"}},
	}
	tool, args := approval.Tool, approval.Arguments{
		Repo: "https://git.example.org/acme/app", Base: "release", Branch: "varroa/review/abc123",
		Title: "Fix", Body: "why", SHA256: "bundle-sha", Head: "head-sha",
	}
	if followUp {
		rec := agent.PullRequest{
			Repository: "https://git.example.org/acme/app", Number: 58, URL: taskPullURL, Branch: "varroa/review/abc123",
			Base: "release", OpenedBy: followUpOpenedBy, Head: "head-1", StartHead: "head-1", TargetHead: "target-1",
		}
		snap.Cause, snap.PullRequest = agent.CauseRequest, &rec
		tool = approval.ToolUpdate
		args = approval.Arguments{
			Repo: "https://git.example.org/acme/app", Base: "release", Branch: "varroa/review/abc123",
			SHA256: "bundle-sha", Head: "head-sha", PullRequestNumber: 58, PullRequestURL: taskPullURL,
			Conflicts: []string{"a.go"},
		}
	}
	for _, edit := range edits {
		edit(&snap)
	}
	values, err := snap.Context()
	if err != nil {
		t.Fatal(err)
	}
	f.run = uuid.MustParse(addTaskRun(t, inner, agent.KindAgentTask, reviewPrincipal, time.Now(), func(s *agent.Session) { s.Context = values }))
	f.bucket.objects[f.run.String()] = []byte("bundle")
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	f.id = uuid.New()
	requested, err := agent.NewEvent(agent.EventApprovalRequested, agent.ApprovalRequestedPayload{ApprovalID: f.id.String()})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := f.mem.CreateTaskApproval(context.Background(), f.run, agent.Approval{
		ID: f.id, CallID: "call-1", Tool: tool, TargetKind: agent.TargetNone, Arguments: raw, ExpiresAt: f.now.Add(time.Hour),
	}, requested); err != nil || out != store.TaskApprovalCreated {
		t.Fatalf("approval = %s, %v", out, err)
	}
	return f
}

func (f *taskApprovalFixture) decide(claims *auth.Claims, verb string) (int, map[string]any) {
	f.t.Helper()
	rec := f.do(f.t, claims, http.MethodPost, "/assistant/approvals/"+f.id.String()+"/"+verb, nil)
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, body
}

func (f *taskApprovalFixture) row() agent.Session { return runRow(f.t, f.tenantAgentFixture, f.run) }

func (f *taskApprovalFixture) hasBundle() bool { _, ok := f.bucket.get(f.run); return ok }

// wantPending checks that a person can decide again.
func (f *taskApprovalFixture) wantPending() {
	f.t.Helper()
	a, err := f.mem.GetApproval(context.Background(), f.id)
	if err != nil || a.State != agent.ApprovalPending || a.ClaimedAt != nil || f.row().State != agent.StateWaitingApproval || !f.hasBundle() {
		f.t.Errorf("approval = %+v, %v, run %s, bundle %t; want pending with no claim", a, err, f.row().State, f.hasBundle())
	}
}

// errorEvents returns the payloads of the error events of the run.
func (f *taskApprovalFixture) errorEvents() string {
	var out []string
	for _, ev := range runEvents(f.t, f.tenantAgentFixture, f.run) {
		if ev.Type == agent.EventError {
			out = append(out, string(ev.Payload))
		}
	}
	return strings.Join(out, " ")
}

func (f *taskApprovalFixture) types() string {
	evs := runEvents(f.t, f.tenantAgentFixture, f.run)
	out := make([]string, 0, len(evs))
	for _, ev := range evs {
		out = append(out, string(ev.Type))
	}
	return strings.Join(out, " ")
}

func TestApproveTaskPullRequest(t *testing.T) {
	f := newTaskApproval(t)
	code, body := f.decide(f.writer, "approve")
	if code != http.StatusOK {
		t.Fatalf("approve = %d %v", code, body)
	}
	if got := body["result"].(map[string]any); got["content"] != taskPullURL || got["isError"] != false {
		t.Errorf("result = %v", got)
	}
	want := forgeapi.BundleRef{RunID: f.run.String(), SHA256: "bundle-sha", Head: "head-sha", BaseCommit: "base-sha", TenantUID: "tenant-uid-team-a"}
	if len(f.relay.pulls) != 1 || *f.relay.pulls[0].Bundle != want || f.relay.pulls[0].Task != "review" || f.relay.pulls[0].Base != "release" ||
		f.relay.pulls[0].Repo != "https://git.example.org/acme/app" || f.relay.pulls[0].Title != "Fix" {
		t.Errorf("requests = %+v", f.relay.pulls)
	}
	row := f.row()
	if row.State != agent.StateCompleted || row.TaskReport().PullRequestURL != taskPullURL || f.hasBundle() {
		t.Errorf("run = %s, %q, bundle %t", row.State, row.TaskReport().PullRequestURL, f.hasBundle())
	}
	if row.PullRequest == nil || *row.PullRequest != 1 {
		t.Fatalf("pull request column = %v, want 1", row.PullRequest)
	}
	rec := taskPullRequestRecord(t, row)
	if rec.Number != 1 || rec.URL != taskPullURL || rec.Base != "release" || rec.Branch != "varroa/review/abc123" ||
		rec.Head != "head-sha" || rec.Repository != "https://git.example.org/acme/app" || rec.OpenedBy != f.run.String() {
		t.Errorf("record = %+v", rec)
	}
	if got := f.types(); got != "approval_requested approval_resolved tool_result done" {
		t.Errorf("events = %s", got)
	}
	evs := runEvents(t, f.tenantAgentFixture, f.run)
	var result agent.ToolResultPayload
	if err := json.Unmarshal(evs[2].Payload, &result); err != nil || result.CallID != "call-1" || result.Name != "open_pull_request" || result.Content != taskPullURL || result.IsError {
		t.Errorf("tool result = %+v, %v", result, err)
	}
	a, err := f.mem.GetApproval(context.Background(), f.id)
	if err != nil || a.State != agent.ApprovalApproved || a.ResolvedBy != "writer" {
		t.Errorf("approval = %+v, %v", a, err)
	}
	if len(f.calls.calls) != 0 {
		t.Errorf("the tool host got %q", f.calls.calls)
	}
	list := f.do(t, f.reader, http.MethodGet, "/pipelines/team-a/tasks/review/runs", nil)
	if !strings.Contains(list.Body.String(), `"pullRequestUrl":"`+taskPullURL+`"`) {
		t.Errorf("runs = %s, want the address", list.Body)
	}
	if code, _ := f.decide(f.writer, "approve"); code != http.StatusConflict || len(f.relay.pulls) != 1 {
		t.Errorf("a second approve = %d with %d requests, want 409 and 1", code, len(f.relay.pulls))
	}
}

// taskPullRequestRecord reads the record of the pull request of a run from its context.
func taskPullRequestRecord(t *testing.T, row agent.Session) agent.PullRequest {
	t.Helper()
	raw, err := json.Marshal(row.Context[agent.CtxPullRequest])
	if err != nil {
		t.Fatal(err)
	}
	var rec agent.PullRequest
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("record = %s: %v", raw, err)
	}
	return rec
}

// failFirstResolve fails the first resolution of an approval, after the record is written.
type failFirstResolve struct {
	store.Store
	failed bool
}

func (s *failFirstResolve) ResolveApproval(ctx context.Context, id uuid.UUID, r store.Resolution) (store.ResolveResult, error) {
	if !s.failed {
		s.failed = true
		return store.ResolveResult{}, errors.New("store down")
	}
	return s.Store.ResolveApproval(ctx, id, r)
}

// TestApproveFirstRunAfterRecord fails the resolution after the record of the pull
// request is written. The second approve then ends the run as completed. Both pushes
// send the same arguments, and the forge answers each with the same number.
func TestApproveFirstRunAfterRecord(t *testing.T) {
	f := newTaskApproval(t)
	wrapped := &failFirstResolve{Store: f.deps.Assistant.Store}
	f.deps.Assistant.Store = wrapped
	f.router = NewRouter(f.deps)

	if code, body := f.decide(f.writer, "approve"); code < 500 {
		t.Fatalf("the first approve = %d %v, want a server error", code, body)
	}
	if row := f.row(); row.State == agent.StateCompleted || row.PullRequest == nil || *row.PullRequest != 1 {
		t.Fatalf("after the failed resolution: state %s, column %v; want the run open with the record", row.State, row.PullRequest)
	}

	code, body := f.decide(f.writer, "approve")
	if code != http.StatusOK {
		t.Fatalf("the second approve = %d %v", code, body)
	}
	if row := f.row(); row.State != agent.StateCompleted || row.TaskReport().PullRequestURL != taskPullURL {
		t.Errorf("run = %s, %q; want completed with the address", row.State, row.TaskReport().PullRequestURL)
	}
	if len(f.relay.pulls) != 2 {
		t.Fatalf("pushes = %d, want 2", len(f.relay.pulls))
	}
	if !reflect.DeepEqual(f.relay.pulls[0], f.relay.pulls[1]) {
		t.Errorf("the second push differs from the first: %+v and %+v", f.relay.pulls[0], f.relay.pulls[1])
	}
}

func TestTaskApprovalNeedsAPersonWithTenantWrite(t *testing.T) {
	f := newTaskApproval(t)
	for name, claims := range map[string]*auth.Claims{
		"a reader": f.reader, "a stranger": f.stranger, "the task": {Subject: reviewPrincipal, IssuedAt: time.Now()},
	} {
		for _, verb := range []string{"approve", "deny"} {
			if code, _ := f.decide(claims, verb); code != http.StatusNotFound && code != http.StatusForbidden {
				t.Errorf("%s of %s = %d, want a refusal", verb, name, code)
			}
		}
	}
	// A run of an earlier Tenant object of the name is hidden.
	f.source.in.Tenants[0].UID = "other-uid"
	if code, _ := f.decide(f.writer, "approve"); code != http.StatusNotFound {
		t.Errorf("a run of a replaced Tenant = %d, want 404", code)
	}
	f.source.in.Tenants[0].UID = "tenant-uid-team-a"
	f.source.unsynced = true
	if code, _ := f.decide(f.writer, "approve"); code != http.StatusServiceUnavailable {
		t.Errorf("a cache that is not ready = %d, want 503", code)
	}
	f.source.unsynced = false
	paused := true
	if _, err := f.mem.PutSettings(context.Background(), agent.ScopeGlobal, store.SettingsPatch{Paused: &paused}, "x"); err != nil {
		t.Fatal(err)
	}
	if code, body := f.decide(f.writer, "approve"); code != http.StatusConflict || body["code"] != assistantErrKillSwitch {
		t.Errorf("a paused platform = %d %v", code, body)
	}
	if len(f.relay.pulls) != 0 {
		t.Errorf("%d requests went to the forge", len(f.relay.pulls))
	}
	f.wantPending()
}

// TestTwoApproversPushOneTime decides again while the first push runs.
func TestTwoApproversPushOneTime(t *testing.T) {
	f := newTaskApproval(t)
	f.relay.before = func() {
		for _, verb := range []string{"approve", "deny"} {
			if code, body := f.decide(f.writer, verb); code != http.StatusConflict || body["code"] != assistantErrBusy {
				t.Errorf("%s during a push = %d %v, want 409", verb, code, body)
			}
		}
		for _, path := range []string{"/pipelines/team-a/tasks/review/runs/" + f.run.String() + "/cancel", "/assistant/sessions/" + f.run.String() + "/cancel"} {
			if rec := f.do(t, f.writer, http.MethodPost, path, nil); rec.Code != http.StatusConflict {
				t.Errorf("%s during a push = %d, want 409", path, rec.Code)
			}
		}
		// The expiry passes during the push.
		f.now = f.now.Add(3 * time.Hour)
	}
	if code, body := f.decide(f.writer, "approve"); code != http.StatusOK || len(f.relay.pulls) != 1 {
		t.Errorf("approve = %d %v with %d requests", code, body, len(f.relay.pulls))
	}
	if got := f.row().State; got != agent.StateCompleted {
		t.Errorf("run = %s", got)
	}
}

func TestFailedTaskPushCanBeRepeated(t *testing.T) {
	f := newTaskApproval(t)
	good := f.relay.reply
	for name, tc := range map[string]struct {
		reply  forgeapi.PullRequestReply
		err    error
		status int
		code   string
	}{
		"a refusal":      {forgeapi.PullRequestReply{Status: forgeapi.Status{Code: forgeapi.CodeBranchExists, Error: "x"}}, nil, http.StatusBadGateway, forgeapi.CodeBranchExists},
		"no answer":      {forgeapi.PullRequestReply{}, errors.New("private"), http.StatusBadGateway, forgeapi.CodeForgeUnreachable},
		"another Tenant": {forgeapi.PullRequestReply{Status: forgeapi.Status{Code: forgeapi.CodeTenantChanged}}, nil, http.StatusConflict, forgeapi.CodeTenantChanged},
	} {
		f.relay.reply, f.relay.err = tc.reply, tc.err
		if code, body := f.decide(f.writer, "approve"); code != tc.status || body["code"] != tc.code || strings.Contains(body["error"].(string), "private") {
			t.Errorf("%s = %d %v, want %d %s", name, code, body, tc.status, tc.code)
		}
		f.wantPending()
	}
	// The repeat sends the same bundle, so the operator finds what the first
	// request made.
	f.relay.reply, f.relay.err = good, nil
	if code, body := f.decide(f.writer, "approve"); code != http.StatusOK {
		t.Errorf("a repeat = %d %v", code, body)
	}
	if n := len(f.relay.pulls); n != 4 || *f.relay.pulls[0].Bundle != *f.relay.pulls[3].Bundle {
		t.Errorf("%d requests, want 4 for the same bundle", n)
	}
}

func TestExpiredTaskApprovalPushesNothing(t *testing.T) {
	f := newTaskApproval(t)
	f.now = f.now.Add(2 * time.Hour)
	if code, body := f.decide(f.writer, "approve"); code != http.StatusConflict || body["code"] != assistantErrApprovalExpired || len(f.relay.pulls) != 0 {
		t.Errorf("approve = %d %v with %d requests", code, body, len(f.relay.pulls))
	}
}

// TestApproveSurvivesTheClient ends the request during the push.
func TestApproveSurvivesTheClient(t *testing.T) {
	f := newTaskApproval(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.relay.before = cancel
	req := httptest.NewRequest(http.MethodPost, "/api/v1/assistant/approvals/"+f.id.String()+"/approve", nil)
	f.router.ServeHTTP(httptest.NewRecorder(), req.WithContext(auth.ContextWithClaims(ctx, f.writer)))
	if got := f.row().State; got != agent.StateCompleted {
		t.Errorf("run = %s after the client left, want completed", got)
	}
}

func TestDenyAndCancelAWaitingRun(t *testing.T) {
	for name, act := range map[string]func(f *taskApprovalFixture) int{
		"deny": func(f *taskApprovalFixture) int { code, _ := f.decide(f.writer, "deny"); return code },
		"cancel of the task": func(f *taskApprovalFixture) int {
			return f.do(t, f.writer, http.MethodPost, "/pipelines/team-a/tasks/review/runs/"+f.run.String()+"/cancel", nil).Code
		},
		"cancel of the session": func(f *taskApprovalFixture) int {
			return f.do(t, f.writer, http.MethodPost, "/assistant/sessions/"+f.run.String()+"/cancel", nil).Code
		},
	} {
		f := newTaskApproval(t)
		if code := act(f); code/100 != 2 {
			t.Fatalf("%s = %d", name, code)
		}
		if row := f.row(); row.State != agent.StateCancelled || f.hasBundle() || len(f.relay.pulls) != 0 {
			t.Errorf("%s: run = %s, bundle %t, requests %d", name, row.State, f.hasBundle(), len(f.relay.pulls))
		}
		if got := f.types(); got != "approval_requested approval_resolved done" {
			t.Errorf("%s: events = %s", name, got)
		}
	}
}

// TestCancelDuringAGrantedPush leaves the end to the answer of the forge.
func TestCancelDuringAGrantedPush(t *testing.T) {
	f, _, _, _ := newTaskRunFixture(t)
	run := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), nil)
	if ok, err := f.mem.BeginPush(context.Background(), uuid.MustParse(run)); !ok || err != nil {
		t.Fatalf("push = %t, %v", ok, err)
	}
	if rec := f.do(t, f.writer, http.MethodPost, "/pipelines/team-a/tasks/review/runs/"+run+"/cancel", nil); rec.Code != http.StatusAccepted {
		t.Errorf("cancel = %d %s, want 202", rec.Code, rec.Body)
	}
	if row := runRow(t, f, uuid.MustParse(run)); row.State != agent.StateRunning || !row.TaskReport().CancelRequested {
		t.Errorf("run = %s, %+v; want a running run with the request", row.State, row.TaskReport())
	}
}

// TestExpiryDeletesTheBundle runs the function that the sweeper calls.
func TestExpiryDeletesTheBundle(t *testing.T) {
	f := newTaskApproval(t)
	drop := DeleteExpiredBundle(f.deps)
	drop(store.SweptSession{ID: f.run, Kind: agent.KindAssistant})
	if !f.hasBundle() {
		t.Error("the expiry of another kind removed the bundle")
	}
	drop(store.SweptSession{ID: f.run, Kind: agent.KindAgentTask})
	if f.hasBundle() {
		t.Error("the bundle stays after the expiry")
	}
}

// TestApproveFollowUp approves a follow-up. The push names pull request 58, and the record
// takes the new head and keeps the start head.
func TestApproveFollowUp(t *testing.T) {
	f := newTaskFollowUpApproval(t)
	if code, body := f.decide(f.writer, "approve"); code != http.StatusOK {
		t.Fatalf("approve = %d %v", code, body)
	}
	if len(f.relay.pulls) != 1 {
		t.Fatalf("pushes = %d, want 1", len(f.relay.pulls))
	}
	if req := f.relay.pulls[0]; req.Number != 58 || req.OpenedBy != followUpOpenedBy || req.Title != "" || req.Body != "" || req.Bundle == nil || req.Bundle.Head != "head-sha" {
		t.Errorf("request = %+v", req)
	}
	row := f.row()
	if row.State != agent.StateCompleted {
		t.Fatalf("run = %s, want completed", row.State)
	}
	if rec := taskPullRequestRecord(t, row); rec.Head != "head-sha" || rec.StartHead != "head-1" || rec.OpenedBy != followUpOpenedBy || rec.Number != 58 {
		t.Errorf("record = %+v", rec)
	}
}

// TestApproveFollowUpRefused refuses each push that a repeat cannot change. The approval is
// decided, the run ends as failed with the code, and the bundle is gone.
func TestApproveFollowUpRefused(t *testing.T) {
	for _, code := range []string{forgeapi.CodeBranchMoved, forgeapi.CodeBaseChanged, forgeapi.CodeBranchGone, forgeapi.CodePullRequestClosed} {
		t.Run(code, func(t *testing.T) {
			end, text, ok := followup.PushEnd(code)
			if !ok {
				t.Fatalf("PushEnd(%s) is not final", code)
			}
			f := newTaskFollowUpApproval(t)
			f.relay.reply = forgeapi.PullRequestReply{Status: forgeapi.Status{Code: code, Error: "private"}}
			status, body := f.decide(f.writer, "approve")
			if status != http.StatusConflict || body["code"] != code || body["error"] != text {
				t.Fatalf("approve = %d %v, want 409 %s with the text", status, body, code)
			}
			a, err := f.mem.GetApproval(context.Background(), f.id)
			if err != nil || a.State != agent.ApprovalApproved {
				t.Errorf("approval = %+v, %v; want approved", a, err)
			}
			row := f.row()
			if row.State != agent.StateFailed || !strings.Contains(f.errorEvents(), `"code":"`+string(end)+`"`) || f.hasBundle() {
				t.Errorf("run = %s, bundle %t, errors %s; want failed with %s and no bundle", row.State, f.hasBundle(), f.errorEvents(), end)
			}
			if got := f.types(); got != "approval_requested approval_resolved error done" {
				t.Errorf("events = %s", got)
			}
			if again, _ := f.decide(f.writer, "approve"); again != http.StatusConflict || len(f.relay.pulls) != 1 {
				t.Errorf("a second approve = %d with %d pushes, want 409 and 1", again, len(f.relay.pulls))
			}
		})
	}

	// A tenant change and a forge fault leave the approval pending, so a person can decide again.
	for name, tc := range map[string]struct {
		reply  forgeapi.PullRequestReply
		status int
		code   string
	}{
		"tenant changed": {forgeapi.PullRequestReply{Status: forgeapi.Status{Code: forgeapi.CodeTenantChanged}}, http.StatusConflict, forgeapi.CodeTenantChanged},
		"forge failed":   {forgeapi.PullRequestReply{Status: forgeapi.Status{Code: forgeapi.CodeForgeUnreachable, Error: "x"}}, http.StatusBadGateway, forgeapi.CodeForgeUnreachable},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTaskFollowUpApproval(t)
			f.relay.reply = tc.reply
			if status, body := f.decide(f.writer, "approve"); status != tc.status || body["code"] != tc.code {
				t.Fatalf("approve = %d %v, want %d %s", status, body, tc.status, tc.code)
			}
			f.wantPending()
		})
	}
}

// TestApproveFollowUpAfterLostAnswer covers a push that landed while its answer was lost.
// The next approve answers success with the same request. A denial after the lost answer
// keeps the start head in the record.
func TestApproveFollowUpAfterLostAnswer(t *testing.T) {
	t.Run("approve again", func(t *testing.T) {
		f := newTaskFollowUpApproval(t)
		f.relay.err = errors.New("connection lost")
		if status, _ := f.decide(f.writer, "approve"); status != http.StatusBadGateway {
			t.Fatalf("the lost answer = %d, want 502", status)
		}
		f.relay.err = nil
		if status, body := f.decide(f.writer, "approve"); status != http.StatusOK {
			t.Fatalf("the second approve = %d %v", status, body)
		}
		if row := f.row(); row.State != agent.StateCompleted || taskPullRequestRecord(t, row).Head != "head-sha" {
			t.Errorf("run = %s; want completed with the new head", row.State)
		}
		if len(f.relay.pulls) != 2 || !reflect.DeepEqual(f.relay.pulls[0], f.relay.pulls[1]) {
			t.Errorf("pushes = %d; want two equal requests", len(f.relay.pulls))
		}
	})
	t.Run("deny", func(t *testing.T) {
		f := newTaskFollowUpApproval(t)
		f.relay.err = errors.New("connection lost")
		if status, _ := f.decide(f.writer, "approve"); status != http.StatusBadGateway {
			t.Fatalf("the lost answer = %d, want 502", status)
		}
		f.relay.err = nil
		if status, body := f.decide(f.writer, "deny"); status != http.StatusOK {
			t.Fatalf("deny = %d %v", status, body)
		}
		row := f.row()
		if row.State != agent.StateCancelled || taskPullRequestRecord(t, row).Head != "head-1" {
			t.Errorf("run = %s, record head %q; want cancelled with the start head", row.State, taskPullRequestRecord(t, row).Head)
		}
	})
}

// TestApprovalNeedsTheTaskTenant answers the approval of a task run that a build of
// another tenant started. The task is in team-a, and the build is in team-m.
func TestApprovalNeedsTheTaskTenant(t *testing.T) {
	const build = "0198f000-0000-7000-8000-00000000b007"
	fixture := func(t *testing.T, taskRole, buildRole string) (*taskApprovalFixture, *auth.Claims) {
		f := newTaskApprovalFor(t, false, func(s *snapshot.Snapshot) {
			s.Trigger = snapshot.Trigger{Type: "pipeline", Key: "pipeline:team-m:" + build + ":step:1"}
			s.RequestedBy = pipeapi.Actor("team-m", build)
			s.Caller = &snapshot.Caller{Cluster: "core", Tenant: "team-m", RunID: build, StepID: "step", Attempt: 1, Wait: "waited"}
		})
		role := func(name string, verbs ...string) *v1alpha1.VarroaRole {
			return &v1alpha1.VarroaRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.VarroaRoleSpec{
				APIRules: []v1alpha1.APIRule{{Resources: []string{"pipelines"}, Verbs: verbs}},
			}}
		}
		bind := func(role, tenant string) *v1alpha1.VarroaRoleBinding {
			return &v1alpha1.VarroaRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: tenant}, Spec: v1alpha1.VarroaRoleBindingSpec{
				Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "caller"}}, RoleRef: role,
				Scope: &v1alpha1.VarroaRoleBindingScope{Tenants: []v1alpha1.TenantScope{{Name: tenant}}},
			}}
		}
		f.deps.Authorizer = testResolverAndAuthorizer(
			[]*v1alpha1.VarroaRole{role("reader", "read"), role("writer", "read", "write")},
			[]*v1alpha1.VarroaRoleBinding{bind(taskRole, "team-a"), bind(buildRole, "team-m")},
		)
		f.router = NewRouter(f.deps)
		return f, &auth.Claims{Subject: "caller", IssuedAt: time.Now()}
	}

	t.Run("A writer of the build tenant alone cannot answer", func(t *testing.T) {
		f, caller := fixture(t, "reader", "writer")
		// The caller reads the approval, so each refusal comes from the write check.
		if rec := f.do(t, caller, http.MethodGet, "/assistant/approvals?state=pending&session="+f.run.String(), nil); !strings.Contains(rec.Body.String(), f.id.String()) {
			t.Fatalf("the approvals read = %d %s, want the approval", rec.Code, rec.Body)
		}
		for _, verb := range []string{"approve", "deny"} {
			if code, body := f.decide(caller, verb); code != http.StatusNotFound {
				t.Errorf("%s = %d %v, want 404", verb, code, body)
			}
		}
		if len(f.relay.pulls) != 0 {
			t.Errorf("%d requests went to the forge", len(f.relay.pulls))
		}
		f.wantPending()
	})

	t.Run("A writer of the task tenant can answer", func(t *testing.T) {
		for _, verb := range []string{"approve", "deny"} {
			f, caller := fixture(t, "writer", "reader")
			if code, body := f.decide(caller, verb); code != http.StatusOK {
				t.Fatalf("%s = %d %v, want 200", verb, code, body)
			}
			if a, err := f.mem.GetApproval(t.Context(), f.id); err != nil || a.State == agent.ApprovalPending {
				t.Errorf("the approval after %s = %+v, %v, want an answer", verb, a, err)
			}
		}
	})
}
