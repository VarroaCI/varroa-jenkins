package api

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// linkedBuild is the calling build of the tests. Its tenant is team-a.
const linkedBuild = "0198f000-0000-7000-8000-00000000b001"

// linkedTenants are the Tenant objects of the tests. A reader of team-a has no grant on
// payments. linkedCreated is the creation time of each object, so the run fence applies.
var linkedCreated = time.Unix(1700000000, 0).UTC()

type linkedFixture struct {
	*tenantAgentFixture
	source *fakeAgentTaskSource
	store  *fakeRecordReader
}

// newLinkedFixture gives a completed build of team-a. The reader reads the build and the
// tasks of team-a. It reads no task of payments.
func newLinkedFixture(t *testing.T, rows ...recordstore.RunAgentTask) *linkedFixture {
	t.Helper()
	object := func(name string) *v1alpha1.Tenant {
		return &v1alpha1.Tenant{
			ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("tenant-uid-" + name), CreationTimestamp: metav1.NewTime(linkedCreated)},
			Spec:       v1alpha1.TenantSpec{Namespaces: []string{"ns-" + name}, Pipelines: &v1alpha1.TenantPipelinesSpec{}},
		}
	}
	f, source := newAgentTaskFixture(t, []*v1alpha1.Tenant{object("team-a"), object("payments")})
	source.in.Tenants = append(source.in.Tenants, *object("payments"))
	f.deps.TenantResolver.(tenantAgentTenants).refs["payments"] = []TenantRef{{Tenant: "payments", Folder: "payments", TenantName: "payments", Cluster: "core"}}
	f.deps.DashboardURL = "https://varroa.example.org/"
	out := &linkedFixture{tenantAgentFixture: f, source: source, store: newFakeRecordReader()}
	out.store.runs[linkedBuild] = recordstore.Run{
		RunID: linkedBuild, Cluster: "core", Namespace: "varroa-system", Cell: "cell-0", Tenant: "team-a", JobPath: "team-a/build",
		Status: recordstore.StatusCompleted, CreatedAt: linkedCreated.Add(time.Hour),
	}
	out.store.agentTasks = map[string][]recordstore.RunAgentTask{linkedBuild: rows}
	f.deps.RecordStore = out.store
	f.router = NewRouter(f.deps)
	return out
}

// linkedRow is a completed task run of tenant with each value that a row can hold.
func linkedRow(tenant string, edit func(*recordstore.RunAgentTask)) recordstore.RunAgentTask {
	id := uuid.MustParse("0198f000-0000-7000-8000-00000000c001")
	started, ended, exit := linkedCreated.Add(2*time.Hour), linkedCreated.Add(3*time.Hour), 0
	row := recordstore.RunAgentTask{
		StepID: "step-1", Attempt: 1, StageID: "s1", Task: "review", TaskTenant: tenant, Admission: "accepted", StartMode: "waited",
		Waited: true, TaskNamespace: "ns-a", TaskTenantUID: "tenant-uid-" + tenant, TaskUID: "task-uid", SessionID: &id,
		SessionStartedAt: &started, State: "completed", ExitCode: &exit, Result: json.RawMessage(`{"summary":"ok"}`),
		PullRequestURL: "https://git.example.org/acme/app/pulls/58", StartedAt: &started, EndedAt: &ended,
	}
	if edit != nil {
		edit(&row)
	}
	return row
}

// readRun reads the build through the router. It also checks that get_run, which calls
// the same service method, gives the same entries.
func (f *linkedFixture) readRun(t *testing.T, claims *auth.Claims) map[string]any {
	t.Helper()
	rec := f.do(t, claims, http.MethodGet, "/runs/"+linkedBuild, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("read the build = %d %s", rec.Code, rec.Body)
	}
	body := decodeMap(t, rec)
	if body["runId"] != linkedBuild || body["status"] != recordstore.StatusCompleted {
		t.Errorf("the run = %v, want its present fields", body)
	}
	detail, serr := NewServer(f.deps).GetRun(t.Context(), claims, linkedBuild)
	if serr != nil {
		t.Fatal(serr)
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		t.Fatal(err)
	}
	var tool map[string]any
	if err := json.Unmarshal(raw, &tool); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(tool["agentTasks"], body["agentTasks"]) {
		t.Errorf("get_run entries = %v, want the entries of the route %v", tool["agentTasks"], body["agentTasks"])
	}
	return body
}

// entries returns the entries of the build. An empty list fails the test, because the
// field is absent then.
func (f *linkedFixture) entries(t *testing.T, claims *auth.Claims) []map[string]any {
	t.Helper()
	value, present := f.readRun(t, claims)["agentTasks"]
	if !present {
		return nil
	}
	list, _ := value.([]any)
	if len(list) == 0 {
		t.Fatalf("agentTasks = %v, want a list with an entry, or no field", value)
	}
	out := make([]map[string]any, 0, len(list))
	for _, e := range list {
		out = append(out, e.(map[string]any))
	}
	return out
}

