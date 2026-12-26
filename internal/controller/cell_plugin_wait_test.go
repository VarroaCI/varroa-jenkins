package controller

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/jenkins/items"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

const (
	declaredID     = "deploy-key"
	sameIDSecret   = "git-secret"
	sameIDValue    = "stub-value-71b0c4"
	pluginRead     = mitev1.EngineCredentialsRead
	pluginPending  = mitev1.EngineCredentialsPending
	pluginNoEngine = mitev1.EngineCredentialsUnspecified
)

// pluginCell is a Connected cell whose tenant payments declares deploy-key. The
// clock of the plugin wait moves only with after.
type pluginCell struct {
	*cellStart
	now    time.Time
	offers *offerTransport
}

// newPluginCell answers a cell that got its content while its plugin was in the
// state plugin. secret adds a Kubernetes Secret with the declared id.
func newPluginCell(t *testing.T, mode v1alpha1.ReconciliationMode, plugin mitev1.EngineCredentials, secret bool) *pluginCell {
	t.Helper()
	c := &pluginCell{cellStart: newConnectedCell(t, v1alpha1.ReconciliationModeAutomatic), now: time.Unix(1_900_000_000, 0)}
	c.rec.pluginClock = func() time.Time { return c.now }
	c.turnOn()
	c.declare(declaration(declaredID, v1alpha1.EngineCredentialUsePipeline))
	if secret {
		c.seedSecret()
	}
	c.tr.engineCredentials = plugin
	c.tick()
	c.answer(true)
	c.update(func(cr *v1alpha1.Controller) { cr.Spec.ReconciliationPolicy.Mode = mode })
	c.tick()
	if got := c.get().Status; got.Phase != v1alpha1.ControllerPhaseConnected || got.PendingRestart != nil {
		t.Fatalf("setup: phase %s, pending %+v", got.Phase, got.PendingRestart)
	}
	return c
}

func (c *pluginCell) turnOn() {
	c.offers = &offerTransport{epoch: func() int64 { return c.tr.epoch }}
	c.rec.SetSecretsState(&SecretsStateSender{Store: c.client.store, Transport: c.offers, Now: time.Now, Logger: testLogger()},
		NewEngineEgress(networkWith(), time.Now))
}

func (c *pluginCell) declare(credentials ...v1alpha1.EngineCredential) {
	c.t.Helper()
	tenant, err := crdstore.Get[v1alpha1.Tenant](c.t.Context(), c.client.store, "payments", "")
	if err != nil {
		c.t.Fatal(err)
	}
	tenant.Spec.Pipelines.Secrets = &v1alpha1.TenantSecretsSpec{Credentials: credentials}
	crdstore.MustSeed(c.client.store, tenant)
}

func (c *pluginCell) seedSecret() {
	c.t.Helper()
	seedTenantCredentialSecretIn(c.t, c.client, "payments-ns", sameIDSecret,
		map[string]string{annotationCredentialID: declaredID, annotationCredentialKind: credentialKindSecretText},
		map[string][]byte{"secret": []byte(sameIDValue)})
}

func (c *pluginCell) deleteSecret() {
	c.client.labeledSecrets = slices.DeleteFunc(c.client.labeledSecrets, func(f labeledSecretFixture) bool { return f.name == sameIDSecret })
}

// after moves the clock and runs one pass.
func (c *pluginCell) after(d time.Duration) {
	c.t.Helper()
	c.now = c.now.Add(d)
	c.tick()
}

// restartMite is a new mite process in the same pod.
func (c *pluginCell) restartMite() {
	c.tr.epoch++
	c.tr.engineCredentials = pluginPending
}

// restartOperatorProcess drops what an operator keeps only in memory.
func (c *pluginCell) restartOperatorProcess() {
	c.restartOperator()
	c.rec.pluginWaitsByCell = nil
}

// pushesSecret reports whether the last push has the Kubernetes Secret.
func (c *pluginCell) pushesSecret() bool {
	return strings.Contains(c.tr.lastDesired.ItemsYaml, sameIDValue)
}

func (c *pluginCell) warnings() []string {
	var out []string
	for _, w := range c.get().Status.Cell.TenantWarnings {
		if w.Reason == v1alpha1.TenantReasonCredentialSkipped {
			out = append(out, w.Tenant+": "+w.Message)
		}
	}
	return out
}

