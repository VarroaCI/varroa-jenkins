package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/approval"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// The build that starts the task run of the tests is of the tenant payments. The auditor
// reads it, and the reader of team-a does not. Each value is in no other field.
const (
	callerBuild  = "0198f000-0000-7000-8000-00000000d00d"
	callerJob    = "payments/hidden-deploy"
	callerRef    = "refs/heads/hidden-branch"
	callerCommit = "c0ffee0000000000000000000000000000c0ffee"
	callerStep   = "hidden-step"
	callerActor  = "run:payments/" + callerBuild
)

// startedContext is the context of a task run that the build started, with each stored
// form of its name.
func startedContext(t *testing.T) map[string]any {
	t.Helper()
	values, err := snapshot.Snapshot{
		Task:   snapshot.Task{Namespace: "ns-a", Name: "review", UID: "task-uid", Generation: 3},
		Tenant: "team-a", TenantUID: "tenant-uid-team-a", Cluster: "core",
		Trigger: snapshot.Trigger{Type: "pipeline", Key: "pipeline:payments:" + callerBuild + ":" + callerStep + ":1"},
		Inputs:  map[string]any{"path": "docs"}, RequestedBy: callerActor, BaseCommit: callerCommit,
		Workspace: &v1alpha1.AgentTaskWorkspace{Repository: "https://git.example.org/acme/app", Ref: "main"},
		Caller:    &snapshot.Caller{Cluster: "core", Tenant: "payments", RunID: callerBuild, StepID: callerStep, Attempt: 1, Wait: "waited"},
		Build:     &snapshot.BuildRevision{Ref: callerRef, Commit: callerCommit},
	}.Context()
	if err != nil {
		t.Fatal(err)
	}
	return values
}

// addCallerBuild stores the build in the record store of f.
func (f *linkedFixture) addCallerBuild() {
	number := int64(41)
	f.store.runs[callerBuild] = recordstore.Run{
		RunID: callerBuild, Cluster: "core", Namespace: "varroa-system", Cell: "cell-0", Tenant: "payments", JobPath: callerJob,
		Status: recordstore.StatusRunning, BuildNumber: &number, CreatedAt: linkedCreated.Add(time.Hour),
	}
}

// addStartedRun stores a task run that the build started. cancelledBy is empty for a
// running one.
func (f *linkedFixture) addStartedRun(t *testing.T, cancelledBy string) string {
	t.Helper()
	return addTaskRunEvents(t, f.tenantAgentFixture, func(s *agent.Session) {
		s.Trigger, s.Context = "pipeline", startedContext(t)
		if cancelledBy != "" {
			ended := time.Now()
			s.State, s.LeaseOwner, s.EndedAt = agent.StateCancelled, "", &ended
			s.Context[agent.CtxReport] = map[string]any{agent.ReportCancelledBy: cancelledBy, agent.ReportWaiting: false}
		}
	})
}

// startedViews reads the run by each response that holds startedBy.
func (f *linkedFixture) startedViews(t *testing.T, claims *auth.Claims, id string) map[string]map[string]any {
	t.Helper()
	item := func(path string) map[string]any {
		for _, e := range decodeMap(t, f.do(t, claims, http.MethodGet, path, nil))["items"].([]any) {
			if e := e.(map[string]any); e["id"] == id {
				return e
			}
		}
		t.Fatalf("%s holds no run %s", path, id)
		return nil
	}
	session, _ := decodeMap(t, f.do(t, claims, http.MethodGet, "/assistant/sessions/"+id, nil))["session"].(map[string]any)
	return map[string]map[string]any{
		"the run list":       item(strings.TrimSuffix(reviewRuns, "/")),
		"the run detail":     decodeMap(t, f.do(t, claims, http.MethodGet, reviewRuns+id, nil)),
		"the session detail": session,
	}
}

