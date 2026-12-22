package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/grant"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

const reviewGrantPath = "/agents/tasks/ns-a/review/unattended"

// newTaskGrantFixture holds the review task and its Tenant in a live store. The
// caller ops holds agenttasks:unattended on the cluster, and scoped holds it on
// the namespace ns-a only.
func newTaskGrantFixture(t *testing.T) (f *tenantAgentFixture, source *fakeAgentTaskSource, live *crdstore.Fake, scoped *auth.Claims) {
	t.Helper()
	f, source = newAgentTaskFixture(t, nil)
	live = crdstore.NewFake()
	crdstore.MustSeed(live, source.in.Tasks[3].DeepCopy(), source.in.Tenants[0].DeepCopy())
	f.deps.Store = live
	scoped = &auth.Claims{Subject: "scoped-user"}
	bind := func(subject string, scope *v1alpha1.VarroaRoleBindingScope) *v1alpha1.VarroaRoleBinding {
		return &v1alpha1.VarroaRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: subject},
			Spec:       v1alpha1.VarroaRoleBindingSpec{Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: subject}}, RoleRef: "grantor", Scope: scope},
		}
	}
	f.deps.Authorizer = testResolverAndAuthorizer(
		[]*v1alpha1.VarroaRole{{ObjectMeta: metav1.ObjectMeta{Name: "grantor"}, Spec: v1alpha1.VarroaRoleSpec{
			APIRules: []v1alpha1.APIRule{{Resources: []string{"agenttasks"}, Verbs: []string{"unattended"}}, {Resources: []string{"agentsessions"}, Verbs: []string{"read"}}},
		}}},
		[]*v1alpha1.VarroaRoleBinding{
			bind("ops-user", nil), bind("scoped-user", &v1alpha1.VarroaRoleBindingScope{Namespaces: []string{"ns-a"}}),
		},
	)
	return f, source, live, scoped
}

func liveReviewHash(source *fakeAgentTaskSource) string {
	return grant.Hash(&source.in.Tasks[3].Spec, source.in.Tenants[0].UID)
}

func TestPutAgentTaskUnattended(t *testing.T) {
	f, source, _, _ := newTaskGrantFixture(t)
	put := func(tools ...string) (AgentTaskUnattendedView, []string) {
		t.Helper()
		rec := f.do(t, f.ops, http.MethodPut, reviewGrantPath, map[string]any{"tools": append([]string{}, tools...), "specHash": liveReviewHash(source)})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d %s", rec.Code, rec.Body)
		}
		matchSchema(t, rec, "AgentTaskGrantResult")
		var got struct{ Unattended AgentTaskUnattendedView }
		decodeBody(t, rec, &got)
		settings, err := f.mem.GetSettings(context.Background(), agent.ScopeGlobal)
		if err != nil {
			t.Fatal(err)
		}
		stored, ok := settings.AgentTaskUnattended["ns-a/review"]
		if !ok {
			return got.Unattended, nil
		}
		if stored.By != "ops" || stored.UID != "uid-ns-a-review" || stored.Hash != liveReviewHash(source) || stored.At.IsZero() {
			t.Errorf("stored grant = %+v", stored)
		}
		return got.Unattended, stored.Tools
	}
	if v, tools := put("pull_request"); v.Reason != "PartiallyGranted" || !slices.Equal(v.Granted, []string{"pull_request"}) || !slices.Equal(tools, v.Granted) {
		t.Errorf("one tool: view = %+v, stored = %q", v, tools)
	}
	if v, tools := put("run_pipeline", "pull_request", "run_pipeline"); v.Reason != "Granted" || !slices.Equal(tools, []string{"pull_request", "run_pipeline"}) {
		t.Errorf("each tool: view = %+v, stored = %q", v, tools)
	}
	if v, tools := put(); v.Reason != "NotGranted" || len(v.Granted) != 0 || tools != nil {
		t.Errorf("empty list: view = %+v, stored = %q", v, tools)
	}
}