func (c *pluginCell) blocked() *v1alpha1.ControllerCondition {
	if cond := findCondition(c.get().Status.Conditions, v1alpha1.ConditionReconcileBlocked); cond != nil && cond.Status == metav1.ConditionTrue {
		return cond
	}
	return nil
}

func (c *pluginCell) wantWarning(when string, parts ...string) {
	c.t.Helper()
	got := c.warnings()
	if len(parts) == 0 {
		if len(got) != 0 {
			c.t.Errorf("%s: warnings %q, want none", when, got)
		}
		return
	}
	if len(got) != 1 {
		c.t.Errorf("%s: warnings %q, want one", when, got)
		return
	}
	for _, part := range append(parts, "payments: ") {
		if !strings.Contains(got[0], part) {
			c.t.Errorf("%s: warning %q, want %q in it", when, got[0], part)
		}
	}
}

func (c *pluginCell) wantBlocked(when string, want bool) {
	c.t.Helper()
	got := c.blocked()
	if (got != nil) != want || (got != nil && got.Reason != v1alpha1.ReasonReconcileBlockedCellPluginUnknown) {
		c.t.Errorf("%s: ReconcileBlocked = %+v, want it: %v", when, got, want)
	}
}

const (
	oldPluginText     = "The plugin of this cell cannot read the secrets engine. These declarations have no effect here: deploy-key. Use a newer image for the cell."
	silentPluginText  = "The plugin of this cell did not ask its mite. These declarations can have no effect here: deploy-key. Tell the operator of the cell."
	conflictPlugin    = "The plugin of this cell is not known yet. Approve again in one minute."
	unknownPluginText = "The plugin of cell ns/mine did not ask the mite for 2 minutes. The cell gets the Kubernetes Secrets with a declared id. " +
		"Use a newer image for the cell, or delete the Kubernetes Secret. Examine the start of Jenkins and the plugin varroa-mite-auth."
)

// TestSecretWithDeclaredIDIsSkipped pins that a cell whose plugin reads declarations
// gets no Kubernetes Secret with a declared id, and that the warning names both.
func TestSecretWithDeclaredIDIsSkipped(t *testing.T) {
	c := newPluginCell(t, v1alpha1.ReconciliationModeAutomatic, pluginRead, true)
	if c.pushesSecret() {
		t.Error("the cell got the Kubernetes Secret")
	}
	c.wantWarning("a known plugin", sameIDSecret, declaredID)
	c.wantBlocked("a known plugin", false)
	c.noValue()
}

// noValue fails when the status holds the value of the Secret.
func (c *pluginCell) noValue() {
	c.t.Helper()
	raw, err := json.Marshal(c.get().Status)
	if err != nil {
		c.t.Fatal(err)
	}
	if strings.Contains(string(raw), sameIDValue) {
		c.t.Error("the status holds the value")
	}
}

// TestSecretStaysForOlderPlugin pins the row of an older plugin, an older mite, and
// an older gateway: the Secret stays, and no pass waits.
func TestSecretStaysForOlderPlugin(t *testing.T) {
	c := newPluginCell(t, v1alpha1.ReconciliationModeAutomatic, pluginNoEngine, true)
	if !c.pushesSecret() {
		t.Error("the cell did not get the Kubernetes Secret")
	}
	c.wantWarning("an older plugin", oldPluginText)
	c.wantBlocked("an older plugin", false)
	sends := c.tr.sends
	c.tr.epoch++
	c.tick()
	if c.tr.sends != sends+1 {
		t.Error("a new connection of an older mite waits")
	}
	c.noValue()
}

// TestOlderPluginWarnsWithoutSecret pins that a declaration without effect gives a
// warning although no Secret has its id.
func TestOlderPluginWarnsWithoutSecret(t *testing.T) {
	c := newPluginCell(t, v1alpha1.ReconciliationModeAutomatic, pluginNoEngine, false)
	c.wantWarning("an older plugin", oldPluginText)
	c.wantBlocked("an older plugin", false)
}

