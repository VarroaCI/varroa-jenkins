package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller"
)

// The builders of a controller state. Each changes one part of a Connected
// controller.
type crOption func(*v1alpha1.Controller)

func phase(p v1alpha1.ControllerPhase) crOption {
	return func(cr *v1alpha1.Controller) { cr.Status.Phase = p }
}

func cond(typ v1alpha1.ControllerConditionType, status metav1.ConditionStatus, reason, message string) crOption {
	return func(cr *v1alpha1.Controller) {
		cr.Status.Conditions = append(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type: typ, Status: status, Reason: reason, Message: message,
			LastTransitionTime: metav1.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC),
		})
	}
}

func isTrue(typ v1alpha1.ControllerConditionType) crOption {
	return cond(typ, metav1.ConditionTrue, "", "")
}

func rollout(ro v1alpha1.RolloutStatus) crOption {
	return func(cr *v1alpha1.Controller) { cr.Status.Rollout = &ro }
}

func pendingRoll(cr *v1alpha1.Controller) {
	cr.Status.PendingPluginRoll = &v1alpha1.PendingPluginRoll{
		TargetChecksum: "aaa",
		Since:          metav1.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC),
		Changes:        []string{"+ant:1.0"},
	}
}

func automatic(cr *v1alpha1.Controller) {
	cr.Spec.ReconciliationPolicy = &v1alpha1.ReconciliationPolicy{Mode: v1alpha1.ReconciliationModeAutomatic}
}

// required is the condition of a due roll, with the cause that the operator adds.
func required(cause string) crOption {
	message := "+git:5.8, -git:5.7"
	if cause != "" {
		message += " — " + cause
	}
	return cond(v1alpha1.ConditionPluginInstallRequired, metav1.ConditionTrue, v1alpha1.ReasonPluginInstallRequired, message)
}