func TestStartedBy(t *testing.T) {
	link := map[string]any{
		"tenant": "payments", "job": callerJob, "runId": callerBuild, "buildNumber": float64(41), "ref": callerRef, "commit": callerCommit,
		"url": "https://varroa.example.org" + DashboardRunPath("payments", callerJob, callerBuild),
	}
	alone := map[string]any{"tenant": "payments"}

	t.Run("A reader of the build gets the link", func(t *testing.T) {
		f := newLinkedFixture(t)
		f.addCallerBuild()
		for name, view := range f.startedViews(t, f.auditor, f.addStartedRun(t, "")) {
			if !reflect.DeepEqual(view["startedBy"], link) {
				t.Errorf("%s: startedBy = %v, want %v", name, view["startedBy"], link)
			}
		}
	})

	t.Run("A reader who cannot read the build", func(t *testing.T) {
		f := newLinkedFixture(t)
		f.addCallerBuild()
		for name, view := range f.startedViews(t, f.reader, f.addStartedRun(t, "")) {
			if !reflect.DeepEqual(view["startedBy"], alone) {
				t.Errorf("%s: startedBy = %v, want the tenant alone", name, view["startedBy"])
			}
		}
	})

	t.Run("A build that the record store does not hold", func(t *testing.T) {
		f := newLinkedFixture(t)
		for name, view := range f.startedViews(t, f.auditor, f.addStartedRun(t, "")) {
			if !reflect.DeepEqual(view["startedBy"], alone) {
				t.Errorf("%s: startedBy = %v, want the tenant alone", name, view["startedBy"])
			}
		}
	})

	t.Run("A caller of another tenant than its build", func(t *testing.T) {
		f := newLinkedFixture(t)
		f.addCallerBuild()
		build := f.store.runs[callerBuild]
		build.Tenant, build.JobPath = "team-a", "team-a/build"
		f.store.runs[callerBuild] = build
		for name, view := range f.startedViews(t, f.auditor, f.addStartedRun(t, "")) {
			if !reflect.DeepEqual(view["startedBy"], alone) {
				t.Errorf("%s: startedBy = %v, want the tenant alone", name, view["startedBy"])
			}
		}
	})

	t.Run("A run that a person started", func(t *testing.T) {
		f := newLinkedFixture(t)
		id := addTaskRunEvents(t, f.tenantAgentFixture, func(s *agent.Session) {
			s.Context["requestedBy"] = "bob"
			s.Context[agent.CtxReport] = map[string]any{agent.ReportCancelledBy: "alice"}
		})
		views := f.startedViews(t, f.reader, id)
		for name, view := range views {
			if v, ok := view["startedBy"]; ok {
				t.Errorf("%s: startedBy = %v, want no field", name, v)
			}
			if view["cancelledBy"] != "alice" {
				t.Errorf("%s: cancelledBy = %v, want the person", name, view["cancelledBy"])
			}
		}
		if by := views["the session detail"]["context"].(map[string]any)["requestedBy"]; by != "bob" {
			t.Errorf("requestedBy = %v, want the bytes of the stored name", by)
		}
	})

	t.Run("The canceller is the build", func(t *testing.T) {
		f := newLinkedFixture(t)
		f.addCallerBuild()
		id := f.addStartedRun(t, callerActor)
		for name, view := range f.startedViews(t, f.auditor, id) {
			if !reflect.DeepEqual(view["cancelledBy"], link) {
				t.Errorf("%s: cancelledBy = %v, want %v", name, view["cancelledBy"], link)
			}
		}
		for name, view := range f.startedViews(t, f.reader, id) {
			if view["cancelledBy"] != "run:payments" {
				t.Errorf("%s: cancelledBy = %v, want run:payments", name, view["cancelledBy"])
			}
		}
	})

	t.Run("A denial names who denied", func(t *testing.T) {
		f := newLinkedFixture(t)
		f.addCallerBuild()
		for by, want := range map[string][2]any{"alice": {"alice", "alice"}, callerActor: {"run:payments", link}} {
			run, id := f.addWaitingRun(t, "")
			sess, err := f.mem.GetSession(t.Context(), run)
			if err != nil {
				t.Fatal(err)
			}
			if _, conflict, err := approval.Deny(t.Context(), f.mem, sess, id, by, ""); err != nil || conflict {
				t.Fatalf("deny = %v, %v", conflict, err)
			}
			for i, claims := range []*auth.Claims{f.reader, f.auditor} {
				for name, view := range f.startedViews(t, claims, run.String()) {
					if !reflect.DeepEqual(view["cancelledBy"], want[i]) {
						t.Errorf("%s for %s: cancelledBy = %v, want %v", name, claims.Subject, view["cancelledBy"], want[i])
					}
				}
			}
		}
	})

	t.Run("A list reads the denials with one lookup", func(t *testing.T) {
		f := newLinkedFixture(t)
		counted := &countDenials{Store: f.rt.Store}
		f.rt.Store = counted
		for range 3 {
			run, id := f.addWaitingRun(t, "")
			sess, err := f.mem.GetSession(t.Context(), run)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := approval.Deny(t.Context(), f.mem, sess, id, "alice", ""); err != nil {
				t.Fatal(err)
			}
		}
		for path, claims := range map[string]*auth.Claims{strings.TrimSuffix(reviewRuns, "/"): f.reader, "/assistant/sessions?scope=all": f.admin} {
			counted.calls = 0
			body := f.do(t, claims, http.MethodGet, path, nil).Body.String()
			if n := strings.Count(body, `"cancelledBy":"alice"`); n != 3 || counted.calls != 1 {
				t.Errorf("%s: %d runs name the person with %d lookups, want 3 with 1: %s", path, n, counted.calls, body)
			}
		}
	})

	t.Run("A failed lookup of the denials gives no name", func(t *testing.T) {
		f := newLinkedFixture(t)
		run, id := f.addWaitingRun(t, "")
		sess, err := f.mem.GetSession(t.Context(), run)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := approval.Deny(t.Context(), f.mem, sess, id, "alice", ""); err != nil {
			t.Fatal(err)
		}
		f.rt.Store = &countDenials{Store: f.rt.Store, err: errors.New("the read stopped")}
		for name, view := range f.startedViews(t, f.reader, run.String()) {
			if by, ok := view["cancelledBy"]; ok {
				t.Errorf("%s: cancelledBy = %v, want no field", name, by)
			}
		}
	})

	t.Run("The feature is off", func(t *testing.T) {
		f := newLinkedFixture(t)
		f.addCallerBuild()
		id := f.addStartedRun(t, callerActor)
		f.deps.AgentTasks = false
		f.router = NewRouter(f.deps)
		rec := f.do(t, f.admin, http.MethodGet, "/assistant/sessions?scope=all", nil)
		body := rec.Body.String()
		if rec.Code != http.StatusOK || !strings.Contains(body, id) || strings.Contains(body, "startedBy") || strings.Contains(body, callerBuild) {
			t.Errorf("the list of all sessions = %d %s, want the run with no startedBy and no run id", rec.Code, body)
		}
	})
}