// TestMiteRestartNeedsNoApproval restarts the mite of a cell in manual mode. The
// cell waits for its plugin, raises no pending change, and gets the delivered state
// after the plugin asks.
func TestMiteRestartNeedsNoApproval(t *testing.T) {
	for name, noSnapshot := range map[string]bool{"a new snapshot": false, "no snapshot": true} {
		t.Run(name, func(t *testing.T) {
			c := newPluginCell(t, v1alpha1.ReconciliationModeManual, pluginRead, true)
			sends := c.tr.sends
			c.restartMite()
			c.tr.noSnapshot = noSnapshot
			c.tick()
			c.after(30 * time.Second)
			if c.tr.sends != sends {
				t.Error("the cell got a state while its plugin is not known")
			}
			if p := c.get().Status.PendingRestart; p != nil {
				t.Errorf("pending restart %+v", p)
			}
			c.wantBlocked("the wait", false)
			if got := c.rec.nextRequeueDuration(c.get()); got > pluginWaitInterval*12/10 {
				t.Errorf("the next pass comes after %v", got)
			}
			c.tr.noSnapshot = false
			c.tr.engineCredentials = pluginRead
			c.after(15 * time.Second)
			if c.tr.sends != sends+1 || c.pushesSecret() {
				t.Errorf("%d pushes after the request of the plugin, want the delivered state one time", c.tr.sends-sends)
			}
			if p := c.get().Status.PendingRestart; p != nil {
				t.Errorf("pending restart after the wait %+v", p)
			}
		})
	}
}

// TestApprovalWaitsForPlugin approves a change while the plugin is not known. It
// gives a conflict and sends nothing before the limit, and sends the state after it.
func TestApprovalWaitsForPlugin(t *testing.T) {
	c := newPluginCell(t, v1alpha1.ReconciliationModeManual, pluginRead, true)
	c.change("")
	c.tick()
	c.restartMite()
	c.tick()
	pending := c.get().Status.PendingRestart
	if pending == nil {
		t.Fatal("the change does not wait for an approval")
	}
	sends := c.tr.sends
	err := c.rec.ApproveRestart(t.Context(), "", "ns", "mine", "approve", "")
	if !errors.Is(err, ErrCellPluginUnknown) || err.Error() != conflictPlugin {
		t.Fatalf("approve: %v", err)
	}
	if after := c.get().Status.PendingRestart; c.tr.sends != sends || after == nil || after.ContentHash != pending.ContentHash {
		t.Fatalf("%d pushes and the pending change %+v, want none and the same change", c.tr.sends-sends, after)
	}
	c.after(pluginUnknownLimit)
	if err := c.rec.ApproveRestart(t.Context(), "", "ns", "mine", "approve", ""); err != nil {
		t.Fatalf("approve after the limit: %v", err)
	}
	if c.tr.sends != sends+1 || !c.pushesSecret() || !jcascHasMessage(c.tr.lastDesired, "waiting") {
		t.Errorf("%d pushes after the limit, want the change with the Secret", c.tr.sends-sends)
	}
}

