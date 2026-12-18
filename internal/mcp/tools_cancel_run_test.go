package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/policy"
	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
	"github.com/varroaci/varroa-jenkins/internal/tenantagent/accept"
	"github.com/varroaci/varroa-jenkins/internal/transport"
)

// cancelRunDeps wires the deps cancel_run and POST /runs/{run}/cancel
// share, over the one run the caller passes. The authorizer grants verb on
// tenant team-a.
func cancelRunDeps(run recordstore.Run, mt transport.Transport, verb string) *api.Dependencies {
	reader := newFakePipelineReader()
	reader.runs[run.RunID] = run
	return &api.Dependencies{
		Authorizer:     pipelinesTestAuthorizer(verb),
		Brood:          coreBrood{},
		RecordStore:    reader,
		MiteRegistry:   mt,
		TenantResolver: &fakePipelineTenantResolver{},
	}
}

// cancelRunFixture is a run of tenant team-a on cell cell-a of the local
// cluster. Each case sets the status, the build number, and the inputs.
func cancelRunFixture(status string, buildNumber *int64) recordstore.Run {
	return recordstore.Run{
		RunID: "run-a", Cluster: "core", Namespace: "cell-ns", Cell: "cell-a",
		Tenant: "team-a", JobPath: "team-a/build", Status: status, BuildNumber: buildNumber,
	}
}

// postCancelRoute posts to POST /runs/{run}/cancel through the real router,
// the way the dashboard reaches it.
func postCancelRoute(t *testing.T, deps *api.Dependencies, runID string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/runs/"+runID+"/cancel", nil)
	req = req.WithContext(auth.ContextWithClaims(req.Context(), pipelinesTestClaims))
	rec := httptest.NewRecorder()
	api.NewRouter(deps).ServeHTTP(rec, req)
	return rec
}

// TestCancelRunToolPublishesTheHTTPCommand asserts that the tool publishes
// the command the route publishes for every run status. The route refuses
// no status, so neither does the tool.
func TestCancelRunToolPublishesTheHTTPCommand(t *testing.T) {
	seven := int64(7)
	paused := cancelRunFixture("RUNNING", &seven)
	paused.Inputs = json.RawMessage(`[{"id":"in-1","message":"Deploy?"}]`)
	cases := []struct {
		name      string
		run       recordstore.Run
		wantBuild int64
	}{
		{name: "a running build", run: cancelRunFixture("RUNNING", &seven), wantBuild: 7},
		{name: "a build paused at an input step", run: paused, wantBuild: 7},
		{name: "a queued run with no build number", run: cancelRunFixture("QUEUED", nil), wantBuild: 0},
		{name: "a duplicate run", run: cancelRunFixture("DUPLICATE", &seven), wantBuild: 7},
		{name: "a completed run", run: cancelRunFixture("COMPLETED", &seven), wantBuild: 7},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sent := &fakePipelineTransport{}
			deps := cancelRunDeps(tc.run, sent, "write")

			tr := callPipelineTool(t, deps, "cancel_run", map[string]interface{}{"run": "run-a"})
			if tr.IsError {
				t.Fatalf("cancel_run returned error: %v", tr.Content)
			}
			var payload map[string]string
			if err := json.Unmarshal(tr.StructuredContent, &payload); err != nil {
				t.Fatalf("unmarshal structuredContent: %v", err)
			}
			if payload["state"] != "requested" {
				t.Errorf("state = %q, want requested", payload["state"])
			}
			if len(sent.sent) != 1 {
				t.Fatalf("the tool published %d commands, want 1", len(sent.sent))
			}
			toolCmd := sent.sent[0]
			if toolCmd.Type != mitev1.CommandTypeCancelBuild || toolCmd.CancelBuild == nil {
				t.Fatalf("command = %+v, want one CANCEL_BUILD", toolCmd)
			}
			if got := toolCmd.CancelBuild; got.RunId != "run-a" || got.JobPath != "team-a/build" || got.BuildNumber != tc.wantBuild {
				t.Errorf("payload = %+v, want run-a, team-a/build, build %d", got, tc.wantBuild)
			}
			if want := api.ActorFrom(pipelinesTestClaims); want == "" || toolCmd.CancelBuild.Actor != want {
				t.Errorf("actor = %q, want the caller %q", toolCmd.CancelBuild.Actor, want)
			}

			sent.sent = nil
			rec := postCancelRoute(t, deps, "run-a")
			if rec.Code != http.StatusAccepted {
				t.Fatalf("HTTP status = %d, body = %s, want 202", rec.Code, rec.Body.String())
			}
			if len(sent.sent) != 1 {
				t.Fatalf("the HTTP route published %d commands, want 1", len(sent.sent))
			}
			if !reflect.DeepEqual(toolCmd, sent.sent[0]) {
				t.Errorf("cancel_run published %+v, want the HTTP route's own command %+v", toolCmd, sent.sent[0])
			}
		})
	}
}