// countDenials counts the lookups of who denied a run. With err, a lookup gives its rows
// and the error, as a read that stops in the middle does.
type countDenials struct {
	store.Store
	calls int
	err   error
}

func (c *countDenials) DeniedBy(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	c.calls++
	denied, err := c.Store.DeniedBy(ctx, ids)
	return denied, errors.Join(err, c.err)
}

// TestFailedBuildOfAFollowUp covers the build that started a follow-up of the cause
// build_failed. The jobs reader reads the tenant and one other job of it.
func TestFailedBuildOfAFollowUp(t *testing.T) {
	f := newLinkedFixture(t)
	build := f.store.runs[linkedBuild]
	number := int64(7)
	build.JobPath, build.BuildNumber = "team-a/hidden", &number
	f.store.runs[linkedBuild] = build
	stored := map[string]any{"run": linkedBuild, "job": "team-a/hidden", "number": float64(7)}
	id := addTaskRunEvents(t, f.tenantAgentFixture, func(s *agent.Session) {
		s.Trigger = "follow_up"
		s.Context[agent.CtxCause] = agent.CauseBuildFailed
		s.Context["followUpEvent"] = map[string]any{"build": stored}
	})
	read := func(claims *auth.Claims) (any, string) {
		t.Helper()
		rec := f.do(t, claims, http.MethodGet, "/assistant/sessions/"+id, nil)
		session, _ := decodeMap(t, rec)["session"].(map[string]any)
		values, _ := session["context"].(map[string]any)
		event, _ := values["followUpEvent"].(map[string]any)
		return event["build"], rec.Body.String()
	}
	if got, body := read(f.reader); !reflect.DeepEqual(got, stored) {
		t.Errorf("build for a reader of the job = %v, want %v: %s", got, stored, body)
	}
	f.deps.Authorizer = tenantGrant("reader-user", v1alpha1.TenantScope{Name: "team-a", Jobs: []string{"other"}}, "read")
	f.router = NewRouter(f.deps)
	got, body := read(f.reader)
	if !reflect.DeepEqual(got, map[string]any{"tenant": "team-a"}) || strings.Contains(body, linkedBuild) || strings.Contains(body, "hidden") {
		t.Errorf("build for a reader of another job = %v, want the tenant alone: %s", got, body)
	}
}

