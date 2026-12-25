package mcp

import (
	"fmt"
	"strings"
	"testing"

	"github.com/nats-io/nats.go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// rollDeps is restartDeps with two more controllers on member-b. The plugin
// roll c1 of ns/roll waits for an approval, and a pause also holds the roll c1
// of ns/paused.
func rollDeps(t *testing.T) (*api.Dependencies, *restartBrood, *approveRecorder, *recordingSink) {
	t.Helper()
	deps, b, rec, sink := restartDeps(t)
	roll := func(name string, ro *v1alpha1.RolloutStatus) *v1alpha1.Controller {
		return &v1alpha1.Controller{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
			Status: v1alpha1.ControllerStatus{
				Phase:             v1alpha1.ControllerPhaseConnected,
				Rollout:           ro,
				PendingPluginRoll: &v1alpha1.PendingPluginRoll{TargetChecksum: "c1", Changes: []string{"+git:5.8", "-git:5.7"}},
			},
		}
	}
	crdstore.MustSeed(b.member, roll("roll", nil), roll("paused", &v1alpha1.RolloutStatus{Paused: true}))
	return deps, b, rec, sink
}

func rollArgs(name, checksum string) map[string]any {
	args := restartArgs(name)
	args["targetChecksum"] = checksum
	return args
}

func TestApprovePluginRoll_SendsTheApproval(t *testing.T) {
	for name, want := range map[string]string{
		"roll":   "plugin roll approved for ns/roll (+git:5.8, -git:5.7): the pod restarts",
		"paused": "plugin roll approved for ns/paused (+git:5.8, -git:5.7): the approval stays, and the roll starts after the rollout pause ends",
	} {
		t.Run(name, func(t *testing.T) {
			deps, b, rec, sink := rollDeps(t)
			tr := callWithClaims(t, deps, mcpAdminClaims, "approve_plugin_roll", rollArgs(name, "c1"))
			if tr.IsError || toolText(tr) != want {
				t.Fatalf("result = %q, want %q", toolText(tr), want)
			}
			if got := strings.Join(rec.calls, ","); got != "member-b ns "+name+" plugin-roll c1" {
				t.Errorf("approvals = %q, want one plugin-roll approval on member-b", got)
			}
			if got := strings.Join(b.calls, ","); got != "get member-b" {
				t.Errorf("brood calls = %q, want one read", got)
			}
			if len(sink.events) != 1 || sink.events[0].Type != "restart.approved" || sink.events[0].Cluster != "member-b" {
				t.Errorf("events = %+v, want one restart.approved event on member-b", sink.events)
			}
		})
	}
}

// The result names the state that the BFF decides, and each hold has a name.
func TestPluginRollOutcome(t *testing.T) {
	cr := func(change func(*v1alpha1.Controller)) *v1alpha1.Controller {
		c := &v1alpha1.Controller{Status: v1alpha1.ControllerStatus{
			Phase:             v1alpha1.ControllerPhaseConnected,
			PendingPluginRoll: &v1alpha1.PendingPluginRoll{TargetChecksum: "c1"},
			Conditions:        []v1alpha1.ControllerCondition{{Type: v1alpha1.ConditionPluginInstallRequired, Status: metav1.ConditionTrue}},
		}}
		change(c)
		return c
	}
	for name, tc := range map[string]struct {
		change func(*v1alpha1.Controller)
		want   string
	}{
		"approval": {func(*v1alpha1.Controller) {}, "the pod restarts"},
		"automatic mode": {func(c *v1alpha1.Controller) {
			c.Spec.ReconciliationPolicy = &v1alpha1.ReconciliationPolicy{Mode: v1alpha1.ReconciliationModeAutomatic}
		}, "no hold is left, and the roll starts or runs already"},
		"asleep":    {func(c *v1alpha1.Controller) { c.Spec.PowerState = "Stopped" }, "the controller is stopped or hibernated, and the roll waits for its start"},
		"lost mite": {func(c *v1alpha1.Controller) { c.Status.Phase = v1alpha1.ControllerPhaseRunning }, "the approval stays, and the roll starts after the wait for the mite ends"},
	} {
		if got := pluginRollOutcome(cr(tc.change)); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// A refused call sends no approval and emits no event.
func TestApprovePluginRoll_Refusals(t *testing.T) {
	const denied = "access denied: missing controllers:approve-restart permission"
	noOperator := fmt.Errorf("approve restart relay: %w", nats.ErrNoResponders)
	for name, tc := range map[string]struct {
		verb, controller, checksum string
		err                        error
		want                       string
		reads                      string
		approvals                  int
	}{
		"manage is not enough": {"manage", "roll", "c1", nil, denied, "", 0},
		"another roll":         {"approve-restart", "roll", "c0", nil, "changed", "get member-b", 0},
		"no checksum":          {"approve-restart", "roll", "", nil, "changed", "get member-b", 0},
		"no pending roll":      {"approve-restart", "held", "c1", nil, "no plugin roll", "get member-b", 0},
		"no operator":          {"approve-restart", "roll", "c1", noOperator, "no operator of cluster member-b received the request", "get member-b", 1},
	} {
		t.Run(name, func(t *testing.T) {
			deps, b, rec, sink := rollDeps(t)
			deps.Authorizer = controllerVerbAuthorizer(tc.verb)
			rec.err = tc.err
			tr := callWithClaims(t, deps, &auth.Claims{Subject: "verb-user"}, "approve_plugin_roll", rollArgs(tc.controller, tc.checksum))
			if !tr.IsError || !strings.Contains(toolText(tr), tc.want) {
				t.Errorf("result = %q, want an error with %q", toolText(tr), tc.want)
			}
			if got := strings.Join(b.calls, ","); got != tc.reads {
				t.Errorf("brood calls = %q, want %q", got, tc.reads)
			}
			if len(rec.calls) != tc.approvals || len(sink.events) != 0 {
				t.Errorf("approvals = %v, events = %+v", rec.calls, sink.events)
			}
		})
	}
}

// The summary of list_controllers names each change that waits.
func TestListControllers_SummaryNamesPendingApprovals(t *testing.T) {
	deps, _, _, _ := rollDeps(t)
	tr := callWithClaims(t, deps, mcpAdminClaims, "list_controllers", map[string]any{"cluster": "member-b", "namespace": "ns"})
	got := map[string]any{}
	for _, item := range decodeStructured(t, tr)["items"].([]any) {
		row := item.(map[string]any)
		got[row["name"].(string)] = row["pendingApprovals"]
	}
	// ns/held has no phase, so its mite is not connected.
	want := map[string]string{"idle": "<nil>", "held": "<nil>", "roll": "[plugins]", "paused": "<nil>"}
	for name, w := range want {
		if fmt.Sprint(got[name]) != w {
			t.Errorf("%s: pendingApprovals = %v, want %s", name, got[name], w)
		}
	}
}
