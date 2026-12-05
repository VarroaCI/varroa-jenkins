package mcp

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/nats-io/nats.go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/rbac"
)

// restartBrood is a controllerBrood that also serves DeletePod. Each pod
// delete appends "deletepod <cluster>" to calls. getErr and deleteErr, when
// set, answer the read and the pod delete.
type restartBrood struct {
	*controllerBrood
	getErr    error
	deleteErr error
}

func (b *restartBrood) Get(ctx context.Context, cluster, ns, name string) (*v1alpha1.Controller, error) {
	if b.getErr != nil {
		b.calls = append(b.calls, "get "+cluster)
		return nil, b.getErr
	}
	return b.controllerBrood.Get(ctx, cluster, ns, name)
}

func (b *restartBrood) DeletePod(_ context.Context, cluster, _, _ string) error {
	b.calls = append(b.calls, "deletepod "+cluster)
	return b.deleteErr
}

// approveRecorder records each ApproveRestart call as
// "<cluster> <ns> <name> <action> <hash>" and answers err.
type approveRecorder struct {
	*guardReconciler
	calls []string
	err   error
}

func (r *approveRecorder) ApproveRestart(_ context.Context, cluster, ns, name, action, hash string) error {
	r.calls = append(r.calls, strings.Join([]string{cluster, ns, name, action, hash}, " "))
	return r.err
}

// restartDeps wires an admin caller and a restartBrood. On member-b, ns/idle
// has no pending restart, and ns/held has a pending restart with the content
// hash h1.
func restartDeps(t *testing.T) (*api.Dependencies, *restartBrood, *approveRecorder, *recordingSink) {
	t.Helper()
	deps := adminDeps()
	sink := &recordingSink{}
	deps.ActivityPublisher = sink
	b := &restartBrood{controllerBrood: withControllerBrood(deps)}
	deps.Brood = b
	crdstore.MustSeed(b.member,
		&v1alpha1.Controller{ObjectMeta: metav1.ObjectMeta{Name: "idle", Namespace: "ns"}},
		&v1alpha1.Controller{
			ObjectMeta: metav1.ObjectMeta{Name: "held", Namespace: "ns"},
			Status: v1alpha1.ControllerStatus{PendingRestart: &v1alpha1.PendingRestart{
				ContentHash: "h1", Changes: []string{"config"},
			}},
		},
	)
	rec := &approveRecorder{guardReconciler: &guardReconciler{}}
	deps.Reconciler = rec
	return deps, b, rec, sink
}

// restartArgs names one controller of member-b.
func restartArgs(name string) map[string]any {
	return map[string]any{"cluster": "member-b", "namespace": "ns", "name": name}
}

// A controller with no pending restart restarts through the pod delete of
// the member, the path of POST .../restart. No approval is sent.
func TestRestartController_NoPendingRestartDeletesThePod(t *testing.T) {
	deps, b, rec, sink := restartDeps(t)
	tr := callWithClaims(t, deps, mcpAdminClaims, "restart_controller", restartArgs("idle"))
	if tr.IsError {
		t.Fatalf("tool errored: %s", toolText(tr))
	}
	if got, want := toolText(tr), "restart triggered for ns/idle"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
	if got := strings.Join(b.calls, ","); got != "get member-b,deletepod member-b" {
		t.Errorf("brood calls = %q, want a read and a pod delete on member-b", got)
	}
	if len(rec.calls) != 0 {
		t.Errorf("approvals = %v, want none", rec.calls)
	}
	if len(sink.events) != 1 || sink.events[0].Type != "controller.restarted" || sink.events[0].Cluster != "member-b" {
		t.Errorf("events = %+v, want one controller.restarted event on member-b", sink.events)
	}
}

// A controller with a pending restart gets the restart approval with the
// content hash of the read, the path of POST .../approve. No pod is deleted
// by the tool.
func TestRestartController_PendingRestartApprovesIt(t *testing.T) {
	deps, b, rec, sink := restartDeps(t)
	tr := callWithClaims(t, deps, mcpAdminClaims, "restart_controller", restartArgs("held"))
	if tr.IsError {
		t.Fatalf("tool errored: %s", toolText(tr))
	}
	if got := toolText(tr); !strings.HasPrefix(got, "pending restart approved for ns/held") {
		t.Errorf("text = %q, want the approval text", got)
	}
	if got := strings.Join(rec.calls, ","); got != "member-b ns held restart h1" {
		t.Errorf("approvals = %q, want one restart approval of h1 on member-b", got)
	}
	if got := strings.Join(b.calls, ","); got != "get member-b" {
		t.Errorf("brood calls = %q, want one read on member-b", got)
	}
	if len(sink.events) != 1 || sink.events[0].Type != "restart.approved" || sink.events[0].Cluster != "member-b" {
		t.Errorf("events = %+v, want one restart.approved event on member-b", sink.events)
	}
}