// TestPluginHoldHasALimit pins that no cell waits longer than the limit.
func TestPluginHoldHasALimit(t *testing.T) {
	t.Run("the first pass after the limit", func(t *testing.T) {
		c := newPluginCell(t, v1alpha1.ReconciliationModeAutomatic, pluginRead, true)
		sends := c.tr.sends
		c.restartMite()
		c.tick()
		c.after(pluginUnknownLimit - time.Second)
		if c.tr.sends != sends {
			t.Fatal("the cell did not wait")
		}
		c.after(time.Second)
		if c.tr.sends != sends+1 || !c.pushesSecret() {
			t.Errorf("%d pushes at the limit, want one with the Secret", c.tr.sends-sends)
		}
		c.wantBlocked("the limit", true)
		c.wantWarning("the limit", silentPluginText)
		c.noValue()
	})
	t.Run("an interval of one hour", func(t *testing.T) {
		c := newPluginCell(t, v1alpha1.ReconciliationModeAutomatic, pluginRead, true)
		c.update(func(cr *v1alpha1.Controller) {
			cr.Spec.ReconciliationPolicy.Interval = &metav1.Duration{Duration: time.Hour}
		})
		if got := c.rec.nextRequeueDuration(c.get()); got < time.Hour {
			t.Fatalf("setup: the interval is %v", got)
		}
		c.restartMite()
		c.tick()
		if got := c.rec.nextRequeueDuration(c.get()); got > pluginWaitInterval*12/10 {
			t.Errorf("the next pass of a waiting cell comes after %v", got)
		}
		c.after(pluginUnknownLimit)
		if got := c.rec.nextRequeueDuration(c.get()); got < time.Hour {
			t.Errorf("the next pass after the limit comes after %v", got)
		}
	})
	t.Run("a mite that restarts each 40 seconds", func(t *testing.T) {
		c := newPluginCell(t, v1alpha1.ReconciliationModeAutomatic, pluginRead, true)
		sends := c.tr.sends
		c.restartMite()
		c.tick()
		for range 3 {
			c.restartMite()
			c.after(40 * time.Second)
		}
		if c.tr.sends != sends+1 || !c.pushesSecret() {
			t.Errorf("%d pushes after 2 minutes, want one", c.tr.sends-sends)
		}
	})
	t.Run("a new operator process after the limit", func(t *testing.T) {
		c := newPluginCell(t, v1alpha1.ReconciliationModeAutomatic, pluginRead, true)
		c.restartMite()
		c.tick()
		c.after(pluginUnknownLimit)
		sends := c.tr.sends
		c.restartOperatorProcess()
		c.tick()
		if c.tr.sends != sends+1 {
			t.Error("the cell waits again")
		}
		c.wantBlocked("a new process", true)
		c.wantWarning("a new process", silentPluginText)
	})
	t.Run("a new pod", func(t *testing.T) {
		c := newPluginCell(t, v1alpha1.ReconciliationModeAutomatic, pluginRead, true)
		c.restartMite()
		c.tick()
		c.after(pluginUnknownLimit)
		sends := c.tr.sends
		c.newPod("pod-2")
		c.tick()
		if c.tr.sends != sends {
			t.Error("the new pod did not get its own wait")
		}
		c.wantBlocked("a new pod", false)
	})
}

// TestPluginHoldNamesTheCell pins the text of the condition, and that it carries the
// text of a failed start of Jenkins and of a failed plugin roll.
func TestPluginHoldNamesTheCell(t *testing.T) {
	c := newPluginCell(t, v1alpha1.ReconciliationModeAutomatic, pluginRead, true)
	c.restartMite()
	c.tick()
	c.after(pluginUnknownLimit)
	got := c.blocked()
	if got == nil || got.Message != unknownPluginText || c.get().Status.LastReconcileError != unknownPluginText {
		t.Fatalf("condition %+v, want %q", got, unknownPluginText)
	}
	for _, typ := range []v1alpha1.ControllerConditionType{v1alpha1.ConditionJenkinsBootFailed, v1alpha1.ConditionPluginRollFailed} {
		cr := c.get()
		cr.Status.Conditions = setCondition(cr.Status.Conditions, v1alpha1.ControllerCondition{
			Type: typ, Status: metav1.ConditionTrue, Message: "cause of " + string(typ)})
		if got := pluginUnknownMessage(cr); got != unknownPluginText+" cause of "+string(typ) {
			t.Errorf("message %q", got)
		}
	}
}

// TestUnknownPluginWarnsWithoutSecret pins that a cell with a declaration and no
// Secret never waits, and that it gets a warning after the limit and no condition.
func TestUnknownPluginWarnsWithoutSecret(t *testing.T) {
	c := newPluginCell(t, v1alpha1.ReconciliationModeAutomatic, pluginRead, false)
	sends := c.tr.sends
	c.restartMite()
	c.tick()
	if c.tr.sends != sends+1 {
		t.Error("the cell waits for its plugin")
	}
	c.wantWarning("before the limit")
	if got := c.rec.nextRequeueDuration(c.get()); got < pluginWaitInterval*12/10 {
		t.Errorf("the next pass comes after %v, want the usual interval", got)
	}
	c.after(pluginUnknownLimit)
	c.tick()
	c.wantWarning("after the limit", silentPluginText)
	c.wantBlocked("after the limit", false)
}

