package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/openapi"
	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/grant"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

type fakeAgentTaskSource struct {
	in       taskaccept.Input
	unsynced bool
}

func (f *fakeAgentTaskSource) Snapshot() taskaccept.Input { return f.in }
func (f *fakeAgentTaskSource) Synced() bool               { return !f.unsynced }

const reviewPrincipal = "agent:ns-a/team-a/tasks/review"

func agentTaskObject(ns, name, tenant string, age int) v1alpha1.AgentTask {
	return v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns, Name: name, UID: types.UID("uid-" + ns + "-" + name),
			CreationTimestamp: metav1.NewTime(time.Unix(1700000000+int64(age), 0)),
		},
		Spec: v1alpha1.AgentTaskSpec{
			TenantRef:  v1alpha1.AgentTaskTenantRef{Name: tenant},
			Image:      "registry.example.com/agent@sha256:" + strings.Repeat("a", 64),
			Command:    []string{"run"},
			Unattended: []string{"pull_request", "run_pipeline"},
			Triggers:   []v1alpha1.AgentTaskTrigger{{Type: "cron", Schedule: "0 1 * * *"}},
			Limits:     &v1alpha1.AgentTaskLimits{Timeout: &metav1.Duration{Duration: time.Hour}},
		},
	}
}

// newAgentTaskFixture is the Tenant agent fixture with the feature on, two
// Tenants, and a task of each acceptance result. The Tenant objects tenants
// give the authorizer its run fence. Nil applies no fence.
func newAgentTaskFixture(t *testing.T, tenants []*v1alpha1.Tenant) (*tenantAgentFixture, *fakeAgentTaskSource) {
	t.Helper()
	f := newTenantAgentFixtureWith(t, tenants)
	object := func(name string, namespaces ...string) v1alpha1.Tenant {
		return v1alpha1.Tenant{
			ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("tenant-uid-" + name)},
			Spec:       v1alpha1.TenantSpec{Namespaces: namespaces, Pipelines: &v1alpha1.TenantPipelinesSpec{}},
		}
	}
	review := agentTaskObject("ns-a", "review", "team-a", 0)
	review.Status = v1alpha1.AgentTaskStatus{
		Conditions: []metav1.Condition{{Type: "Accepted", Status: "True", Reason: "Accepted", LastTransitionTime: metav1.Unix(1700000000, 0)}},
		LastRun:    &v1alpha1.AgentTaskLastRun{ID: "run-1", Trigger: "cron", State: "completed", At: metav1.Unix(1700000000, 0)},
	}
	source := &fakeAgentTaskSource{in: taskaccept.Input{
		MaxPerTenant: 2,
		Tenants:      []v1alpha1.Tenant{object("team-a", "ns-a", "ns-b"), object("team-m", "ns-m")},
		Tasks: []v1alpha1.AgentTask{
			agentTaskObject("ns-a", "third", "team-a", 3), agentTaskObject("ns-b", "triage", "team-a", 2),
			agentTaskObject("ns-a", "triage", "team-a", 1), review,
			agentTaskObject("ns-x", "foreign", "team-a", 0), agentTaskObject("ns-m", "member", "team-m", 0),
		},
	}}
	f.deps.AgentTasks = true
	f.deps.AgentTaskSource = source
	f.deps.RecordStore = &fakeRecordReader{}
	f.router = NewRouter(f.deps)
	return f, source
}

// taskNames returns namespace/name and the acceptance reason of each item.
func taskNames(t *testing.T, body []byte) []string {
	t.Helper()
	var got struct{ Items []AgentTaskView }
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(got.Items))
	for _, i := range got.Items {
		out = append(out, i.Namespace+"/"+i.Name+" "+i.Acceptance.Reason)
	}
	return out
}

// TestAgentTaskRoutesFollowTheFeature proves that no route exists with the
// feature off.
func TestAgentTaskRoutesFollowTheFeature(t *testing.T) {
	f, _ := newAgentTaskFixture(t, nil)
	f.deps.AgentTasks = false
	off := NewRouter(f.deps)
	run := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), nil)
	for _, path := range []string{"/pipelines/team-a/tasks", "/pipelines/team-a/tasks/review", "/pipelines/team-a/tasks/review/runs", reviewRuns + run, "/agents/tasks"} {
		claims := f.reader
		if path == "/agents/tasks" {
			claims = f.ops
		}
		if rec := f.do(t, claims, http.MethodGet, path, nil); rec.Code != http.StatusOK {
			t.Errorf("%s with the feature on = %d: %s", path, rec.Code, rec.Body)
		}
		on := f.router
		f.router = off
		if rec := f.do(t, claims, http.MethodGet, path, nil); rec.Code != http.StatusNotFound {
			t.Errorf("%s with the feature off = %d, want 404", path, rec.Code)
		}
		f.router = on
	}
}

