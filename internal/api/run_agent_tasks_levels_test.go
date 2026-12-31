package api

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// earlier is an instant before the fence of each Tenant object of the tests.
var earlier = linkedCreated.Add(-time.Hour)

// silentResolver cannot answer for any tenant.
type silentResolver struct{ TenantResolver }

func (silentResolver) Resolve(context.Context, *auth.Claims, string) ([]TenantRef, error) {
	return nil, &ServiceError{Status: http.StatusServiceUnavailable, Message: "no answer"}
}

func startedEarlier(r *recordstore.RunAgentTask) { r.SessionStartedAt = &earlier }

func ofOldTenant(r *recordstore.RunAgentTask) { r.TaskTenantUID = "tenant-uid-old" }

// TestRunAgentTaskLevels has one case for each result of the three checks. The reader
// reads the tenant team-a and not the tenant payments. The auditor reads each tenant with
// a cluster-wide grant, so the run fence does not apply to it.
func TestRunAgentTaskLevels(t *testing.T) {
	reader := func(f *linkedFixture) *auth.Claims { return f.reader }
	auditor := func(f *linkedFixture) *auth.Claims { return f.auditor }
	for _, tc := range []struct {
		name   string
		claims func(*linkedFixture) *auth.Claims
		row    recordstore.RunAgentTask
		want   entryLevel
	}{
		{"A reader of the run and of the task", reader, linkedRow("team-a", nil), entryFull},
		{"A reader without the permission for the task", reader, linkedRow("payments", nil), entryShort},
		{"A task run of an earlier Tenant object", reader, linkedRow("team-a", ofOldTenant), entryNone},
		{"The UID also refuses a cluster-wide reader", auditor, linkedRow("team-a", ofOldTenant), entryNone},
		{"The fence comes before the short entry", reader, linkedRow("payments", ofOldTenant), entryNone},
		{"The permission and the run fence both refuse", reader, linkedRow("payments", startedEarlier), entryNone},
		{"A task run that the run fence refuses", reader, linkedRow("team-a", startedEarlier), entryNone},
		{"A row with no session start", reader, linkedRow("team-a", func(r *recordstore.RunAgentTask) { r.SessionStartedAt = nil }), entryNone},
		{"A row with no Tenant UID", reader, linkedRow("team-a", func(r *recordstore.RunAgentTask) { r.TaskTenantUID = "" }), entryNone},
		{"A task of a Tenant that is gone", auditor, linkedRow("absent", nil), entryNone},
		{"A cluster-wide reader", auditor, linkedRow("payments", nil), entryFull},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLinkedFixture(t, tc.row)
			switch list := f.entries(t, tc.claims(f)); tc.want {
			case entryNone:
				if list != nil {
					t.Errorf("entries = %v, want no field", list)
				}
			case entryShort:
				if len(list) != 1 || !reflect.DeepEqual(list[0], shortEntry("completed")) {
					t.Errorf("entries = %v, want the short entry", list)
				}
			case entryFull:
				if len(list) != 1 || list[0]["runId"] != tc.row.SessionID.String() || list[0]["url"] == nil || list[0]["exitCode"] != float64(0) ||
					list[0]["result"] == nil || list[0]["pullRequestUrl"] == nil {
					t.Errorf("entries = %v, want the full entry", list)
				}
			}
		})
	}

	t.Run("A refused tenant read alone gives the short entry", func(t *testing.T) {
		f := newLinkedFixture(t, linkedRow("payments", nil), linkedRow("team-a", func(r *recordstore.RunAgentTask) { r.StepID = "step-2" }))
		list := f.entries(t, f.reader)
		if len(list) != 2 || !slices.Equal(entryKeys(list[0]), []string{"attempt", "stageId", "state", "stepId", "task"}) || list[1]["runId"] == nil {
			t.Errorf("entries = %v, want a short entry and a full entry", list)
		}
	})

	t.Run("A refused run fence or a refused UID gives no short entry", func(t *testing.T) {
		f := newLinkedFixture(t, linkedRow("payments", startedEarlier), linkedRow("payments", ofOldTenant), linkedRow("team-a", nil))
		if list := f.entries(t, f.reader); len(list) != 1 || list[0]["taskTenant"] != "team-a" {
			t.Errorf("entries = %v, want the full entry of team-a alone", list)
		}
	})

	t.Run("A check that has no answer", func(t *testing.T) {
		for name, fail := range map[string]func(*linkedFixture){
			"the Tenant objects": func(f *linkedFixture) { f.source.unsynced = true },
			"the resolver": func(f *linkedFixture) {
				f.deps.TenantResolver = silentResolver{}
			},
		} {
			for _, tenant := range []string{"team-a", "payments"} {
				f := newLinkedFixture(t, linkedRow(tenant, nil))
				fail(f)
				if list := f.entries(t, f.reader); list != nil {
					t.Errorf("%s, a task of %s: entries = %v, want no field", name, tenant, list)
				}
			}
		}
	})

	t.Run("A reader of the task does not read the build", func(t *testing.T) {
		f := newLinkedFixture(t, linkedRow("team-a", nil))
		build := f.store.runs[linkedBuild]
		build.Tenant, build.JobPath = "payments", "payments/deploy"
		f.store.runs[linkedBuild] = build
		if rec := f.do(t, f.reader, http.MethodGet, "/runs/"+linkedBuild, nil); rec.Code != http.StatusNotFound {
			t.Errorf("the read of the build = %d %s, want 404", rec.Code, rec.Body)
		}
	})

	t.Run("A link gives no write", func(t *testing.T) {
		row := linkedRow("payments", nil)
		f := newLinkedFixture(t, row)
		id := addTaskRun(t, f.tenantAgentFixture, agent.KindAgentTask, "agent:ns-payments/payments/tasks/review", linkedCreated.Add(2*time.Hour), func(s *agent.Session) {
			s.ID, s.Tenant, s.Context = *row.SessionID, "payments", taskRunContext("tenant-uid-payments")
		})
		f.source.in.Tasks = append(f.source.in.Tasks, agentTaskObject("ns-payments", "review", "payments", 0))
		if got := f.only(t, f.writer); !reflect.DeepEqual(got, shortEntry("completed")) {
			t.Fatalf("entry = %v, want the short entry", got)
		}
		for _, call := range [][2]string{
			{http.MethodGet, "/assistant/sessions/" + id},
			{http.MethodPost, "/assistant/sessions/" + id + "/cancel"},
			{http.MethodPost, "/pipelines/payments/tasks/review/runs/" + id + "/cancel"},
		} {
			if rec := f.do(t, f.writer, call[0], call[1], nil); rec.Code != http.StatusNotFound {
				t.Errorf("%s %s = %d %s, want 404", call[0], call[1], rec.Code, rec.Body)
			}
		}
		// A caller with the right on payments reaches the cancel by the same requests, so
		// only the right refuses the writer.
		f.deps.Authorizer = tenantGrant("owner-user", v1alpha1.TenantScope{Name: "payments"}, "read", "write")
		f.router = NewRouter(f.deps)
		owner := &auth.Claims{Subject: "owner-user", PreferredUsername: "owner", IssuedAt: time.Now()}
		if rec := f.do(t, owner, http.MethodGet, "/assistant/sessions/"+id, nil); rec.Code != http.StatusOK {
			t.Errorf("the session for the owner = %d %s, want 200", rec.Code, rec.Body)
		}
		if rec := f.do(t, owner, http.MethodPost, "/pipelines/payments/tasks/review/runs/"+id+"/cancel", nil); rec.Code != http.StatusAccepted {
			t.Errorf("the cancel for the owner = %d %s, want 202", rec.Code, rec.Body)
		}
	})
}