// only returns the one entry of the build.
func (f *linkedFixture) only(t *testing.T, claims *auth.Claims) map[string]any {
	t.Helper()
	list := f.entries(t, claims)
	if len(list) != 1 {
		t.Fatalf("entries = %v, want one", list)
	}
	return list[0]
}

// shortEntry is the whole short entry of linkedRow in state.
func shortEntry(state string) map[string]any {
	return map[string]any{"stepId": "step-1", "attempt": float64(1), "stageId": "s1", "task": "review", "state": state}
}

func TestRunAgentTaskEntries(t *testing.T) {
	t.Run("A build with a completed task run", func(t *testing.T) {
		f := newLinkedFixture(t, linkedRow("team-a", nil))
		want := shortEntry("completed")
		maps.Copy(want, map[string]any{
			"taskTenant": "team-a", "startMode": "waited", "waited": true, "exitCode": float64(0),
			"result": map[string]any{"summary": "ok"}, "pullRequestUrl": "https://git.example.org/acme/app/pulls/58",
			"runId": "0198f000-0000-7000-8000-00000000c001", "approvalPending": false,
			"url":       "https://varroa.example.org/pipelines/team-a/tasks/review?namespace=ns-a&run=0198f000-0000-7000-8000-00000000c001",
			"startedAt": "2023-11-15T00:13:20Z", "endedAt": "2023-11-15T01:13:20Z",
		})
		if got := f.only(t, f.reader); !reflect.DeepEqual(got, want) {
			t.Errorf("entry = %v\nwant    %v", got, want)
		}
	})

	t.Run("A task run that waits for a person", func(t *testing.T) {
		f := newLinkedFixture(t, linkedRow("team-a", func(r *recordstore.RunAgentTask) {
			r.State, r.ExitCode, r.Result, r.PullRequestURL, r.EndedAt = "waiting_approval", nil, nil, "", nil
		}))
		got := f.only(t, f.reader)
		if got["state"] != "waiting_approval" || got["approvalPending"] != true {
			t.Errorf("entry = %v, want a pending approval", got)
		}
		for _, absent := range []string{"exitCode", "result", "pullRequestUrl", "endedAt", "errorCode", "skipReason", "cancelledBy"} {
			if v, ok := got[absent]; ok {
				t.Errorf("%s = %v, want no field for a value that the task run does not have", absent, v)
			}
		}
	})

	t.Run("A null result and an absent result", func(t *testing.T) {
		f := newLinkedFixture(t,
			linkedRow("team-a", func(r *recordstore.RunAgentTask) { r.Result = json.RawMessage("null") }),
			linkedRow("team-a", func(r *recordstore.RunAgentTask) { r.StepID, r.Result = "step-2", nil }))
		list := f.entries(t, f.reader)
		if len(list) != 2 {
			t.Fatalf("entries = %v, want two", list)
		}
		if v, ok := list[0]["result"]; !ok || v != nil {
			t.Errorf("first result = %v, %v, want the value null", v, ok)
		}
		if v, ok := list[1]["result"]; ok {
			t.Errorf("second result = %v, want no field", v)
		}
	})

	t.Run("A caller who cannot read the run", func(t *testing.T) {
		f := newLinkedFixture(t, linkedRow("team-a", nil))
		rec := f.do(t, f.stranger, http.MethodGet, "/runs/"+linkedBuild, nil)
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "step-1") {
			t.Errorf("the read = %d %s, want 404 with no entry", rec.Code, rec.Body)
		}
		if detail, serr := NewServer(f.deps).GetRun(t.Context(), f.stranger, linkedBuild); serr == nil || detail.AgentTasks != nil {
			t.Errorf("get_run = %v, %v, want an error with no entry", detail.AgentTasks, serr)
		}
		if f.store.agentTaskReads != 0 {
			t.Errorf("the refused read made %d reads of the link rows, want none", f.store.agentTaskReads)
		}
	})

	t.Run("A run with no task run", func(t *testing.T) {
		f := newLinkedFixture(t)
		if got := f.entries(t, f.reader); got != nil {
			t.Errorf("entries = %v, want no field", got)
		}
	})

	t.Run("A pending start", func(t *testing.T) {
		// The record store cuts such a row to these fields.
		f := newLinkedFixture(t, recordstore.RunAgentTask{
			StepID: "step-1", Attempt: 1, StageID: "s1", Task: "review", TaskTenant: "team-a", Admission: "pending", StartMode: "waited",
		})
		if got := f.only(t, f.reader); !reflect.DeepEqual(got, shortEntry("pending")) {
			t.Errorf("entry = %v, want the short entry", got)
		}
	})

	// The two rows below hold values that the record store never gives for a lost
	// start. The entry must not depend on that.
	t.Run("A late session does not change a lost start", func(t *testing.T) {
		f := newLinkedFixture(t, linkedRow("team-a", func(r *recordstore.RunAgentTask) {
			r.Admission, r.State, r.CancelledBy = "start_lost", "cancelled", "run:team-a/"+linkedBuild
		}))
		if got := f.only(t, f.reader); !reflect.DeepEqual(got, shortEntry("start_lost")) {
			t.Errorf("entry = %v, want the short entry of a lost start", got)
		}
	})

	t.Run("The retention deletes the late session", func(t *testing.T) {
		f := newLinkedFixture(t, linkedRow("team-a", func(r *recordstore.RunAgentTask) { r.Admission = "start_lost" }))
		if got := f.only(t, f.reader); !reflect.DeepEqual(got, shortEntry("start_lost")) {
			t.Errorf("entry = %v, want the short entry with no result", got)
		}
	})

	t.Run("The canceller", func(t *testing.T) {
		f := newLinkedFixture(t,
			linkedRow("team-a", func(r *recordstore.RunAgentTask) { r.State, r.CancelledBy = "cancelled", "bob" }),
			linkedRow("team-a", func(r *recordstore.RunAgentTask) {
				r.StepID, r.State, r.CancelledBy = "step-2", "cancelled", "run:team-a/"+linkedBuild
			}))
		list := f.entries(t, f.reader)
		if len(list) != 2 {
			t.Fatalf("entries = %v, want two", list)
		}
		if by := list[0]["cancelledBy"]; by != "bob" {
			t.Errorf("cancelledBy = %v, want the person", by)
		}
		if by, _ := list[1]["cancelledBy"].(map[string]any); by["runId"] != linkedBuild || by["job"] != "team-a/build" || by["commit"] != nil {
			t.Errorf("cancelledBy = %v, want the build with no commit", list[1]["cancelledBy"])
		}
	})
}