func TestListAgentTasks(t *testing.T) {
	f, _ := newAgentTaskFixture(t, nil)
	rec := f.do(t, f.reader, http.MethodGet, "/pipelines/team-a/tasks", nil)
	want := []string{"ns-a/review ", "ns-a/third OverLimit", "ns-a/triage ", "ns-b/triage NameConflict"}
	if got := taskNames(t, rec.Body.Bytes()); rec.Code != http.StatusOK || !slices.Equal(got, want) {
		t.Fatalf("status = %d, tasks = %q, want %q", rec.Code, got, want)
	}
	first := decodeMap(t, rec)["items"].([]any)[0].(map[string]any)
	status := first["status"].(map[string]any)
	if first["principal"] != reviewPrincipal || len(status["conditions"].([]any)) != 1 || status["lastRun"].(map[string]any)["id"] != "run-1" {
		t.Errorf("item = %v, want the principal, the conditions, and the last run", first)
	}
	rec = f.do(t, f.reader, http.MethodGet, "/pipelines/team-a/tasks?namespace=ns-b", nil)
	if got := taskNames(t, rec.Body.Bytes()); !slices.Equal(got, []string{"ns-b/triage NameConflict"}) {
		t.Errorf("tasks of ns-b = %q", got)
	}
}

// TestAgentTaskRoutesRefusals proves that a caller with no grant gets the answer
// of a Tenant that does not exist, and that each absent source answers 503.
func TestAgentTaskRoutesRefusals(t *testing.T) {
	f, source := newAgentTaskFixture(t, nil)
	run := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), nil)
	paths := []string{"/pipelines/%/tasks", "/pipelines/%/tasks/review", "/pipelines/%/tasks/review/runs", "/pipelines/%/tasks/review/runs/" + run}
	get := func(claims *auth.Claims, path, tenant string) (int, string) {
		rec := f.do(t, claims, http.MethodGet, strings.Replace(path, "%", tenant, 1), nil)
		return rec.Code, rec.Body.String()
	}
	for _, path := range paths {
		code, body := get(f.stranger, path, "team-a")
		if wantCode, wantBody := get(f.stranger, path, "absent"); code != http.StatusNotFound || code != wantCode || body != wantBody {
			t.Errorf("%s = %d %s, want the answer of an absent tenant, %d %s", path, code, body, wantCode, wantBody)
		}
	}
	for _, claims := range []*auth.Claims{f.reader, f.writer, f.stranger} {
		if rec := f.do(t, claims, http.MethodGet, "/agents/tasks", nil); rec.Code != http.StatusForbidden {
			t.Errorf("/agents/tasks for %s = %d, want 403", claims.Subject, rec.Code)
		}
	}
	for name, broken := range map[string]func(){
		"record store": func() { f.deps.RecordStore = nil },
		"assistant":    func() { f.deps.Assistant = nil },
		"cache":        func() { f.deps.AgentTaskSource = nil },
		"cache sync":   func() { source.unsynced = true },
	} {
		saved := *f.deps
		broken()
		for _, path := range paths {
			if code, body := get(f.reader, path, "team-a"); code != http.StatusServiceUnavailable {
				t.Errorf("%s without the %s = %d %s, want 503", path, name, code, body)
			}
		}
		*f.deps = saved
		source.unsynced = false
	}
}

