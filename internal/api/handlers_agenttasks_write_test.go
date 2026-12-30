package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/nats-io/nats.go"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/varroaci/varroa-jenkins/api/openapi"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// fakeTaskRelay records each write and answers reply and err.
type fakeTaskRelay struct {
	applies  []taskapi.ApplyRequest
	deletes  []taskapi.DeleteRequest
	clusters []string
	reply    taskapi.Reply
	err      error
}

func (f *fakeTaskRelay) Apply(_ context.Context, cluster string, req taskapi.ApplyRequest) (taskapi.Reply, error) {
	f.applies, f.clusters = append(f.applies, req), append(f.clusters, cluster)
	return f.reply, f.err
}

func (f *fakeTaskRelay) Delete(_ context.Context, cluster string, req taskapi.DeleteRequest) (taskapi.Reply, error) {
	f.deletes, f.clusters = append(f.deletes, req), append(f.clusters, cluster)
	return f.reply, f.err
}

func (f *fakeTaskRelay) writes() int { return len(f.applies) + len(f.deletes) }

// newTaskWriteFixture is the agent task fixture with room for one more accepted
// task in team-a, the agent namespace ns-b, and a relay that accepts each write.
func newTaskWriteFixture(t *testing.T) (*tenantAgentFixture, *fakeAgentTaskSource, *fakeTaskRelay) {
	t.Helper()
	f, source := newAgentTaskFixture(t, nil)
	source.in.MaxPerTenant = 4
	source.in.Tenants[0].Spec.Pipelines.AgentNamespace = "ns-b"
	relay := &fakeTaskRelay{reply: taskapi.Reply{OK: true}}
	f.deps.AgentTaskRelay = relay
	f.deps.CoreCluster = "core"
	f.deps.AgentTaskOptions = validate.Options{
		MaxTimeout: 4 * time.Hour, MaxCPU: resource.MustParse("2"), MaxMemory: resource.MustParse("4Gi"),
	}
	return f, source, relay
}

func taskSpecBody(edit func(map[string]any)) map[string]any {
	spec := map[string]any{
		"image": "registry.example.com/agent@sha256:" + strings.Repeat("a", 64), "command": []string{"run"},
		"goal": "review", "outputs": map[string]any{}, "limits": map[string]any{"timeout": "45m"},
	}
	if edit != nil {
		edit(spec)
	}
	return spec
}

func createBody(name, namespace string, edit func(map[string]any)) map[string]any {
	body := map[string]any{"name": name, "spec": taskSpecBody(edit)}
	if namespace != "" {
		body["namespace"] = namespace
	}
	return body
}

func updateBody() map[string]any { return map[string]any{"spec": taskSpecBody(nil)} }

// doRaw sends body as it is, with a context that edit can change.
func doRaw(f *tenantAgentFixture, claims *auth.Claims, method, path string, body []byte, edit func(context.Context) context.Context) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1"+path, bytes.NewReader(body))
	ctx := auth.ContextWithClaims(req.Context(), claims)
	if edit != nil {
		ctx = edit(ctx)
	}
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req.WithContext(ctx))
	return rec
}

// TestCreateAgentTask proves that the Tenant comes from the route and that the
// namespace comes from the body or from the Tenant.
func TestCreateAgentTask(t *testing.T) {
	f, _, relay := newTaskWriteFixture(t)
	for namespace, want := range map[string]string{"": "ns-b", "ns-a": "ns-a"} {
		relay.applies, f.events.events = nil, nil
		rec := f.do(t, f.writer, http.MethodPost, "/pipelines/team-a/tasks", createBody("fresh", namespace, nil))
		if rec.Code != http.StatusCreated || len(relay.applies) != 1 {
			t.Fatalf("namespace %q: status = %d %s", namespace, rec.Code, rec.Body)
		}
		got := relay.applies[0]
		if got.Tenant != "team-a" || got.Namespace != want || got.Name != "fresh" || !got.Create || got.Actor != "writer" ||
			got.Spec.TenantRef.Name != "team-a" || got.Spec.Goal != "review" || relay.clusters[0] != "core" {
			t.Errorf("request = %+v", got)
		}
		if body := decodeMap(t, rec); body["tenant"] != "team-a" || body["namespace"] != want || body["name"] != "fresh" {
			t.Errorf("body = %v", body)
		}
		if len(f.events.events) != 1 {
			t.Fatalf("events = %+v, want one", f.events.events)
		}
		e := f.events.events[0]
		if e.Type != "agent_task.run_requested" || e.Reason != "created" || e.Tenant != "team-a" || e.ItemPath != "team-a" ||
			e.Source != "user" || e.Actor != "writer" || e.Namespace != want || e.Cluster != "core" || e.Timestamp.IsZero() {
			t.Errorf("event = %+v", e)
		}
	}
}

func TestCreateAgentTaskRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		body map[string]any
		max  int
		code int
		text string
	}{
		{"a name of the Tenant in another namespace", createBody("review", "ns-b", nil), 4, http.StatusConflict, "ns-a"},
		{"at the limit", createBody("fresh", "", nil), 2, http.StatusUnprocessableEntity, "the limit"},
		{"a namespace of no Tenant", createBody("fresh", "ns-x", nil), 4, http.StatusUnprocessableEntity, "ns-x"},
		{"a namespace of another Tenant", createBody("fresh", "ns-m", nil), 4, http.StatusUnprocessableEntity, "ns-m"},
		{"a long name", createBody(strings.Repeat("a", 41), "", nil), 4, http.StatusUnprocessableEntity, "40"},
		{"a wrong name", createBody("Not_A_Label", "", nil), 4, http.StatusUnprocessableEntity, "DNS label"},
		{"a tenantRef", createBody("fresh", "", func(s map[string]any) { s["tenantRef"] = map[string]any{"name": "team-m"} }), 4, http.StatusUnprocessableEntity, "tenantRef"},
		{"a long timeout", createBody("fresh", "", func(s map[string]any) { s["limits"] = map[string]any{"timeout": "5h"} }), 4, http.StatusUnprocessableEntity, "timeout"},
		{"an unknown spec field", createBody("fresh", "", func(s map[string]any) { s["comand"] = "x" }), 4, http.StatusBadRequest, "comand"},
		{"no spec", map[string]any{"name": "fresh"}, 4, http.StatusBadRequest, "spec"},
		{"a null spec", map[string]any{"name": "fresh", "spec": nil}, 4, http.StatusBadRequest, "spec"},
		{"an unknown body field", map[string]any{"name": "fresh", "spec": taskSpecBody(nil), "tenant": "team-m"}, 4, http.StatusBadRequest, "invalid request body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, source, relay := newTaskWriteFixture(t)
			source.in.MaxPerTenant = tc.max
			rec := f.do(t, f.writer, http.MethodPost, "/pipelines/team-a/tasks", tc.body)
			if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.text) {
				t.Errorf("status = %d %s, want %d with %q", rec.Code, rec.Body, tc.code, tc.text)
			}
			if relay.writes() != 0 || len(f.events.events) != 0 {
				t.Errorf("a refused create reached the operator or wrote an event: %+v %+v", relay, f.events.events)
			}
		})
	}
}

// TestAgentTaskInvalidSpecListsProblems proves that the 422 body names each
// refused field.
func TestAgentTaskInvalidSpecListsProblems(t *testing.T) {
	f, _, _ := newTaskWriteFixture(t)
	body := createBody("fresh", "", func(s map[string]any) {
		s["env"] = []map[string]any{{"name": "VARROA_X", "value": "hidden-value"}}
		s["limits"] = map[string]any{"cpu": "64"}
	})
	rec := f.do(t, f.writer, http.MethodPost, "/pipelines/team-a/tasks", body)
	var got struct {
		Code     string
		Problems []AgentTaskProblem
	}
	decodeBody(t, rec, &got)
	if rec.Code != http.StatusUnprocessableEntity || got.Code != "invalid_spec" || len(got.Problems) < 2 {
		t.Fatalf("status = %d, body = %+v", rec.Code, got)
	}
	if strings.Contains(rec.Body.String(), "hidden-value") {
		t.Error("the answer holds an env value")
	}
}

func TestAgentTaskWriteBodyBounds(t *testing.T) {
	f, _, relay := newTaskWriteFixture(t)
	for _, tc := range []struct {
		body string
		code int
	}{
		{`{"name":"` + strings.Repeat("a", agentTaskMaxBody) + `"}`, http.StatusRequestEntityTooLarge},
		{`{"name":`, http.StatusBadRequest},
		{`{"name":"fresh","spec":{}} {}`, http.StatusBadRequest},
	} {
		rec := doRaw(f, f.writer, http.MethodPost, "/pipelines/team-a/tasks", []byte(tc.body), nil)
		if rec.Code != tc.code {
			t.Errorf("status = %d %s, want %d", rec.Code, rec.Body, tc.code)
		}
	}
	if relay.writes() != 0 {
		t.Error("a malformed body reached the operator")
	}
}