// TestRunAgentTasksFeatureOff proves that the answer of the off state is the answer of a
// build with no task run, and that the BFF does not read the link rows.
func TestRunAgentTasksFeatureOff(t *testing.T) {
	f := newLinkedFixture(t, linkedRow("team-a", nil))
	plain := newLinkedFixture(t)

	t.Run("A run of before the turn-off", func(t *testing.T) {
		f.deps.AgentTasks = false
		f.router = NewRouter(f.deps)
		if got, want := f.readRun(t, f.reader), plain.readRun(t, plain.reader); !reflect.DeepEqual(got, want) {
			t.Errorf("the run = %v\nwant     %v", got, want)
		}
		if f.store.agentTaskReads != 0 {
			t.Errorf("the off state made %d reads of the link rows, want none", f.store.agentTaskReads)
		}
	})

	t.Run("A later turn-on", func(t *testing.T) {
		f.deps.AgentTasks = true
		f.router = NewRouter(f.deps)
		if got := f.only(t, f.reader); got["state"] != "completed" {
			t.Errorf("entry = %v, want the task run", got)
		}
	})
}

// TestRunAgentTasksReadFails proves that a failed read of the link rows keeps the answer
// of the run.
func TestRunAgentTasksReadFails(t *testing.T) {
	f := newLinkedFixture(t, linkedRow("team-a", nil))
	f.store.agentTasksErr = errors.New("no connection")
	if got := f.entries(t, f.reader); got != nil {
		t.Errorf("entries = %v, want no field", got)
	}
	if f.store.agentTaskReads == 0 {
		t.Error("the test made no read of the link rows")
	}
}

// entryKeys returns the sorted keys of an entry.
func entryKeys(entry map[string]any) []string { return slices.Sorted(maps.Keys(entry)) }

// TestJoinedEntry proves that a join changes waited alone. The start mode stays, and the
// entry has the same keys as the entry of a waited start.
func TestJoinedEntry(t *testing.T) {
	t.Run("A joined task run keeps both facts", func(t *testing.T) {
		plain := newLinkedFixture(t, linkedRow("team-a", nil))
		want := entryKeys(plain.only(t, plain.reader))
		f := newLinkedFixture(t, linkedRow("team-a", func(r *recordstore.RunAgentTask) { r.StartMode = "started" }))
		got := f.only(t, f.reader)
		if got["startMode"] != "started" || got["waited"] != true {
			t.Errorf("startMode, waited = %v, %v, want started, true", got["startMode"], got["waited"])
		}
		if keys := entryKeys(got); !slices.Equal(keys, want) {
			t.Errorf("keys = %v, want %v with no join record", keys, want)
		}
	})

	t.Run("a started task run with no join", func(t *testing.T) {
		f := newLinkedFixture(t, linkedRow("team-a", func(r *recordstore.RunAgentTask) { r.StartMode, r.Waited = "started", false }))
		if got := f.only(t, f.reader); got["startMode"] != "started" || got["waited"] != false {
			t.Errorf("startMode, waited = %v, %v, want started, false", got["startMode"], got["waited"])
		}
	})
}