func TestPluginRollWait(t *testing.T) {
	const (
		connected    = v1alpha1.ControllerPhaseConnected
		provisioning = v1alpha1.ControllerPhaseProvisioning
		running      = v1alpha1.ControllerPhaseRunning
	)
	rolling := cond(v1alpha1.ConditionProvisioning, metav1.ConditionTrue, "ProvisioningStarted", controller.PluginRollStartedMessage)
	paused := rollout(v1alpha1.RolloutStatus{Paused: true})
	blocked := func(reason string) crOption {
		return cond(v1alpha1.ConditionReconcileBlocked, metav1.ConditionTrue, reason, "")
	}
	gatesUnread := required(controller.RolloutGatesUnreadCause)

	// want is the wait. An empty want is no roll.
	for _, tc := range []struct {
		name string
		opts []crOption
		want string
	}{
		{"nothing due", nil, ""},
		{"approval", []crOption{pendingRoll, required("approve the pending plugin roll")}, PluginRollWaitApproval},
		{"starts after the approval", []crOption{required("approve the pending plugin roll")}, PluginRollWaitNone},
		{"automatic mode drops the pending roll", []crOption{automatic, pendingRoll, required("")}, PluginRollWaitNone},
		{"automatic mode with no due roll", []crOption{automatic, pendingRoll}, ""},

		{"pause", []crOption{pendingRoll, required("held"), paused}, PluginRollWaitPause},
		{"pause with no approval needed", []crOption{required("held"), paused}, PluginRollWaitPause},
		{"wave", []crOption{pendingRoll, rollout(v1alpha1.RolloutStatus{Blocked: true})}, PluginRollWaitWave},
		{"unread gates", []crOption{pendingRoll, gatesUnread}, PluginRollWaitGate},
		{"unread gates after an ended pause", []crOption{pendingRoll, gatesUnread, paused}, PluginRollWaitGate},
		{"stale gate cause", []crOption{phase(provisioning), pendingRoll, gatesUnread}, PluginRollWaitApproval},
		{"version", []crOption{pendingRoll, isTrue(v1alpha1.ConditionVersionUpgradeBlocked)}, PluginRollWaitVersion},
		{"conflict", []crOption{pendingRoll, isTrue(v1alpha1.ConditionPluginConflict)}, PluginRollWaitConflict},

		{"bundle failed", []crOption{pendingRoll, isTrue(v1alpha1.ConditionBundleFailed)}, PluginRollWaitBundle},
		{"bundle stops a started roll", []crOption{phase(provisioning), required(""), rolling,
			cond(v1alpha1.ConditionBundleResolved, metav1.ConditionFalse, "", "")}, PluginRollWaitBundle},
		{"update center stops a started roll", []crOption{phase(provisioning), required(""), rolling,
			isTrue(v1alpha1.ConditionWaitingForUpdateCenter)}, PluginRollWaitUpdateCenter},
		{"update center before the approval", []crOption{phase(provisioning), pendingRoll,
			isTrue(v1alpha1.ConditionWaitingForUpdateCenter)}, PluginRollWaitUpdateCenter},
		{"stale update center condition", []crOption{phase(connected), pendingRoll,
			isTrue(v1alpha1.ConditionWaitingForUpdateCenter)}, PluginRollWaitApproval},

		{"block before the roll", []crOption{phase(provisioning), pendingRoll, blocked("CellSecretsFailed")}, PluginRollWaitBlocked},
		{"block after the roll check", []crOption{pendingRoll, blocked(v1alpha1.ReasonReconcileBlockedDesiredStatePushFailed)}, PluginRollWaitApproval},
		{"unknown plugin of a cell", []crOption{pendingRoll, blocked(v1alpha1.ReasonReconcileBlockedCellPluginUnknown)}, PluginRollWaitApproval},
		{"lost mite", []crOption{phase(running), pendingRoll}, PluginRollWaitConnect},

		{"runs with its pending roll", []crOption{phase(provisioning), pendingRoll, required(""), rolling}, PluginRollWaitNone},
		{"runs in the phase Running", []crOption{phase(running), pendingRoll, required(""), rolling}, PluginRollWaitNone},
		{"failed earlier roll", []crOption{phase(provisioning), pendingRoll, required(""), rolling,
			isTrue(v1alpha1.ConditionPluginRollFailed)}, PluginRollWaitApproval},
		{"failed roll with no pending roll", []crOption{required(""), isTrue(v1alpha1.ConditionPluginRollFailed)}, ""},
		{"start after a stop", []crOption{phase(provisioning), required(""), isTrue(v1alpha1.ConditionProvisioning)}, ""},

		{"asleep", []crOption{phase(v1alpha1.ControllerPhaseStopped), pendingRoll, paused}, PluginRollWaitApproval},
		{"asleep with a stale condition", []crOption{phase(v1alpha1.ControllerPhaseHibernated), required("")}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr := &v1alpha1.Controller{}
			phase(connected)(cr)
			for _, opt := range tc.opts {
				opt(cr)
			}
			got := PluginRoll(cr)
			if tc.want == "" {
				if got != nil {
					t.Fatalf("PluginRoll = %+v, want no roll", got)
				}
				return
			}
			if got == nil || got.Wait != tc.want {
				t.Fatalf("PluginRoll = %+v, want the wait %q", got, tc.want)
			}
			// The mark shows only while an approval acts.
			marked := slices.Contains(PendingApprovals(cr), ApprovalPlugins)
			if want := tc.want == PluginRollWaitApproval && !controllerAsleep(cr); marked != want {
				t.Errorf("marked = %v, want %v", marked, want)
			}
		})
	}
}

func TestPluginRollFields(t *testing.T) {
	build := func(opts ...crOption) *PluginRollJSON {
		cr := &v1alpha1.Controller{}
		phase(v1alpha1.ControllerPhaseConnected)(cr)
		for _, opt := range opts {
			opt(cr)
		}
		return PluginRoll(cr)
	}
	listOnly := func(cr *v1alpha1.Controller) {
		pendingRoll(cr)
		cr.Status.PendingPluginRoll.Changes = []string{"the plugin list changed"}
	}
	for _, tc := range []struct {
		name string
		got  *PluginRollJSON
		want PluginRollJSON
	}{
		{"the pending roll", build(pendingRoll, required("held"), rollout(v1alpha1.RolloutStatus{Paused: true})),
			PluginRollJSON{Wait: PluginRollWaitPause, NeedsApproval: true, Changes: []string{"+ant:1.0"}, Since: "2026-12-25T10:00:00Z"}},
		{"the condition of a roll that starts", build(required("a cause")),
			PluginRollJSON{Wait: PluginRollWaitNone, Changes: []string{"+git:5.8", "-git:5.7"}, Since: "2026-12-25T11:00:00Z"}},
		{"no line for a changed list", build(listOnly),
			PluginRollJSON{Wait: PluginRollWaitApproval, NeedsApproval: true, Since: "2026-12-25T10:00:00Z"}},
	} {
		if tc.got == nil || !reflect.DeepEqual(*tc.got, tc.want) {
			t.Errorf("%s: got %+v, want %+v", tc.name, tc.got, tc.want)
		}
	}
}