func TestGetAgentTaskSelectsOne(t *testing.T) {
	f, _ := newAgentTaskFixture(t, nil)
	for _, tc := range []struct {
		path string
		want int
		text string
	}{
		{"/pipelines/team-a/tasks/review", 200, `"accepted":true`},
		{"/pipelines/team-a/tasks/third", 200, `"reason":"OverLimit"`},
		{"/pipelines/team-a/tasks/triage", 409, "ns-a, ns-b"},
		{"/pipelines/team-a/tasks/triage/runs", 409, "ns-a, ns-b"},
		{"/pipelines/team-a/tasks/triage?namespace=ns-b", 200, `"reason":"NameConflict"`},
		{"/pipelines/team-a/tasks/triage/runs?namespace=ns-b", 200, `"items":[]`},
		{"/pipelines/team-a/tasks/review?namespace=ns-b", 404, "agent task not found"},
		{"/pipelines/team-a/tasks/member", 404, "agent task not found"},
		{"/pipelines/team-a/tasks/foreign", 404, "agent task not found"},
		{"/pipelines/team-a/tasks/member/runs", 404, "agent task not found"},
	} {
		rec := f.do(t, f.reader, http.MethodGet, tc.path, nil)
		if rec.Code != tc.want || !strings.Contains(rec.Body.String(), tc.text) {
			t.Errorf("%s = %d %s, want %d with %q", tc.path, rec.Code, rec.Body, tc.want, tc.text)
		}
	}
}

// taskRunContext is the part of a run snapshot that the routes read.
func taskRunContext(tenantUID string) map[string]any {
	return map[string]any{"tenantUID": tenantUID, "task": map[string]any{"namespace": "ns-a", "name": "review"}}
}

// addTaskRun stores one run of principal.
func addTaskRun(t *testing.T, f *tenantAgentFixture, kind agent.SessionKind, principal string, at time.Time, edit func(*agent.Session)) string {
	t.Helper()
	sess := agent.Session{
		Kind: kind, Principal: principal, Tenant: "team-a", Cluster: "core", Trigger: "cron",
		KeySource: agent.KeySourceTenant, DataSharing: agent.DataMetadata, State: agent.StateRunning, LeaseOwner: "a", StartedAt: at,
	}
	if kind == agent.KindAgentTask {
		sess.Context = taskRunContext("tenant-uid-team-a")
	}
	if edit != nil {
		edit(&sess)
	}
	created, _, err := f.mem.CreateSession(context.Background(), sess, nil)
	if err != nil {
		t.Fatal(err)
	}
	return created.ID.String()
}

func TestListAgentTaskRuns(t *testing.T) {
	f, _ := newAgentTaskFixture(t, nil)
	at := time.Unix(1700000000, 0).UTC()
	exit := 3
	failed := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, at, func(s *agent.Session) { s.ExitCode, s.ReportedAt = &exit, &at })
	failure, err := agent.NewEvent(agent.EventError, agent.ErrorPayload{Code: agent.CodeExitNonzero, Message: "m"})
	if err != nil {
		t.Fatal(err)
	}
	page, err := f.mem.ListSessions(context.Background(), store.SessionQuery{Principal: reviewPrincipal})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.mem.EndSession(context.Background(), page.Items[0].ID, store.EndInput{
		From: []agent.SessionState{agent.StateRunning}, State: agent.StateFailed, Events: []agent.EventInput{failure},
	}); err != nil {
		t.Fatal(err)
	}
	skipped := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, at.Add(time.Minute), func(s *agent.Session) {
		s.State, s.SkipReason, s.LeaseOwner, s.Trigger = agent.StateSkipped, agent.SkipConcurrency, "", "manual"
	})
	addTaskRun(t, f, agent.KindAgentTask, "agent:ns-a/team-a/tasks/other", at, nil)
	addTaskRun(t, f, agent.KindTenantAgent, tenantAgentPrincipal, at, nil)

	const path = "/pipelines/team-a/tasks/review/runs"
	var first, second AgentTaskRunPage
	decodeBody(t, f.do(t, f.reader, http.MethodGet, path+"?limit=1", nil), &first)
	if len(first.Items) != 1 || first.NextCursor == "" {
		t.Fatalf("first page = %+v, want one run and a cursor", first)
	}
	if r := first.Items[0]; r.ID != skipped || r.State != "skipped" || r.Trigger != "manual" || r.SkipReason == nil || *r.SkipReason != "concurrency" || r.ErrorCode != nil || r.ExitCode != nil {
		t.Errorf("newest run = %+v, want the skipped run", r)
	}
	decodeBody(t, f.do(t, f.reader, http.MethodGet, path+"?limit=1&cursor="+first.NextCursor, nil), &second)
	if len(second.Items) != 1 || second.NextCursor != "" {
		t.Fatalf("second page = %+v, want the last run", second)
	}
	if r := second.Items[0]; r.ID != failed || r.State != "failed" || r.ErrorCode == nil || *r.ErrorCode != "exit_nonzero" || r.ExitCode == nil || *r.ExitCode != 3 || r.ReportedAt == nil || r.EndedAt == nil || r.SkipReason != nil {
		t.Errorf("oldest run = %+v, want the failed run", r)
	}
	for _, q := range []string{"?limit=0", "?limit=201", "?limit=x", "?cursor=bad"} {
		if rec := f.do(t, f.reader, http.MethodGet, path+q, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", q, rec.Code)
		}
	}
}