// TestTaskPayloadsPassAsTheyAre covers the two payloads of the task in the context. Varroa
// does not own the names in them. The same name beside each one stays inside.
func TestTaskPayloadsPassAsTheyAre(t *testing.T) {
	payload := map[string]any{newContextKey: map[string]any{"deep": []any{"a", map[string]any{newContextKey: float64(1)}}}}
	f := newLinkedFixture(t)
	id := addTaskRunEvents(t, f.tenantAgentFixture, func(s *agent.Session) {
		s.Context["inputs"], s.Context[newContextKey] = payload, "beside"
		s.Context[agent.CtxReport] = map[string]any{agent.ReportUsage: payload, newContextKey: "beside"}
	})
	session, _ := decodeMap(t, f.do(t, f.reader, http.MethodGet, "/assistant/sessions/"+id, nil))["session"].(map[string]any)
	values, _ := session["context"].(map[string]any)
	report, _ := values[agent.CtxReport].(map[string]any)
	for name, tc := range map[string]struct {
		got  any
		next map[string]any
	}{"inputs": {values["inputs"], values}, "report.usage": {report[agent.ReportUsage], report}} {
		if !reflect.DeepEqual(tc.got, any(payload)) {
			t.Errorf("%s = %v, want %v", name, tc.got, payload)
		}
		if v, ok := tc.next[newContextKey]; ok {
			t.Errorf("the key beside %s = %v, want no field", name, v)
		}
	}
}

// TestTaskContextKeysCoverTheSnapshot fails when a field of the snapshot has no decision.
// Put a new key in taskContextKeys, or in hidden when a response must not hold it.
func TestTaskContextKeysCoverTheSnapshot(t *testing.T) {
	hidden := []string{"caller", "build", "trigger.key"}
	var missing []string
	var walk func(typ reflect.Type, rule contextRule, at string)
	walk = func(typ reflect.Type, rule contextRule, at string) {
		for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice {
			typ = typ.Elem()
		}
		marshals := typ.Implements(reflect.TypeFor[json.Marshaler]()) || reflect.PointerTo(typ).Implements(reflect.TypeFor[json.Marshaler]())
		if typ.Kind() != reflect.Struct || marshals || rule.kind == contextFree {
			return
		}
		for i := range typ.NumField() {
			field := typ.Field(i)
			name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name == "" && (field.Anonymous || strings.Contains(options, "inline")) {
				walk(field.Type, rule, at)
				continue
			}
			path := strings.TrimPrefix(at+"."+name, ".")
			next, ok := rule.keys[name]
			if ok == slices.Contains(hidden, path) {
				missing = append(missing, path)
			}
			if ok {
				walk(field.Type, next, path)
			}
		}
	}
	walk(reflect.TypeFor[snapshot.Snapshot](), contextObject(taskContextKeys), "")
	if len(missing) != 0 {
		t.Errorf("keys with no decision, or with two: %q", missing)
	}
}