func TestPendingApprovals(t *testing.T) {
	change := func(cr *v1alpha1.Controller) { cr.Status.PendingRestart = &v1alpha1.PendingRestart{} }
	deleted := func(cr *v1alpha1.Controller) { now := metav1.Now(); cr.DeletionTimestamp = &now }
	both := []string{ApprovalConfiguration, ApprovalPlugins}
	for _, tc := range []struct {
		name string
		opts []crOption
		wait string
		want []string
	}{
		{"no change", nil, "", nil},
		{"configuration", []crOption{change}, ConfigurationWaitApproval, both[:1]},
		{"both", []crOption{change, pendingRoll}, ConfigurationWaitApproval, both},
		{"a rollout pause holds the plugins only", []crOption{change, pendingRoll, rollout(v1alpha1.RolloutStatus{Paused: true})}, ConfigurationWaitApproval, both[:1]},
		{"lost mite", []crOption{change, pendingRoll, phase(v1alpha1.ControllerPhaseRunning)}, ConfigurationWaitConnect, nil},
		{"the approved roll runs", []crOption{change, phase(v1alpha1.ControllerPhaseProvisioning)}, ConfigurationWaitConnect, nil},
		{"bundle", []crOption{change, pendingRoll, isTrue(v1alpha1.ConditionBundleFailed)}, ConfigurationWaitBundle, nil},
		{"deletion", []crOption{change, pendingRoll, deleted}, ConfigurationWaitDeletion, nil},
		{"asleep", []crOption{change, pendingRoll, func(cr *v1alpha1.Controller) { cr.Spec.PowerState = "Stopped" }}, ConfigurationWaitStart, nil},
	} {
		cr := &v1alpha1.Controller{}
		phase(v1alpha1.ControllerPhaseConnected)(cr)
		for _, opt := range tc.opts {
			opt(cr)
		}
		if got := PendingApprovals(cr); !slices.Equal(got, tc.want) {
			t.Errorf("%s: approvals = %v, want %v", tc.name, got, tc.want)
		}
		if got := ConfigurationWait(cr); got != tc.wait {
			t.Errorf("%s: wait = %q, want %q", tc.name, got, tc.wait)
		}
	}
}

// The list row and the detail serve the answers of PendingApprovals and PluginRoll.
func TestControllerResponsesServeTheApprovals(t *testing.T) {
	cr := &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: "ci", Namespace: "team-a"},
		Status:     v1alpha1.ControllerStatus{Phase: v1alpha1.ControllerPhaseConnected, PendingRestart: &v1alpha1.PendingRestart{}},
	}
	pendingRoll(cr)
	client := newFakeResourceClient()
	client.controllers = map[string]*v1alpha1.Controller{"ci": cr}
	store := storeFromFake(client)
	srv := NewServer(&Dependencies{
		Client: client, Store: store, Brood: newStoreBrood(store), Authorizer: adminTestAuthorizer(),
		OperatorNamespace: "test-ns", Logger: slog.Default(),
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/controllers", nil)
	srv.HandleControllers(w, req.WithContext(contextWithClaims(req.Context(), adminClaims)))
	var list struct {
		Items []struct {
			PendingApprovals []string `json:"pendingApprovals"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Items) != 1 || !slices.Equal(list.Items[0].PendingApprovals, []string{"configuration", "plugins"}) {
		t.Errorf("list = %s, want both approvals", w.Body)
	}

	detail := getDetail(t, srv)
	if restart, _ := detail["pendingRestart"].(map[string]any); restart["wait"] != "approval" {
		t.Errorf("detail pendingRestart = %v, want the wait approval", restart)
	}
	roll, _ := detail["pluginRoll"].(map[string]any)
	if roll["wait"] != "approval" || roll["needsApproval"] != true {
		t.Errorf("detail pluginRoll = %v, want the wait approval", roll)
	}
}