// TestListAgentTaskRunsPullRequest keeps the runs of one pull request. The filter keeps
// the skipped runs of that number, and it hides a run of an earlier Tenant object. A value
// that is not a number of 1 or more answers 400.
func TestListAgentTaskRunsPullRequest(t *testing.T) {
	f, _ := newAgentTaskFixture(t, nil)
	at := time.Unix(1700000000, 0).UTC()
	number := func(n int) *int { return &n }
	older := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, at, func(s *agent.Session) { s.PullRequest = number(58) })
	addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, at.Add(time.Minute), func(s *agent.Session) { s.PullRequest = number(61) })
	skipped := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, at.Add(2*time.Minute), func(s *agent.Session) {
		s.State, s.SkipReason, s.LeaseOwner, s.Trigger, s.PullRequest = agent.StateSkipped, agent.SkipFollowUpLimit, "", "manual", number(58)
	})
	addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, at.Add(3*time.Minute), func(s *agent.Session) {
		s.PullRequest = number(58)
		s.Context = taskRunContext("tenant-uid-old")
	})

	const path = "/pipelines/team-a/tasks/review/runs"
	var page AgentTaskRunPage
	decodeBody(t, f.do(t, f.reader, http.MethodGet, path+"?pullRequest=58", nil), &page)
	if len(page.Items) != 2 || page.Items[0].ID != skipped || page.Items[1].ID != older {
		t.Fatalf("runs of 58 = %+v, want the skipped run then the first run", page.Items)
	}
	for _, r := range page.Items {
		if r.PullRequestNumber != 58 {
			t.Errorf("run %s: pullRequestNumber = %d, want 58", r.ID, r.PullRequestNumber)
		}
	}
	for _, q := range []string{"", "0", "-1", "x", "99999999999"} {
		if rec := f.do(t, f.reader, http.MethodGet, path+"?pullRequest="+q, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("pullRequest=%s = %d, want 400", q, rec.Code)
		}
	}
}

// TestListAgentTaskRunsWaitReason checks that a run names its wait for a worker
// only until its sandbox starts or the run ends.
func TestListAgentTaskRunsWaitReason(t *testing.T) {
	f, _ := newAgentTaskFixture(t, nil)
	ctx, at := context.Background(), time.Unix(1700000000, 0).UTC()
	ids := map[string]uuid.UUID{}
	for i, name := range []string{"new", "waits", "started", "ended"} {
		id := uuid.MustParse(addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, at.Add(time.Duration(i)*time.Minute), func(s *agent.Session) { s.LeaseOwner = "pod-a" }))
		ids[name] = id
		if name == "new" {
			continue
		}
		if _, err := f.mem.MarkOnce(ctx, id, agent.ReportWaiting); err != nil {
			t.Fatal(err)
		}
	}
	if marked, _, err := f.mem.MarkTaskStarted(ctx, ids["started"], "pod-a", ""); err != nil || !marked {
		t.Fatalf("MarkTaskStarted = %t, %v", marked, err)
	}
	if _, err := f.mem.EndSession(ctx, ids["ended"], store.EndInput{From: []agent.SessionState{agent.StateRunning}, State: agent.StateCancelled}); err != nil {
		t.Fatal(err)
	}
	var page AgentTaskRunPage
	decodeBody(t, f.do(t, f.reader, http.MethodGet, "/pipelines/team-a/tasks/review/runs", nil), &page)
	if len(page.Items) != len(ids) {
		t.Fatalf("runs = %d, want %d", len(page.Items), len(ids))
	}
	for _, r := range page.Items {
		want := ""
		if r.ID == ids["waits"].String() {
			want = "no_worker"
		}
		if got := r.WaitReason; (got == nil) != (want == "") || got != nil && *got != want {
			t.Errorf("run %s in the state %s: waitReason = %v, want %q", r.ID, r.State, got, want)
		}
	}
}