// TestUpdateAgentTask covers an accepted task, a task that is not accepted, and
// the choice between two namespaces.
func TestUpdateAgentTask(t *testing.T) {
	for _, tc := range []struct {
		path string
		code int
		ns   string
	}{
		{"review", http.StatusOK, "ns-a"},
		{"triage", http.StatusConflict, ""},
		{"triage?namespace=ns-b", http.StatusOK, "ns-b"},
		{"none", http.StatusNotFound, ""},
		{"foreign", http.StatusNotFound, ""},
		{"foreign?namespace=ns-x", http.StatusNotFound, ""},
	} {
		f, _, relay := newTaskWriteFixture(t)
		rec := f.do(t, f.writer, http.MethodPut, "/pipelines/team-a/tasks/"+tc.path, updateBody())
		if rec.Code != tc.code {
			t.Errorf("%s = %d %s, want %d", tc.path, rec.Code, rec.Body, tc.code)
		}
		if tc.ns == "" {
			if relay.writes() != 0 || len(f.events.events) != 0 {
				t.Errorf("%s reached the operator", tc.path)
			}
			continue
		}
		if len(relay.applies) != 1 || relay.applies[0].Create || relay.applies[0].Namespace != tc.ns || relay.applies[0].Spec.TenantRef.Name != "team-a" {
			t.Errorf("%s requests = %+v", tc.path, relay.applies)
		}
		if len(f.events.events) != 1 || f.events.events[0].Reason != "updated" {
			t.Errorf("%s events = %+v", tc.path, f.events.events)
		}
	}
}

// TestDeleteAgentTask proves that a task with the reason OverLimit can go, and
// that a task that names another Tenant is out of reach.
func TestDeleteAgentTask(t *testing.T) {
	f, source, relay := newTaskWriteFixture(t)
	source.in.MaxPerTenant = 2
	rec := f.do(t, f.reader, http.MethodGet, "/pipelines/team-a/tasks/third", nil)
	if !strings.Contains(rec.Body.String(), "OverLimit") {
		t.Fatalf("task = %s, want the reason OverLimit", rec.Body)
	}
	rec = f.do(t, f.writer, http.MethodDelete, "/pipelines/team-a/tasks/third", nil)
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 || len(relay.deletes) != 1 ||
		relay.deletes[0] != (taskapi.DeleteRequest{Tenant: "team-a", Namespace: "ns-a", Name: "third", Actor: "writer"}) {
		t.Fatalf("status = %d %s, requests = %+v", rec.Code, rec.Body, relay.deletes)
	}
	if len(f.events.events) != 1 || f.events.events[0].Reason != "deleted" {
		t.Errorf("events = %+v", f.events.events)
	}
	source.in.Tasks = append(source.in.Tasks, agentTaskObject("ns-a", "theirs", "team-m", 0))
	if rec := f.do(t, f.writer, http.MethodDelete, "/pipelines/team-a/tasks/theirs", nil); rec.Code != http.StatusNotFound || len(relay.deletes) != 1 {
		t.Errorf("a task of another Tenant: status = %d, requests = %+v", rec.Code, relay.deletes)
	}
}

type taskWriteCall struct {
	method, path string
	body         any
}

func taskWriteCalls(tenant string) []taskWriteCall {
	base := "/pipelines/" + tenant + "/tasks"
	return []taskWriteCall{
		{http.MethodPost, base, createBody("fresh", "", nil)},
		{http.MethodPut, base + "/review", updateBody()},
		{http.MethodDelete, base + "/review", nil},
	}
}