// TestPluginHoldStaysVisible pins that a pass with no error keeps the condition, and
// what clears it.
func TestPluginHoldStaysVisible(t *testing.T) {
	clears := map[string]func(*pluginCell){
		"a deleted Secret": (*pluginCell).deleteSecret,
		"a turn-off":       func(c *pluginCell) { c.rec.SetSecretsState(nil, nil) },
		"a request of the plugin": func(c *pluginCell) {
			c.tr.engineCredentials = pluginRead
		},
		"an older plugin": func(c *pluginCell) { c.tr.engineCredentials = pluginNoEngine },
	}
	for name, clearIt := range clears {
		t.Run(name, func(t *testing.T) {
			c := newPluginCell(t, v1alpha1.ReconciliationModeAutomatic, pluginRead, true)
			c.restartMite()
			c.tick()
			c.after(pluginUnknownLimit)
			c.tick()
			c.wantBlocked("the next pass", true)
			clearIt(c)
			c.tick()
			c.wantBlocked(name, false)
			if got := c.get().Status; got.LastReconcileError != "" {
				t.Errorf("lastReconcileError = %q", got.LastReconcileError)
			}
		})
	}
	t.Run("a lost stream", func(t *testing.T) {
		c := newPluginCell(t, v1alpha1.ReconciliationModeAutomatic, pluginRead, true)
		c.restartMite()
		c.tick()
		c.after(pluginUnknownLimit)
		c.update(func(cr *v1alpha1.Controller) { cr.Status.Phase = v1alpha1.ControllerPhaseRunning })
		c.tr.disconnected = true
		c.tick()
		if got := c.get().Status.Phase; got != v1alpha1.ControllerPhaseRunning {
			t.Fatalf("phase %s, want Running", got)
		}
		c.wantBlocked("a lost stream", true)
	})
}

// TestPluginAsksAfterTheLimit pins the way back in manual mode. The state with the
// Secret waits for an approval, and it goes away when the plugin asks.
func TestPluginAsksAfterTheLimit(t *testing.T) {
	t.Run("a plugin with the provider", func(t *testing.T) {
		c := newPluginCell(t, v1alpha1.ReconciliationModeManual, pluginRead, true)
		c.restartMite()
		c.tick()
		c.after(pluginUnknownLimit)
		if c.get().Status.PendingRestart == nil {
			t.Fatal("the state with the Secret does not wait for an approval")
		}
		sends := c.tr.sends
		c.tr.engineCredentials = pluginRead
		c.after(time.Minute)
		if p := c.get().Status.PendingRestart; p != nil {
			t.Errorf("the pending change stays: %+v", p)
		}
		if c.tr.sends != sends+1 || c.pushesSecret() {
			t.Errorf("%d pushes, want the delivered state to the new stream", c.tr.sends-sends)
		}
		c.wantBlocked("a known plugin", false)
		c.wantWarning("a known plugin", sameIDSecret, declaredID)
	})
	t.Run("a plugin with no provider", func(t *testing.T) {
		c := newPluginCell(t, v1alpha1.ReconciliationModeAutomatic, pluginRead, true)
		c.restartMite()
		c.tick()
		c.after(pluginUnknownLimit)
		c.tr.engineCredentials = pluginNoEngine
		c.after(time.Minute)
		if !c.pushesSecret() {
			t.Error("the Secret left the items")
		}
		c.wantBlocked("an older plugin", false)
		c.wantWarning("an older plugin", oldPluginText)
	})
}

// TestTaskDeclarationSkipsNothing pins that a declaration for agent tasks has no
// effect on a cell.
func TestTaskDeclarationSkipsNothing(t *testing.T) {
	c := newPluginCell(t, v1alpha1.ReconciliationModeAutomatic, pluginRead, true)
	c.declare(declaration(declaredID, v1alpha1.EngineCredentialUseAgentTask))
	c.tick()
	if !c.pushesSecret() {
		t.Error("the cell did not get the Kubernetes Secret")
	}
	c.wantWarning("a task declaration")
	c.answer(true)
	sends := c.tr.sends
	c.restartMite()
	c.tick()
	if c.tr.sends != sends+1 {
		t.Error("the cell waits for its plugin")
	}
}