// TestListAgentTaskRunsFence hides a run that is older than the Tenant object
// from each caller, a caller with a cluster-wide grant included.
func TestListAgentTaskRunsFence(t *testing.T) {
	created := time.Unix(1700000000, 0)
	f, _ := newAgentTaskFixture(t, []*v1alpha1.Tenant{{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a", CreationTimestamp: metav1.NewTime(created)},
		Spec:       v1alpha1.TenantSpec{Namespaces: []string{"ns-a"}, Pipelines: &v1alpha1.TenantPipelinesSpec{}},
	}})
	addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, created.Add(-time.Hour), func(s *agent.Session) {
		s.Context = taskRunContext("tenant-uid-old")
	})
	now := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, created.Add(time.Hour), nil)
	for _, tc := range []struct {
		claims *auth.Claims
		want   []string
	}{{f.reader, []string{now}}, {f.auditor, []string{now}}} {
		var page AgentTaskRunPage
		decodeBody(t, f.do(t, tc.claims, http.MethodGet, "/pipelines/team-a/tasks/review/runs", nil), &page)
		got := make([]string, 0, len(page.Items))
		for _, r := range page.Items {
			got = append(got, r.ID)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("runs for %s = %q, want %q", tc.claims.Subject, got, tc.want)
		}
	}
}

// TestAgentTaskRunOfAnEarlierTenant covers a run that started in the second in
// which a new Tenant object of the same name was created. The time fence passes
// it, and the UID hides it from each caller.
func TestAgentTaskRunOfAnEarlierTenant(t *testing.T) {
	created := time.Unix(1700000000, 0)
	f, _ := newAgentTaskFixture(t, []*v1alpha1.Tenant{{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a", CreationTimestamp: metav1.NewTime(created)},
		Spec:       v1alpha1.TenantSpec{Namespaces: []string{"ns-a"}, Pipelines: &v1alpha1.TenantPipelinesSpec{}},
	}})
	old := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, created.Add(time.Millisecond), func(s *agent.Session) {
		s.Context = taskRunContext("tenant-uid-old")
	})
	for _, claims := range []*auth.Claims{f.writer, f.auditor} {
		var page AgentTaskRunPage
		decodeBody(t, f.do(t, claims, http.MethodGet, "/pipelines/team-a/tasks/review/runs", nil), &page)
		if len(page.Items) != 0 {
			t.Errorf("runs for %s = %+v, want none", claims.Subject, page.Items)
		}
		for _, path := range []string{"/assistant/sessions/" + old, reviewRuns + old} {
			if rec := f.do(t, claims, http.MethodGet, path, nil); rec.Code != http.StatusNotFound {
				t.Errorf("%s for %s = %d, want 404", path, claims.Subject, rec.Code)
			}
		}
	}
	for _, path := range []string{"/pipelines/team-a/tasks/review/runs/" + old + "/cancel", "/assistant/sessions/" + old + "/cancel"} {
		if rec := f.do(t, f.writer, http.MethodPost, path, nil); rec.Code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", path, rec.Code)
		}
	}
}

// TestListAllAgentTasks shows each task, also one in a namespace that its Tenant
// does not own, with its request, its grant, and the hash that a grant names.
func TestListAllAgentTasks(t *testing.T) {
	f, source := newAgentTaskFixture(t, nil)
	review := &source.in.Tasks[3]
	hash := grant.Hash(&review.Spec, "tenant-uid-team-a")
	if err := f.mem.PutAgentTaskUnattended(context.Background(), grant.Key(review), &agent.TaskGrant{
		Tools: []string{"pull_request"}, UID: string(review.UID), Hash: hash,
	}, "ops"); err != nil {
		t.Fatal(err)
	}
	rec := f.do(t, f.ops, http.MethodGet, "/agents/tasks", nil)
	want := []string{"ns-a/review ", "ns-a/third OverLimit", "ns-a/triage ", "ns-b/triage NameConflict", "ns-m/member ", "ns-x/foreign NamespaceNotOwned"}
	if got := taskNames(t, rec.Body.Bytes()); rec.Code != http.StatusOK || !slices.Equal(got, want) {
		t.Fatalf("status = %d, tasks = %q, want %q", rec.Code, got, want)
	}
	var got struct{ Items []AgentTaskView }
	decodeBody(t, rec, &got)
	u := got.Items[0].Unattended
	if got.Items[0].SpecHash != hash || u.Reason != "PartiallyGranted" || !slices.Equal(u.Granted, []string{"pull_request"}) || len(u.Requested) != 2 {
		t.Errorf("review = %+v with hash %s, want a partial grant", u, got.Items[0].SpecHash)
	}
	if u := got.Items[1].Unattended; u.Reason != "NotGranted" || u.Granted == nil || len(u.Granted) != 0 {
		t.Errorf("third = %+v, want an empty grant list", u)
	}
}