// Each path keeps the gate of its REST route: the pod delete needs
// controllers:manage, and the approval needs controllers:approve-restart. A
// caller with neither verb is refused before the read.
func TestRestartController_KeepsTheGateOfEachRESTRoute(t *testing.T) {
	const manageDenied = "access denied: missing controllers:manage permission"
	const approveDenied = "access denied: missing controllers:approve-restart permission to approve the pending restart"
	cases := []struct {
		verbs      []string
		controller string
		denied     string // empty: the call passes
		calls      string
	}{
		{[]string{"manage"}, "idle", "", "get member-b,deletepod member-b"},
		{[]string{"manage"}, "held", approveDenied, "get member-b"},
		{[]string{"approve-restart"}, "idle", manageDenied, "get member-b"},
		{[]string{"approve-restart"}, "held", "", "get member-b"},
		{[]string{"read"}, "idle", manageDenied, ""},
		{[]string{"read"}, "held", manageDenied, ""},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.verbs, "+")+"/"+tc.controller, func(t *testing.T) {
			deps, b, rec, sink := restartDeps(t)
			deps.Authorizer = controllerVerbAuthorizer(tc.verbs...)
			tr := callWithClaims(t, deps, &auth.Claims{Subject: "verb-user"}, "restart_controller", restartArgs(tc.controller))
			if got := strings.Join(b.calls, ","); got != tc.calls {
				t.Errorf("brood calls = %q, want %q", got, tc.calls)
			}
			if tc.denied == "" {
				if tr.IsError {
					t.Fatalf("tool errored: %s", toolText(tr))
				}
				return
			}
			if !tr.IsError || toolText(tr) != tc.denied {
				t.Fatalf("result = %q, want %q", toolText(tr), tc.denied)
			}
			if len(rec.calls) != 0 {
				t.Errorf("approvals = %v, want none", rec.calls)
			}
			if len(sink.events) != 0 {
				t.Errorf("events = %+v, want none", sink.events)
			}
		})
	}
}

// controllerVerbAuthorizer grants verb-user the given controllers verbs on
// every controller, cluster-wide.
func controllerVerbAuthorizer(verbs ...string) *api.Authorizer {
	roles := []*v1alpha1.VarroaRole{{
		ObjectMeta: metav1.ObjectMeta{Name: "verb-role"},
		Spec: v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{
			{Resources: []string{"controllers"}, Verbs: verbs},
		}},
	}}
	bindings := []*v1alpha1.VarroaRoleBinding{{
		ObjectMeta: metav1.ObjectMeta{Name: "verb-binding"},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "verb-user"}},
			RoleRef:  "verb-role",
		},
	}}
	return api.NewAuthorizer(rbac.NewTestResolverWithRoles(roles, bindings), false)
}

// A read, a pod delete, or an approval that no operator received names the
// missing operator of the target cluster, and no event is emitted.
func TestRestartController_NoOperatorNamesTheOperator(t *testing.T) {
	noOperator := &api.ErrClusterUnreachable{Cluster: "member-b", Err: nats.ErrNoResponders}
	cases := map[string]struct {
		controller string
		set        func(*restartBrood, *approveRecorder)
	}{
		"read":       {"idle", func(b *restartBrood, _ *approveRecorder) { b.getErr = noOperator }},
		"pod delete": {"idle", func(b *restartBrood, _ *approveRecorder) { b.deleteErr = noOperator }},
		"approval": {"held", func(_ *restartBrood, r *approveRecorder) {
			r.err = fmt.Errorf("approve restart relay: %w", nats.ErrNoResponders)
		}},
	}
	want := "failed to restart controller: no operator of cluster member-b received the request: the operator restarts or has no leader; try again later"
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			deps, b, rec, sink := restartDeps(t)
			tc.set(b, rec)
			tr := callWithClaims(t, deps, mcpAdminClaims, "restart_controller", restartArgs(tc.controller))
			if !tr.IsError || toolText(tr) != want {
				t.Fatalf("result = %q, want %q", toolText(tr), want)
			}
			if len(sink.events) != 0 {
				t.Errorf("events = %+v, want none", sink.events)
			}
		})
	}
}

// An approval that the operator refuses for changed content shows the
// operator's text, and no event is emitted.
func TestRestartController_ChangedPendingContentShowsTheRefusal(t *testing.T) {
	deps, _, rec, sink := restartDeps(t)
	rec.err = &controller.PendingRestartChangedError{Changes: []string{"rbac"}}
	tr := callWithClaims(t, deps, mcpAdminClaims, "restart_controller", restartArgs("held"))
	want := "failed to restart controller: the pending change changed (rbac); review it and approve again"
	if !tr.IsError || toolText(tr) != want {
		t.Fatalf("result = %q, want %q", toolText(tr), want)
	}
	if len(sink.events) != 0 {
		t.Errorf("events = %+v, want none", sink.events)
	}
}