// TestAgentTaskWriteCallers proves the tenant write check and the caller rule.
func TestAgentTaskWriteCallers(t *testing.T) {
	f, _, relay := newTaskWriteFixture(t)
	session := func(ctx context.Context) context.Context { return auth.ContextWithAgentSession(ctx, "session-1") }
	loopSession := func(ctx context.Context) context.Context {
		return agent.WithSessionContext(ctx, agent.SessionContext{})
	}
	credential := func(kind auth.CredentialKind) func(context.Context) context.Context {
		return func(ctx context.Context) context.Context {
			return auth.ContextWithCredential(ctx, auth.Credential{Kind: kind})
		}
	}
	for _, tc := range []struct {
		name   string
		claims *auth.Claims
		edit   func(context.Context) context.Context
		code   int
	}{
		{"reader", f.reader, nil, http.StatusForbidden},
		{"stranger", f.stranger, nil, http.StatusNotFound},
		{"agent principal", f.agent, nil, http.StatusForbidden},
		{"agent token", f.writer, session, http.StatusForbidden},
		{"assistant loop", f.writer, loopSession, http.StatusForbidden},
		{"schedule token", f.writer, credential(auth.CredentialSchedule), http.StatusForbidden},
		{"API key", f.writer, credential(auth.CredentialAPIKey), 0},
	} {
		for _, c := range taskWriteCalls("team-a") {
			raw, err := json.Marshal(c.body)
			if err != nil {
				t.Fatal(err)
			}
			before := relay.writes()
			rec := doRaw(f, tc.claims, c.method, c.path, raw, tc.edit)
			if tc.code == 0 {
				if rec.Code >= 300 || relay.writes() != before+1 {
					t.Errorf("%s %s = %d %s, want a write", tc.name, c.method, rec.Code, rec.Body)
				}
				continue
			}
			if rec.Code != tc.code || relay.writes() != before {
				t.Errorf("%s %s = %d %s, want %d", tc.name, c.method, rec.Code, rec.Body, tc.code)
			}
		}
	}
	for _, c := range taskWriteCalls("absent") {
		if rec := f.do(t, f.writer, c.method, c.path, c.body); rec.Code != http.StatusNotFound {
			t.Errorf("absent tenant, %s = %d", c.method, rec.Code)
		}
	}
}

func TestAgentTaskWriteNeedsEachSource(t *testing.T) {
	f, source, _ := newTaskWriteFixture(t)
	for name, broken := range map[string]func(){
		"record store": func() { f.deps.RecordStore = nil },
		"cache":        func() { f.deps.AgentTaskSource = nil },
		"cache sync":   func() { source.unsynced = true },
		"relay":        func() { f.deps.AgentTaskRelay = nil },
	} {
		saved := *f.deps
		broken()
		for _, c := range taskWriteCalls("team-a") {
			if rec := f.do(t, f.writer, c.method, c.path, c.body); rec.Code != http.StatusServiceUnavailable {
				t.Errorf("%s without the %s = %d %s, want 503", c.method, name, rec.Code, rec.Body)
			}
		}
		*f.deps = saved
		source.unsynced = false
	}
}

// TestAgentTaskOperatorAnswers proves the status of each operator answer, and
// that a write that did not succeed writes no event.
func TestAgentTaskOperatorAnswers(t *testing.T) {
	f, _, relay := newTaskWriteFixture(t)
	refused := func(code string) taskapi.Reply { return taskapi.Reply{Code: code, Error: "text of " + code} }
	for _, tc := range []struct {
		reply taskapi.Reply
		err   error
		code  int
		text  string
	}{
		{refused(taskapi.CodeExists), nil, http.StatusConflict, "text of exists"},
		{refused(taskapi.CodeNotFound), nil, http.StatusNotFound, "text of not_found"},
		{refused(taskapi.CodeNamespace), nil, http.StatusUnprocessableEntity, "text of namespace"},
		{refused(taskapi.CodeTenant), nil, http.StatusUnprocessableEntity, "text of tenant"},
		{refused(taskapi.CodeInvalid), nil, http.StatusUnprocessableEntity, "text of invalid"},
		{refused(taskapi.CodeInternal), nil, http.StatusBadGateway, "text of internal"},
		{taskapi.Reply{}, fmt.Errorf("apply: %w", nats.ErrNoResponders), http.StatusServiceUnavailable, "operator_unavailable"},
		{taskapi.Reply{}, fmt.Errorf("apply: %w", nats.ErrTimeout), http.StatusGatewayTimeout, "operator_timeout"},
		{taskapi.Reply{}, errors.New("private cause"), http.StatusBadGateway, "the request to the operator failed"},
	} {
		relay.reply, relay.err = tc.reply, tc.err
		for _, c := range taskWriteCalls("team-a") {
			rec := f.do(t, f.writer, c.method, c.path, c.body)
			if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.text) || strings.Contains(rec.Body.String(), "private cause") {
				t.Errorf("%s with %+v %v = %d %s, want %d", c.method, tc.reply, tc.err, rec.Code, rec.Body, tc.code)
			}
		}
	}
	if len(f.events.events) != 0 {
		t.Errorf("events = %+v, want none", f.events.events)
	}
}