// TestAgentTaskGrantOfADeletedTenant covers a Tenant that is deleted and created
// again under the same name: the task is accepted, and its grant has no effect.
func TestAgentTaskGrantOfADeletedTenant(t *testing.T) {
	f, source := newAgentTaskFixture(t, nil)
	review := &source.in.Tasks[3]
	old := grant.Hash(&review.Spec, source.in.Tenants[0].UID)
	if err := f.mem.PutAgentTaskUnattended(context.Background(), grant.Key(review), &agent.TaskGrant{
		Tools: []string{"pull_request", "run_pipeline"}, UID: string(review.UID), Hash: old,
	}, "ops"); err != nil {
		t.Fatal(err)
	}
	read := func() AgentTaskView {
		t.Helper()
		var v AgentTaskView
		decodeBody(t, f.do(t, f.reader, http.MethodGet, "/pipelines/team-a/tasks/review", nil), &v)
		return v
	}
	if v := read(); v.SpecHash != old || v.Unattended.Reason != "Granted" {
		t.Fatalf("before: hash = %s, unattended = %+v", v.SpecHash, v.Unattended)
	}
	source.in.Tenants[0].UID = "tenant-uid-new"
	if v := read(); !v.Acceptance.Accepted || v.SpecHash == old || v.Unattended.Reason != "SpecChanged" || len(v.Unattended.Granted) != 0 {
		t.Errorf("after: accepted = %v, hash = %s, unattended = %+v", v.Acceptance.Accepted, v.SpecHash, v.Unattended)
	}
}

// TestAgentTaskAnswersMatchTheContract checks the 200 bodies against the schemas.
// TestFollowUpViews checks the view of the cause of a run. A first run has none. A
// follow-up has its round, and its head when it pushed. A skipped run has no round and no head.
func TestFollowUpViews(t *testing.T) {
	cases := []struct {
		name  string
		snap  snapshot.Snapshot
		round *int
		head  string
		want  bool
	}{
		{"a first run", snapshot.Snapshot{}, nil, "", false},
		{"a follow-up that pushed", snapshot.Snapshot{Cause: agent.CauseRequest, PullRequest: &agent.PullRequest{Round: 0, StartHead: "head-1", Head: "head-2"}}, &[]int{0}[0], "head-2", true},
		{"a follow-up that pushed nothing", snapshot.Snapshot{Cause: agent.CauseRequest, PullRequest: &agent.PullRequest{Round: 1, StartHead: "head-1", Head: "head-1"}}, &[]int{1}[0], "", true},
		{"a skipped follow-up", snapshot.Snapshot{Cause: agent.CauseRequest}, nil, "", true},
		{"an update that pushed", snapshot.Snapshot{Cause: agent.CauseUpdate, PullRequest: &agent.PullRequest{Round: 0, StartHead: "head-1", Head: "head-2"}}, &[]int{0}[0], "head-2", true},
		{"a conflict that pushed", snapshot.Snapshot{Cause: agent.CauseConflict, PullRequest: &agent.PullRequest{Round: 0, StartHead: "head-1", Head: "head-2"}}, &[]int{0}[0], "head-2", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := followUpView(c.snap)
			if (got != nil) != c.want {
				t.Fatalf("view = %+v, want present %t", got, c.want)
			}
			if got == nil {
				return
			}
			if got.Cause != c.snap.Cause || got.Head != c.head || (got.Round == nil) != (c.round == nil) || got.Round != nil && *got.Round != *c.round {
				t.Errorf("view = cause %q, round %v, head %q; want round %v, head %q", got.Cause, got.Round, got.Head, c.round, c.head)
			}
		})
	}
}