// TestDeletedSessionEntry covers a row whose session the retention deleted. The store of
// these tests holds no session, so each fact comes from the row.
func TestDeletedSessionEntry(t *testing.T) {
	t.Run("The session is gone", func(t *testing.T) {
		f := newLinkedFixture(t, linkedRow("team-a", nil))
		got := f.only(t, f.reader)
		if got["state"] != "completed" || got["startedAt"] == nil || got["endedAt"] == nil || !reflect.DeepEqual(got["result"], map[string]any{"summary": "ok"}) {
			t.Errorf("entry = %v, want the state, the times, and the result of the row", got)
		}
	})

	t.Run("A deleted session of an earlier Tenant object", func(t *testing.T) {
		f := newLinkedFixture(t, linkedRow("team-a", ofOldTenant))
		if list := f.entries(t, f.reader); list != nil {
			t.Errorf("entries = %v, want no field", list)
		}
	})

	t.Run("A deleted session of a task that was created again", func(t *testing.T) {
		row := linkedRow("team-a", nil)
		f := newLinkedFixture(t, row)
		want := f.only(t, f.reader)
		for i := range f.source.in.Tasks {
			if task := &f.source.in.Tasks[i]; task.Name == "review" {
				task.UID, task.Status.LastRun = "task-uid-new", nil
			}
		}
		if got := f.only(t, f.reader); !reflect.DeepEqual(got, want) || got["runId"] != row.SessionID.String() {
			t.Errorf("entry = %v, want the entry of before the new task %v", got, want)
		}
		if uid := f.store.agentTasks[linkedBuild][0].TaskUID; uid != "task-uid" {
			t.Errorf("task_uid = %q, want the deleted task", uid)
		}
	})

	t.Run("A deleted session that the run fence refuses", func(t *testing.T) {
		f := newLinkedFixture(t, linkedRow("team-a", startedEarlier))
		if list := f.entries(t, f.reader); list != nil {
			t.Errorf("entries = %v, want no field", list)
		}
	})

	t.Run("A deleted session and a reader without the permission", func(t *testing.T) {
		f := newLinkedFixture(t, linkedRow("payments", nil))
		if got := f.only(t, f.reader); !reflect.DeepEqual(got, shortEntry("completed")) {
			t.Errorf("entry = %v, want the short entry", got)
		}
	})

	t.Run("A deleted session with a null result", func(t *testing.T) {
		f := newLinkedFixture(t, linkedRow("team-a", func(r *recordstore.RunAgentTask) { r.Result = json.RawMessage("null") }))
		if v, ok := f.only(t, f.reader)["result"]; !ok || v != nil {
			t.Errorf("result = %v, %v, want the value null", v, ok)
		}
	})
}

// tenantGrant gives subject the verbs on the pipelines of scope alone.
func tenantGrant(subject string, scope v1alpha1.TenantScope, verbs ...string) *Authorizer {
	return testResolverAndAuthorizer([]*v1alpha1.VarroaRole{{
		ObjectMeta: metav1.ObjectMeta{Name: "granted"},
		Spec: v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{
			{Resources: []string{"pipelines"}, Verbs: verbs}, {Resources: []string{"assistant"}, Verbs: []string{"use"}},
		}},
	}}, []*v1alpha1.VarroaRoleBinding{{
		ObjectMeta: metav1.ObjectMeta{Name: "owner-b"},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: subject}}, RoleRef: "granted",
			Scope: &v1alpha1.VarroaRoleBindingScope{Tenants: []v1alpha1.TenantScope{scope}},
		},
	}})
}
