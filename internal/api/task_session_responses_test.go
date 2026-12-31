package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/approval"
	"github.com/varroaci/varroa-jenkins/internal/api/sse"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

// callerFacts are the facts of the build that a reader without the right on it never gets.
var callerFacts = []string{callerBuild, callerJob, callerStep, callerRef, callerCommit, "pipeline:payments"}

// newContextKey is a key that no version of the allow list names.
const newContextKey = "keyOfALaterVersion"

// taskResponse is one handler that answers a session, an approval, or an event of a task
// run. reader has the right to call it and no right on the build.
type taskResponse struct {
	name string
	// holds is the type of the answer.
	holds  string
	method string
	path   func(run, approval string) string
	reader func(*linkedFixture) *auth.Claims
	// pending is true for a decision, which needs an approval with no decision.
	pending bool
	// want is a text of the answer, so an empty answer fails the test.
	want []string
}

// taskResponses is the table of each handler that can hold a task run. Add a row for
// each new one.
var taskResponses = []taskResponse{
	{name: "The session detail holds no run id", holds: "session, approvals", method: http.MethodGet,
		path:   func(run, _ string) string { return "/assistant/sessions/" + run },
		reader: tenantReader, want: []string{`"startedBy":{"tenant":"payments"}`, `"resolvedBy":"run:payments"`, `"requestedBy":"run:payments"`}},
	{name: "The stored report holds no run id", holds: "session, approvals", method: http.MethodGet,
		path:   func(run, _ string) string { return "/assistant/sessions/" + run },
		reader: tenantReader, want: []string{`"cancelledBy":"run:payments"`, `"cancelled_by":"run:payments"`, `"cancel_requested_by":"run:payments"`}},
	{name: "The list of all sessions holds no run id", holds: "sessions", method: http.MethodGet,
		path:   func(string, string) string { return "/assistant/sessions?scope=all" },
		reader: assistantAdmin, want: []string{`"startedBy":{"tenant":"payments"}`, `"cancelledBy":"run:payments"`}},
	{name: "An event frame holds no run id", holds: "events", method: http.MethodGet,
		path:   func(run, _ string) string { return "/assistant/sessions/" + run + "/events" },
		reader: tenantReader, want: []string{"event: approval_resolved", "event: done"}},
	{name: "The payload of a resolved approval holds no run id", holds: "events", method: http.MethodGet,
		path:   func(run, _ string) string { return "/assistant/sessions/" + run + "/events" },
		reader: tenantReader, want: []string{`"resolved_by":"run:payments"`}},
	{name: "An approval response holds no run id", holds: "approvals", method: http.MethodGet,
		path:   func(run, _ string) string { return "/assistant/approvals?session=" + run },
		reader: tenantReader, want: []string{`"resolvedBy":"run:payments"`}},
	{name: "The list of all approvals holds no run id", holds: "approvals", method: http.MethodGet,
		path:   func(string, string) string { return "/assistant/approvals?scope=all" },
		reader: assistantAdmin, want: []string{`"resolvedBy":"run:payments"`}},
	{name: "The run list of the task holds no run id", holds: "runs", method: http.MethodGet,
		path:   func(string, string) string { return strings.TrimSuffix(reviewRuns, "/") },
		reader: tenantReader, want: []string{`"startedBy":{"tenant":"payments"}`, `"cancelledBy":"run:payments"`}},
	{name: "The run detail of the task holds no run id", holds: "run", method: http.MethodGet,
		path:   func(run, _ string) string { return reviewRuns + run },
		reader: tenantReader, want: []string{`"startedBy":{"tenant":"payments"}`, `"cancelledBy":"run:payments"`}},
	{name: "The run detail of a waiting task holds no run id", holds: "run", method: http.MethodGet, pending: true,
		path:   func(run, _ string) string { return reviewRuns + run },
		reader: tenantReader, want: []string{`"startedBy":{"tenant":"payments"}`, `"approval":{`}},
	{name: "The answer of a denial holds no run id", holds: "approval", method: http.MethodPost, pending: true,
		path:   func(_, id string) string { return "/assistant/approvals/" + id + "/deny" },
		reader: tenantWriter, want: []string{`"resolvedBy":"writer"`}},
	{name: "The answer of an approval holds no run id", holds: "approval", method: http.MethodPost, pending: true,
		path:   func(_, id string) string { return "/assistant/approvals/" + id + "/approve" },
		reader: tenantWriter, want: []string{`"resolvedBy":"writer"`}},
	{name: "The refusal of a second decision holds no run id", holds: "error", method: http.MethodPost,
		path:   func(_, id string) string { return "/assistant/approvals/" + id + "/deny" },
		reader: tenantWriter, want: []string{`"error"`}},
}

func tenantReader(f *linkedFixture) *auth.Claims   { return f.reader }
func tenantWriter(f *linkedFixture) *auth.Claims   { return f.writer }
func assistantAdmin(f *linkedFixture) *auth.Claims { return f.admin }