func TestAgentTaskAnswersMatchTheContract(t *testing.T) {
	doc, err := (&openapi3.Loader{IsExternalRefsAllowed: false}).LoadFromData(openapi.SpecJSON)
	if err != nil {
		t.Fatal(err)
	}
	f, source := newAgentTaskFixture(t, nil)
	for i := range source.in.Tasks {
		if source.in.Tasks[i].Name == "review" {
			source.in.Tasks[i].Spec.Outputs.PullRequest = &v1alpha1.AgentTaskPullRequest{
				FollowUps: &v1alpha1.AgentTaskFollowUps{Causes: []string{agent.CauseBuildFailed, agent.CauseChangesRequested, agent.CauseConflict}},
			}
		}
	}
	addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), func(s *agent.Session) {
		n := 58
		s.PullRequest = &n
	})
	addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), func(s *agent.Session) {
		s.Context["trigger"] = map[string]any{"type": "manual", "key": "manual:0198f000-0000-7000-8000-000000000001"}
	})
	run := addTaskRunEvents(t, f, func(s *agent.Session) { s.Context["inputs"] = map[string]any{"path": "docs"} },
		taskEvent(t, agent.EventOutput, agent.OutputPayload{Stream: "stdout", Text: "x\n"}),
		taskEvent(t, agent.EventResult, agent.ResultPayload{Result: map[string]any{"a": 1}}),
		taskEvent(t, agent.EventError, agent.ErrorPayload{Code: agent.CodeExitNonzero, Message: "m"}))
	// An update that pushed, so the contract holds the cause update.
	updated := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), func(s *agent.Session) {
		n := 58
		s.PullRequest, s.State = &n, agent.StateCompleted
		s.Context["cause"] = agent.CauseUpdate
		s.Context[agent.CtxPullRequest] = map[string]any{
			"repository": "https://git.example.org/acme/app", "number": 58, "url": "https://git.example.org/acme/app/pulls/58",
			"branch": "varroa/review/abc123", "base": "main", "opened_by": "run", "head": "head-3", "start_head": "head-2",
			"target_head": "target-2", "round": 1,
		}
	})
	// One follow-up that pushed, one that pushed nothing, and one that was skipped.
	pushed := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), func(s *agent.Session) {
		n := 58
		s.PullRequest, s.State = &n, agent.StateCompleted
		s.Context["cause"] = agent.CauseRequest
		s.Context[agent.CtxPullRequest] = map[string]any{
			"repository": "https://git.example.org/acme/app", "number": 58, "url": "https://git.example.org/acme/app/pulls/58",
			"branch": "varroa/review/abc123", "base": "main", "opened_by": "run", "head": "head-2", "start_head": "head-1",
			"target_head": "target-1", "round": 0,
		}
	})
	addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), func(s *agent.Session) {
		s.Context["cause"] = agent.CauseRequest
		s.State, s.SkipReason = agent.StateSkipped, agent.SkipNotOwnPullRequest
	})
	// A follow-up of a failed build names its trigger and its cause.
	built := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), func(s *agent.Session) {
		n := 58
		s.PullRequest, s.State = &n, agent.StateCompleted
		s.Context["cause"] = agent.CauseBuildFailed
		s.Context["trigger"] = map[string]any{"type": "follow_up", "key": "follow-up:uid-ns-a-review:58:head-1:build_failed"}
	})
	// A follow-up of a review that requests changes names its cause.
	reviewed := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), func(s *agent.Session) {
		n := 58
		s.PullRequest, s.State = &n, agent.StateCompleted
		s.Context["cause"] = agent.CauseChangesRequested
		s.Context["trigger"] = map[string]any{"type": "follow_up", "key": "follow-up:uid-ns-a-review:58:head-1:changes_requested:d-1"}
		s.Context["followUpEvent"] = map[string]any{"review": map[string]any{"author": "bob", "body": "text"}}
	})
	// A follow-up of a conflict with the target branch names its cause and its round 1.
	conflicted := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), func(s *agent.Session) {
		n := 58
		s.PullRequest, s.State = &n, agent.StateCompleted
		s.Context["cause"] = agent.CauseConflict
		s.Context["trigger"] = map[string]any{"type": "follow_up", "key": "follow-up:uid-ns-a-review:58:head-1:conflict:target-2"}
		s.Context[agent.CtxPullRequest] = map[string]any{
			"repository": "https://git.example.org/acme/app", "number": 58, "url": "https://git.example.org/acme/app/pulls/58",
			"branch": "varroa/review/abc123", "base": "main", "opened_by": "run", "head": "head-2", "start_head": "head-1",
			"target_head": "target-2", "round": 1,
		}
	})
	for path, schema := range map[string]string{
		"/pipelines/team-a/tasks":             "AgentTaskList",
		"/pipelines/team-a/tasks/review":      "AgentTask",
		"/pipelines/team-a/tasks/review/runs": "AgentTaskRunList",
		reviewRuns + run:                      "AgentTaskRunDetail",
		reviewRuns + pushed:                   "AgentTaskRunDetail",
		reviewRuns + updated:                  "AgentTaskRunDetail",
		reviewRuns + built:                    "AgentTaskRunDetail",
		reviewRuns + reviewed:                 "AgentTaskRunDetail",
		reviewRuns + conflicted:               "AgentTaskRunDetail",
	} {
		var body any
		decodeBody(t, f.do(t, f.reader, http.MethodGet, path, nil), &body)
		ref := doc.Components.Schemas["components_schemas_"+schema]
		if ref == nil {
			t.Fatalf("no schema %s", schema)
		}
		if err := ref.Value.VisitJSON(body, openapi3.MultiErrors()); err != nil {
			var se *openapi3.SchemaError
			errors.As(err, &se)
			t.Errorf("%s does not match %s: %v", path, schema, err)
		}
	}
}