func TestPutAgentTaskUnattendedRefusals(t *testing.T) {
	f, source, live, scoped := newTaskGrantFixture(t)
	hash := liveReviewHash(source)
	orphan := agentTaskObject("ns-a", "orphan", "gone", 0)
	crdstore.MustSeed(live, &orphan)
	body := func(tools any, hash string) map[string]any { return map[string]any{"tools": tools, "specHash": hash} }
	one := []string{"pull_request"}
	for _, tc := range []struct {
		name   string
		claims *auth.Claims
		path   string
		body   any
		code   int
	}{
		{"tenant writer", f.writer, reviewGrantPath, body(one, hash), http.StatusForbidden},
		{"namespace-scoped operator", scoped, reviewGrantPath, body(one, hash), http.StatusForbidden},
		{"absent task", f.ops, "/agents/tasks/ns-a/none/unattended", body(one, hash), http.StatusNotFound},
		{"absent Tenant", f.ops, "/agents/tasks/ns-a/orphan/unattended", body(one, hash), http.StatusConflict},
		{"old hash", f.ops, reviewGrantPath, body(one, "old"), http.StatusConflict},
		{"old hash with an empty list", f.ops, reviewGrantPath, body([]string{}, "old"), http.StatusConflict},
		{"tool that the task does not request", f.ops, reviewGrantPath, body([]string{"restart_run"}, hash), http.StatusUnprocessableEntity},
		{"no tools", f.ops, reviewGrantPath, map[string]any{"specHash": hash}, http.StatusBadRequest},
		{"no hash", f.ops, reviewGrantPath, map[string]any{"tools": one}, http.StatusBadRequest},
	} {
		if rec := f.do(t, tc.claims, http.MethodPut, tc.path, tc.body); rec.Code != tc.code {
			t.Errorf("%s = %d %s, want %d", tc.name, rec.Code, rec.Body, tc.code)
		}
	}
	settings, err := f.mem.GetSettings(context.Background(), agent.ScopeGlobal)
	if err != nil || len(settings.AgentTaskUnattended) != 0 {
		t.Errorf("grants = %+v, %v, want none", settings.AgentTaskUnattended, err)
	}
	f.deps.Assistant = nil
	if rec := f.do(t, f.ops, http.MethodPut, reviewGrantPath, body(one, hash)); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("no assistant store = %d, want 503", rec.Code)
	}
}

func TestPutAgentTaskUnattendedReadFault(t *testing.T) {
	f, source, live, _ := newTaskGrantFixture(t)
	live.FailNext("get", v1alpha1.SchemeGroupVersion.WithResource("agenttasks"), errors.New("private cause"))
	rec := f.do(t, f.ops, http.MethodPut, reviewGrantPath, map[string]any{"tools": []string{}, "specHash": liveReviewHash(source)})
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "private cause") {
		t.Errorf("status = %d %s", rec.Code, rec.Body)
	}
}

// TestAgentTaskGrantFollowsTheReviewedTask proves that a change of the goal, and
// a new task of the same name, stop the grant, and that the route then refuses
// the old hash.
func TestAgentTaskGrantFollowsTheReviewedTask(t *testing.T) {
	for name, change := range map[string]func(*v1alpha1.AgentTask){
		"goal":     func(task *v1alpha1.AgentTask) { task.Spec.Goal = "another goal" },
		"new task": func(task *v1alpha1.AgentTask) { task.UID = "uid-new" },
	} {
		t.Run(name, func(t *testing.T) {
			f, source, live, _ := newTaskGrantFixture(t)
			old := map[string]any{"tools": []string{"pull_request"}, "specHash": liveReviewHash(source)}
			if rec := f.do(t, f.ops, http.MethodPut, reviewGrantPath, old); rec.Code != http.StatusOK {
				t.Fatalf("grant = %d %s", rec.Code, rec.Body)
			}
			change(&source.in.Tasks[3])
			crdstore.MustSeed(live, source.in.Tasks[3].DeepCopy())
			settings, err := f.mem.GetSettings(context.Background(), agent.ScopeGlobal)
			if err != nil {
				t.Fatal(err)
			}
			if granted, reason := grant.Effective(&source.in.Tasks[3], source.in.Tenants[0].UID, settings); len(granted) != 0 || reason != "SpecChanged" {
				t.Errorf("granted = %q, reason = %s, want no grant", granted, reason)
			}
			rec := f.do(t, f.ops, http.MethodPut, reviewGrantPath, old)
			if name == "goal" && rec.Code != http.StatusConflict {
				t.Errorf("grant with the old hash = %d, want 409", rec.Code)
			}
		})
	}
}