// addWaitingRun stores a run of the build that waits for the approval of its pull request,
// and a key of a later version at two depths of its context.
func (f *linkedFixture) addWaitingRun(t *testing.T, cancelledBy string) (run, id uuid.UUID) {
	t.Helper()
	run = uuid.MustParse(addTaskRun(t, f.tenantAgentFixture, agent.KindAgentTask, reviewPrincipal, time.Now(), func(s *agent.Session) {
		s.Trigger, s.Context = "pipeline", startedContext(t)
		s.Context[newContextKey] = callerBuild
		s.Context["task"].(map[string]any)[newContextKey] = map[string]any{"runID": callerBuild}
		if cancelledBy != "" {
			s.Context[agent.CtxReport] = map[string]any{
				agent.ReportCancelledBy: cancelledBy, agent.ReportCancelRequestedBy: cancelledBy, newContextKey: callerActor,
			}
		}
	}))
	raw, err := json.Marshal(approval.Arguments{
		Repo: "https://git.example.org/acme/app", Branch: "varroa/review/abc123", Title: "Fix", SHA256: "bundle-sha", Head: "head-sha",
	})
	if err != nil {
		t.Fatal(err)
	}
	id = uuid.New()
	if out, err := f.mem.CreateTaskApproval(t.Context(), run, agent.Approval{
		ID: id, CallID: "call-1", Tool: approval.Tool, TargetKind: agent.TargetNone, Arguments: raw, ExpiresAt: time.Now().Add(time.Hour),
	}, taskEvent(t, agent.EventApprovalRequested, agent.ApprovalRequestedPayload{ApprovalID: id.String()})); err != nil || out != store.TaskApprovalCreated {
		t.Fatalf("approval = %s, %v", out, err)
	}
	return run, id
}

// newTaskResponseRun gives a run of a build that the readers of the table cannot read.
// Without pending, the cancel of the build denied its approval.
func newTaskResponseRun(t *testing.T, pending bool) (f *linkedFixture, run, id uuid.UUID) {
	t.Helper()
	f = newLinkedFixture(t)
	f.addCallerBuild()
	bundles := &memBundles{objects: map[string][]byte{}}
	f.deps.Broadcaster, f.deps.AgentTaskBundles = sse.NewBroadcaster(), bundles
	f.deps.ForgeRelay = &pushRelay{reply: forgeapi.PullRequestReply{Status: forgeapi.Status{OK: true}, URL: taskPullURL, Number: 1}}
	f.router = NewRouter(f.deps)
	if pending {
		run, id = f.addWaitingRun(t, "")
		bundles.objects[run.String()] = []byte("bundle")
		return f, run, id
	}
	run, id = f.addWaitingRun(t, callerActor)
	sess, err := f.mem.GetSession(t.Context(), run)
	if err != nil {
		t.Fatal(err)
	}
	if _, conflict, err := approval.Deny(t.Context(), f.mem, sess, id, callerActor, ""); err != nil || conflict {
		t.Fatalf("deny = %v, %v", conflict, err)
	}
	return f, run, id
}

// TestNoResponseHoldsTheCaller sends each request of the table through the router, as a
// caller who cannot read the build.
func TestNoResponseHoldsTheCaller(t *testing.T) {
	for _, tc := range taskResponses {
		t.Run(tc.name, func(t *testing.T) {
			f, run, id := newTaskResponseRun(t, tc.pending)
			body := f.do(t, tc.reader(f), tc.method, tc.path(run.String(), id.String()), nil).Body.String()
			for _, want := range tc.want {
				if !strings.Contains(body, want) {
					t.Errorf("the answer (%s) lacks %s: %s", tc.holds, want, body)
				}
			}
			for _, fact := range callerFacts {
				if strings.Contains(body, fact) {
					t.Errorf("the answer (%s) holds %s of the build: %s", tc.holds, fact, body)
				}
			}
		})
	}

	t.Run("A new context key stays inside", func(t *testing.T) {
		for _, tc := range taskResponses {
			f, run, id := newTaskResponseRun(t, tc.pending)
			// A reader of the build gets each value of the build, and still no new key.
			for _, claims := range []*auth.Claims{tc.reader(f), f.auditor} {
				if tc.method != http.MethodGet && claims == f.auditor {
					continue
				}
				if body := f.do(t, claims, tc.method, tc.path(run.String(), id.String()), nil).Body.String(); strings.Contains(body, newContextKey) {
					t.Errorf("%s: the answer for %s holds the new key: %s", tc.name, claims.Subject, body)
				}
			}
		}
	})

	t.Run("The stored event does not change", func(t *testing.T) {
		f, run, _ := newTaskResponseRun(t, false)
		f.do(t, f.reader, http.MethodGet, "/assistant/sessions/"+run.String()+"/events", nil)
		events, err := f.mem.Events(t.Context(), run, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(events, func(e agent.Event) bool { return strings.Contains(string(e.Payload), callerActor) }) {
			t.Errorf("events = %+v, want the stored name of the build", events)
		}
	})
}