// TestCancelRunToolRefusesWithTheRouteText asserts that the tool and the
// route refuse the same calls with the same text, and publish nothing.
func TestCancelRunToolRefusesWithTheRouteText(t *testing.T) {
	seven := int64(7)
	cases := []struct {
		name  string
		verb  string
		runID string
		want  string
	}{
		{name: "a read-only caller", verb: "read", runID: "run-a", want: "forbidden"},
		{name: "an unknown run", verb: "write", runID: "absent", want: "run not found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sent := &fakePipelineTransport{}
			deps := cancelRunDeps(cancelRunFixture("RUNNING", &seven), sent, tc.verb)

			tr := callPipelineTool(t, deps, "cancel_run", map[string]interface{}{"run": tc.runID})
			if !tr.IsError {
				t.Fatalf("cancel_run answered no error, want %q", tc.want)
			}
			if got := toolText(tr); got != tc.want {
				t.Errorf("tool error = %q, want %q", got, tc.want)
			}

			rec := postCancelRoute(t, deps, tc.runID)
			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode HTTP body %q: %v", rec.Body.String(), err)
			}
			if body["error"] != tc.want {
				t.Errorf("HTTP error = %q, want the tool's text %q", body["error"], tc.want)
			}
			if len(sent.sent) != 0 {
				t.Errorf("a refused cancel published %d commands, want 0", len(sent.sent))
			}
		})
	}
}

func TestCancelRunToolGuardsItsDependencies(t *testing.T) {
	cases := []struct {
		name string
		deps *api.Dependencies
		args map[string]interface{}
		want string
	}{
		{name: "a nil authorizer", deps: &api.Dependencies{RecordStore: newFakePipelineReader()},
			args: map[string]interface{}{"run": "run-a"}, want: "authorizer"},
		{name: "no record store", deps: &api.Dependencies{Authorizer: pipelinesTestAuthorizer("write")},
			args: map[string]interface{}{"run": "run-a"}, want: "record store"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := callPipelineTool(t, tc.deps, "cancel_run", tc.args)
			if !tr.IsError {
				t.Fatalf("cancel_run answered no error, want one that names the %s", tc.want)
			}
			if got := toolText(tr); !strings.Contains(got, tc.want) {
				t.Errorf("error text = %q, want it to name the %s", got, tc.want)
			}
		})
	}
}

// clusterPipelineTransport is a fakePipelineTransport that also addresses
// the mite of a cell on another cluster.
type clusterPipelineTransport struct {
	fakePipelineTransport
	clusterSends []string
}

func (f *clusterPipelineTransport) SendImperativeToCluster(_ context.Context, cluster, ns, name string, cmd *mitev1.ImperativeCommand) error {
	f.clusterSends = append(f.clusterSends, cluster+"/"+ns+"/"+name)
	f.sent = append(f.sent, cmd)
	return nil
}

// TestCancelRunToolReachesAMemberRunAndAuditsItsCluster asserts that a run
// on a member cluster gets the cancel on that cluster's cell, and that the
// one request event names that cluster and the run's tenant and job path.
func TestCancelRunToolReachesAMemberRunAndAuditsItsCluster(t *testing.T) {
	seven := int64(7)
	run := cancelRunFixture("RUNNING", &seven)
	run.Cluster = "member-b"
	sent := &clusterPipelineTransport{}
	sink := &recordingSink{}
	deps := cancelRunDeps(run, sent, "write")
	deps.ActivityPublisher = sink

	tr := callPipelineTool(t, deps, "cancel_run", map[string]interface{}{"run": "run-a"})
	if tr.IsError {
		t.Fatalf("cancel_run returned error: %v", tr.Content)
	}
	if len(sent.clusterSends) != 1 || sent.clusterSends[0] != "member-b/cell-ns/cell-a" {
		t.Errorf("cluster sends = %v, want [member-b/cell-ns/cell-a]", sent.clusterSends)
	}
	if len(sink.events) != 1 {
		t.Fatalf("published %d events, want 1", len(sink.events))
	}
	e := sink.events[0]
	if e.Type != activity.RunCancelRequestedType || e.Cluster != "member-b" || e.Source != mcpSource {
		t.Errorf("event = %+v, want type %s on member-b from %s", e, activity.RunCancelRequestedType, mcpSource)
	}
	if e.Tenant != "team-a" || e.ItemPath != "team-a/build" {
		t.Errorf("event tenant/item path = %q/%q, want the run's tenant and job path", e.Tenant, e.ItemPath)
	}
	if e.Namespace != "cell-ns" || e.Controller != "cell-a" {
		t.Errorf("event controller = %s/%s, want the run's cell cell-ns/cell-a", e.Namespace, e.Controller)
	}
}

// TestCancelRunNeedsAnApprovalInEverySession asserts that the assistant and
// a Tenant agent see cancel_run as a visible write, and that no unattended
// grant or output lets it run without a person.
func TestCancelRunNeedsAnApprovalInEverySession(t *testing.T) {
	tool, ok := liveByName(t)["cancel_run"]
	if !ok {
		t.Fatal("the live registry holds no cancel_run")
	}
	class, hidden := policy.ClassFromHints(tool.Annotations.ReadOnlyHint, tool.Annotations.OpenWorldHint)
	if class != agent.ClassWrite || hidden {
		t.Fatalf("class = %s, hidden = %v, want a visible write", class, hidden)
	}
	outputs := accept.OutputToolNames([]string{"note", "issue", "webhook"})
	if !policy.IsNeverUnattended(agent.ToolDef{Name: tool.Name, Class: class}, outputs) {
		t.Fatal("cancel_run may run unattended, want an approval for every call")
	}
}