// TestSameIDWithFeatureOff pins that a declaration has no effect with the feature
// off, for each answer of the mite. No pass waits, and no condition changes.
func TestSameIDWithFeatureOff(t *testing.T) {
	for _, plugin := range []mitev1.EngineCredentials{pluginNoEngine, pluginPending, pluginRead} {
		c := newPluginCell(t, v1alpha1.ReconciliationModeAutomatic, pluginRead, true)
		c.rec.SetSecretsState(nil, nil)
		c.tr.engineCredentials = plugin
		sends := c.tr.sends
		c.tr.epoch++
		c.tick()
		if c.tr.sends != sends+1 || !c.pushesSecret() {
			t.Errorf("plugin %d: %d pushes, want one with the Secret", plugin, c.tr.sends-sends)
		}
		c.after(pluginUnknownLimit)
		c.wantWarning("the feature off")
		c.wantBlocked("the feature off", false)
		if len(c.rec.pluginWaitsByCell) != 0 {
			t.Errorf("plugin %d: a clock runs with the feature off", plugin)
		}
	}
}

// TestCellWithoutDeclarationNeverWaits pins that a cell with no declaration has the
// bytes of the same cell with the feature off, apart from the field that says "on".
// Its plugin is not known in both cases.
func TestCellWithoutDeclarationNeverWaits(t *testing.T) {
	push := func(on bool) string {
		c := &pluginCell{cellStart: newConnectedCell(t, v1alpha1.ReconciliationModeAutomatic), now: time.Unix(1_900_000_000, 0)}
		c.rec.pluginClock = func() time.Time { return c.now }
		if on {
			c.turnOn()
		}
		c.seedSecret()
		c.tr.engineCredentials = pluginPending
		sends := c.tr.sends
		c.tr.epoch++
		c.tick()
		if c.tr.sends != sends+1 {
			t.Fatalf("on %v: the cell waits", on)
		}
		c.wantWarning("no declaration")
		if len(c.rec.pluginWaitsByCell) != 0 {
			t.Errorf("on %v: a clock runs", on)
		}
		d := c.tr.lastDesired
		if d.SecretsEngine != on {
			t.Errorf("secrets_engine = %v, want %v", d.SecretsEngine, on)
		}
		d.SecretsEngine, d.CommandId = false, "1"
		raw, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	if off, on := push(false), push(true); off != on {
		t.Errorf("the feature changes the state of a cell with no declaration:\n%s\nwant\n%s", on, off)
	}
}

// TestPluginWaitNeedsACell pins that a controller that is not a cell has no wait.
func TestPluginWaitNeedsACell(t *testing.T) {
	s := newApprovedStart(t, v1alpha1.ReconciliationModeAutomatic)
	c := &pluginCell{cellStart: &cellStart{s}}
	c.turnOn()
	s.tr.engineCredentials = pluginPending
	sends := s.tr.sends
	s.tr.epoch++
	s.tick()
	if s.tr.sends != sends+1 || len(s.rec.pluginWaitsByCell) != 0 || c.blocked() != nil {
		t.Errorf("%d pushes, %d clocks, condition %+v", s.tr.sends-sends, len(s.rec.pluginWaitsByCell), c.blocked())
	}
}

// TestLibraryNamesADeclaration pins that a folder library can use a declared id, for
// a plugin in each state, so a restart of the mite holds no tenant.
func TestLibraryNamesADeclaration(t *testing.T) {
	m := libraryFolderManifest(nil, gitLibraryFor(declaredID))
	for name, tc := range map[string]struct {
		projected []items.FolderCredentialEntry
		declared  map[string]string
		ok        bool
	}{
		"declared alone":               {nil, map[string]string{declaredID: credentialKindUsernamePassword}, true},
		"declared with another kind":   {nil, map[string]string{declaredID: credentialKindSecretText}, false},
		"no declaration and no Secret": {nil, nil, false},
		"a Secret that stays":          {userPassEntries(declaredID), map[string]string{declaredID: credentialKindSecretText}, true},
	} {
		if err := checkFolderLibraryCredentials(m, tc.projected, tc.declared); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestForgottenCellHasNoClock pins that the cleanup of a deleted Controller also
// removes its clock.
func TestForgottenCellHasNoClock(t *testing.T) {
	c := newPluginCell(t, v1alpha1.ReconciliationModeAutomatic, pluginRead, true)
	c.restartMite()
	c.tick()
	if len(c.rec.pluginWaitsByCell) != 1 {
		t.Fatal("no clock runs")
	}
	c.rec.forgetMite("ns", "mine")
	if len(c.rec.pluginWaitsByCell) != 0 {
		t.Error("the clock stays")
	}
}
