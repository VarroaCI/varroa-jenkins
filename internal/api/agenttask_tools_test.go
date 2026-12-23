package api

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// TestCallerTask checks which run passes, and that a failed read answers 503 and
// never a refusal.
func TestCallerTask(t *testing.T) {
	id := uuid.New()
	taskCtx := auth.ContextWithAgentSession(auth.ContextWithCredential(context.Background(), auth.Credential{Kind: auth.CredentialAgentTask}), id.String())
	for name, tc := range map[string]struct {
		ctx  context.Context
		edit func(*Dependencies, *agent.Session, *snapshot.Snapshot, *fakeAgentTaskSource)
		fail error
		want int
	}{
		"a running run": {},
		"a person":      {ctx: context.Background(), want: http.StatusForbidden},
		"no session":    {ctx: auth.ContextWithCredential(context.Background(), auth.Credential{Kind: auth.CredentialAgentTask}), want: http.StatusForbidden},
		"a store fault": {fail: errors.New("down"), want: http.StatusServiceUnavailable},
		"an unsynced cache": {edit: func(_ *Dependencies, _ *agent.Session, _ *snapshot.Snapshot, src *fakeAgentTaskSource) {
			src.unsynced = true
		}, want: http.StatusServiceUnavailable},
		"a run that ended": {edit: func(_ *Dependencies, s *agent.Session, _ *snapshot.Snapshot, _ *fakeAgentTaskSource) {
			s.State = agent.StateCompleted
		}, want: http.StatusForbidden},
		"another task object": {edit: func(_ *Dependencies, _ *agent.Session, s *snapshot.Snapshot, _ *fakeAgentTaskSource) {
			s.Task.UID = "older"
		}, want: http.StatusForbidden},
		"another Tenant object": {edit: func(_ *Dependencies, _ *agent.Session, s *snapshot.Snapshot, _ *fakeAgentTaskSource) {
			s.TenantUID = "older"
		}, want: http.StatusForbidden},
		"a task not accepted": {edit: func(_ *Dependencies, _ *agent.Session, _ *snapshot.Snapshot, src *fakeAgentTaskSource) {
			src.in.MaxPerTenant = 0
		}, want: http.StatusForbidden},
	} {
		task := agentTaskObject("ns1", "review", "payments", 0)
		sess := agent.Session{ID: id, State: agent.StateRunning}
		snap := snapshot.Snapshot{Task: snapshot.Task{Namespace: "ns1", Name: "review", UID: task.UID}, Tenant: "payments", TenantUID: "tenant-uid"}
		tenant := v1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "payments", UID: "tenant-uid"},
			Spec: v1alpha1.TenantSpec{Namespaces: []string{"ns1"}, Pipelines: &v1alpha1.TenantPipelinesSpec{}}}
		src := &fakeAgentTaskSource{in: taskaccept.Input{MaxPerTenant: 5, Tenants: []v1alpha1.Tenant{tenant}, Tasks: []v1alpha1.AgentTask{task}}}
		deps := &Dependencies{Logger: quietLogger(), Assistant: &AssistantRuntime{}, AgentTaskSource: src}
		if tc.edit != nil {
			tc.edit(deps, &sess, &snap, src)
		}
		deps.TaskRun = func(context.Context, string) (agent.Session, snapshot.Snapshot, error) { return sess, snap, tc.fail }
		if tc.ctx == nil {
			tc.ctx = taskCtx
		}
		call, serr := NewServer(deps).callerTask(tc.ctx)
		got := 0
		if serr != nil {
			got = serr.Status
		}
		if got != tc.want || got == 0 && (call.sess.ID != id || call.tenant.Name != "payments") {
			t.Errorf("%s = %d %v, want %d", name, got, serr, tc.want)
		}
	}
}

// TestTaskNoteOnARun checks that a run writes no note on a run of another
// tenant, also when its principal can read that run.
func TestTaskNoteOnARun(t *testing.T) {
	f, _ := newAgentTaskFixture(t, nil)
	reader := newFakeRecordReader()
	reader.runs["own"] = recordstore.Run{RunID: "own", Cluster: "core", Tenant: "team-a", JobPath: "team-a/app", Status: "COMPLETED"}
	reader.runs["other"] = recordstore.Run{RunID: "other", Cluster: "core", Tenant: "team-m", JobPath: "team-m/app", Status: "COMPLETED"}
	poster := &recordingNotes{}
	f.deps.RecordStore, f.deps.RunNotePoster, f.deps.Authorizer = reader, poster, newBroodTestAuthorizer()
	sid := uuid.New()
	f.deps.TaskRun = func(context.Context, string) (agent.Session, snapshot.Snapshot, error) {
		return agent.Session{ID: sid, State: agent.StateRunning}, snapshot.Snapshot{
			Task: snapshot.Task{Namespace: "ns-a", Name: "review", UID: "uid-ns-a-review"}, Tenant: "team-a", TenantUID: "tenant-uid-team-a",
			Outputs: v1alpha1.AgentTaskOutputs{Notes: true},
		}, nil
	}
	ctx := auth.ContextWithAgentSession(auth.ContextWithCredential(context.Background(), auth.Credential{Kind: auth.CredentialAgentTask}), sid.String())
	claims := &auth.Claims{Subject: reviewPrincipal, Groups: []string{"admins"}}
	srv := NewServer(f.deps)
	if _, _, serr := srv.PostNote(ctx, claims, PostNoteArgs{Run: "other", Body: "x"}); serr != errTaskTenant || len(poster.posts) != 0 {
		t.Errorf("a run of another tenant = %v, posts %+v", serr, poster.posts)
	}
	_, tag, serr := srv.PostNote(ctx, claims, PostNoteArgs{Run: "own", Body: "x"})
	if serr != nil || len(poster.posts) != 1 || poster.posts[0].SessionID != sid.String() || tag != (TenantTag{Tenant: "team-a", ItemPath: "team-a"}) {
		t.Errorf("the own run = %v, posts %+v, tag %+v", serr, poster.posts, tag)
	}
}

type recordingNotes struct {
	posts []recordstore.RunNotePostRequest
}

func (r *recordingNotes) PostRunNote(_ context.Context, req recordstore.RunNotePostRequest) (recordstore.RunNotePostResponse, error) {
	r.posts = append(r.posts, req)
	return recordstore.RunNotePostResponse{Created: true}, nil
}