// TestAgentTaskReads_NeedAPipelinesTenant proves that a task read answers for the
// pipelines Tenant itself. A name that resolves only to Controllers answers the 404
// of a Tenant that does not exist, and so does a caller with no tenant grant.
func TestAgentTaskReads_NeedAPipelinesTenant(t *testing.T) {
	paths := []string{"/pipelines/team-a/tasks", "/pipelines/team-a/tasks/review", "/pipelines/team-a/tasks/review/runs"}
	notFound := func(t *testing.T, f *tenantAgentFixture, claims *auth.Claims) {
		t.Helper()
		for _, path := range paths {
			if rec := f.do(t, claims, http.MethodGet, path, nil); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "tenant not found") {
				t.Errorf("%s = %d %s, want 404 tenant not found", path, rec.Code, rec.Body)
			}
		}
	}
	for _, controller := range []string{"svc-a", "team-a"} {
		t.Run("a Tenant with no pipelines and the Controller "+controller, func(t *testing.T) {
			f, outsider, _ := resolverFixture(t, unplacedTenantObject("team-a", "ns-a", "ns-b"), controller)
			source := f.deps.AgentTaskSource.(*fakeAgentTaskSource)
			source.in.Tenants[0].Spec.Pipelines = nil
			if v := taskaccept.Decide(source.in)[types.NamespacedName{Namespace: "ns-a", Name: "review"}]; v.Accepted {
				t.Fatal("the task of a Tenant with no pipelines is accepted")
			}
			notFound(t, f, outsider)
		})
	}
	t.Run("a pipelines Tenant", func(t *testing.T) {
		f, outsider, member := awaitingFixture(t)
		notFound(t, f, outsider)
		for _, path := range paths {
			if rec := f.do(t, member, http.MethodGet, path, nil); rec.Code != http.StatusOK {
				t.Errorf("%s of a member = %d %s, want 200", path, rec.Code, rec.Body)
			}
		}
		f.deps.AgentTaskSource.(*fakeAgentTaskSource).unsynced = true
		notFound(t, f, outsider)
		for _, path := range paths {
			if rec := f.do(t, member, http.MethodGet, path, nil); rec.Code != http.StatusServiceUnavailable {
				t.Errorf("%s of a member with no synced cache = %d %s, want 503", path, rec.Code, rec.Body)
			}
		}
	})
}

// TestTenantExistsForTheAssistant reads the lookup that each assistant session gets.
func TestTenantExistsForTheAssistant(t *testing.T) {
	deps := &Dependencies{}
	lookup := assistantTenantLookup{s: &Server{deps: deps}}
	if lookup.TenantExists("team-a") {
		t.Error("a tenant exists with no cache")
	}
	source := &fakeAgentTaskSource{in: taskaccept.Input{Tenants: []v1alpha1.Tenant{{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}}}}}
	deps.AgentTaskSource = source
	for name, want := range map[string]bool{"team-a": true, "gone": false, "": false} {
		if got := lookup.TenantExists(name); got != want {
			t.Errorf("%q exists = %v, want %v", name, got, want)
		}
	}
	source.unsynced = true
	if lookup.TenantExists("team-a") {
		t.Error("a tenant exists while the cache is not complete")
	}
}