// TestAgentTaskWriteRoutesFollowTheFeature proves that no write route exists with
// the feature off. A path that a read route also serves answers 404 too.
func TestAgentTaskWriteRoutesFollowTheFeature(t *testing.T) {
	f, _, relay := newTaskWriteFixture(t)
	f.deps.AgentTasks = false
	f.router = NewRouter(f.deps)
	calls := append(taskWriteCalls("team-a"), taskWriteCall{http.MethodPut, "/agents/tasks/ns-a/review/unattended", map[string]any{"tools": []string{}, "specHash": "x"}})
	for _, c := range calls {
		if rec := f.do(t, f.writer, c.method, c.path, c.body); rec.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", c.method, c.path, rec.Code)
		}
	}
	if relay.writes() != 0 {
		t.Error("a write reached the operator with the feature off")
	}
}

// matchSchema checks one body against a schema of the contract.
func matchSchema(t *testing.T, rec *httptest.ResponseRecorder, schema string) {
	t.Helper()
	doc, err := (&openapi3.Loader{IsExternalRefsAllowed: false}).LoadFromData(openapi.SpecJSON)
	if err != nil {
		t.Fatal(err)
	}
	ref := doc.Components.Schemas["components_schemas_"+schema]
	if ref == nil {
		t.Fatalf("no schema %s", schema)
	}
	var body any
	decodeBody(t, rec, &body)
	if err := ref.Value.VisitJSON(body, openapi3.MultiErrors()); err != nil {
		t.Errorf("the body does not match %s: %v", schema, err)
	}
}

func TestAgentTaskWriteAnswersMatchTheContract(t *testing.T) {
	f, source, _ := newTaskWriteFixture(t)
	matchSchema(t, f.do(t, f.writer, http.MethodPost, "/pipelines/team-a/tasks", createBody("fresh", "", nil)), "AgentTaskWrite")
	matchSchema(t, f.do(t, f.writer, http.MethodPost, "/pipelines/team-a/tasks", createBody("Bad", "", nil)), "AgentTaskInvalid")
	matchSchema(t, f.do(t, f.writer, http.MethodPost, "/pipelines/team-a/tasks", createBody("fresh", "ns-x", nil)), "AgentTaskInvalid")
	if !slices.ContainsFunc(source.in.Tenants[0].Spec.Namespaces, func(ns string) bool { return ns == "ns-a" }) {
		t.Fatal("a write changed the cached Tenant")
	}
}

// TestAgentTaskSpecBoundsMatchTheContract compares the answer of the route with the
// contract for each bound of a spec that both hold.
func TestAgentTaskSpecBoundsMatchTheContract(t *testing.T) {
	doc, err := (&openapi3.Loader{IsExternalRefsAllowed: false}).LoadFromData(openapi.SpecJSON)
	if err != nil {
		t.Fatal(err)
	}
	ref := doc.Components.Schemas["components_schemas_AgentTaskCreateRequest"]
	if ref == nil {
		t.Fatal("no schema AgentTaskCreateRequest")
	}
	digest := "@sha256:" + strings.Repeat("a", 64)
	jobs := func(entries ...any) func(map[string]any) {
		return func(s map[string]any) {
			s["triggers"] = []map[string]any{{"type": "pipeline", "jobs": entries}}
		}
	}
	for _, c := range []struct {
		name string
		edit func(map[string]any)
		want bool
	}{
		{"no outputs", func(s map[string]any) { delete(s, "outputs") }, true},
		{"one job", jobs("app/main"), true},
		{"an empty job", jobs("app/main", ""), false},
		{"a null job", jobs("app/main", nil), false},
		{"a long image", func(s map[string]any) { s["image"] = strings.Repeat("a", 513-len(digest)) + digest }, false},
		{"a long command item", func(s map[string]any) { s["command"] = []string{strings.Repeat("a", 4097)} }, false},
		{"a long env value", func(s map[string]any) {
			s["env"] = []map[string]any{{"name": "TEXT", "value": strings.Repeat("a", 32769)}}
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, _, _ := newTaskWriteFixture(t)
			raw, err := json.Marshal(createBody("fresh", "", c.edit))
			if err != nil {
				t.Fatal(err)
			}
			var body any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatal(err)
			}
			if got := ref.Value.VisitJSON(body) == nil; got != c.want {
				t.Errorf("the contract accepts = %t, want %t", got, c.want)
			}
			want := http.StatusUnprocessableEntity
			if c.want {
				want = http.StatusCreated
			}
			if rec := doRaw(f, f.writer, http.MethodPost, "/pipelines/team-a/tasks", raw, nil); rec.Code != want {
				t.Errorf("status = %d, want %d", rec.Code, want)
			}
		})
	}
}
