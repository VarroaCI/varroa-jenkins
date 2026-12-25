package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
	"github.com/varroaci/varroa-jenkins/internal/secrets/providers"
)

const enginePolicyKey = testNamespace + "/" + engineEgressPolicyName

// checkedEngine is a provider with one answer for each health check.
type checkedEngine struct {
	secrets.Provider
	err     error
	checks  int
	onCheck func()
}

func (c *checkedEngine) Check(context.Context) error {
	c.checks++
	if c.onCheck != nil {
		c.onCheck()
	}
	return c.err
}

type engineFixture struct {
	*EngineReconciler
	store   *crdstore.Fake
	network *fakeAssistantSecrets
	engine  *checkedEngine
	now     time.Time
}

func newEngineFixture(t *testing.T, spec v1alpha1.SecretsEngineSpec, services ...*corev1.Service) *engineFixture {
	t.Helper()
	f := &engineFixture{
		store: crdstore.NewFake(), network: networkWith(services...), engine: &checkedEngine{},
		now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC),
	}
	crdstore.MustSeed(f.store, &v1alpha1.SecretsEngine{
		ObjectMeta: metav1.ObjectMeta{Name: "main", UID: "uid-1", Generation: 1},
		Spec:       spec,
	})
	now := func() time.Time { return f.now }
	f.EngineReconciler = &EngineReconciler{
		Store: f.store, Network: f.network, Namespace: testNamespace, PolicyEnabled: true,
		Open:   func(v1alpha1.SecretsEngineSpec) (secrets.Provider, error) { return f.engine, nil },
		Egress: NewEngineEgress(f.network, now), Now: now, Logger: testLogger(),
	}
	return f
}

func (f *engineFixture) tick(t *testing.T) *v1alpha1.SecretsEngine {
	t.Helper()
	f.now = f.now.Add(30 * time.Second)
	if err := f.Tick(t.Context()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	return f.object(t)
}

func (f *engineFixture) object(t *testing.T) *v1alpha1.SecretsEngine {
	t.Helper()
	obj, err := crdstore.Get[v1alpha1.SecretsEngine](t.Context(), f.store, "main", "")
	if err != nil {
		t.Fatal(err)
	}
	return obj
}

func wantReady(t *testing.T, obj *v1alpha1.SecretsEngine, status metav1.ConditionStatus, reason, text string) {
	t.Helper()
	c := meta.FindStatusCondition(obj.Status.Conditions, v1alpha1.SecretsEngineCondReady)
	if c == nil {
		t.Fatal("no Ready condition")
	}
	if c.Status != status || c.Reason != reason || !strings.Contains(c.Message, text) {
		t.Errorf("Ready is %s/%s %q, want %s/%s with %q", c.Status, c.Reason, c.Message, status, reason, text)
	}
}

func TestEngineStatusShowsLock(t *testing.T) {
	f := newEngineFixture(t, engineSpec(testEngineAddress), engineServiceObject(nil))
	wantReady(t, f.tick(t), metav1.ConditionTrue, v1alpha1.SecretsEngineReasonReachable, "unlocked")

	failures := []struct {
		err    error
		reason string
		text   string
	}{
		{&secrets.CheckError{Err: secrets.NewError(secrets.ReasonEngineLocked), Cause: "The cause."}, v1alpha1.SecretsEngineReasonEngineLocked, "The cause."},
		{&secrets.CheckError{Err: secrets.NewError(secrets.ReasonEngineUnreachable), Cause: "The cause."}, v1alpha1.SecretsEngineReasonEngineUnreachable, "The cause."},
		{&secrets.CheckError{Err: secrets.NewError(secrets.ReasonEngineUnreachable), TLS: true, Cause: "The cause."}, v1alpha1.SecretsEngineReasonTLSFailed, "The cause."},
		{errors.New("hidden text"), v1alpha1.SecretsEngineReasonEngineUnreachable, ""},
	}
	for _, tc := range failures {
		f.engine.err = tc.err
		obj := f.tick(t)
		wantReady(t, obj, metav1.ConditionFalse, tc.reason, tc.text)
		if strings.Contains(obj.Status.Conditions[0].Message, "hidden") {
			t.Error("the message holds the text of an unknown error")
		}
	}

	f.engine.err = nil
	obj := f.tick(t)
	wantReady(t, obj, metav1.ConditionTrue, v1alpha1.SecretsEngineReasonReachable, "unlocked")
	if obj.Status.ObservedGeneration != 1 || !obj.Status.LastCheckTime.Time.Equal(f.now) {
		t.Errorf("status %+v, want the generation 1 and the time %v", obj.Status, f.now)
	}
}

func TestEngineNotChecked(t *testing.T) {
	f := newEngineFixture(t, engineSpec(testEngineAddress), engineServiceObject(nil))
	f.engine.onCheck = func() {
		wantReady(t, f.object(t), metav1.ConditionUnknown, v1alpha1.SecretsEngineReasonNotChecked, "not checked")
		if f.object(t).Status.LastCheckTime != nil {
			t.Error("the status has a time of a check before the first check")
		}
		if f.network.policies[enginePolicyKey] == nil {
			t.Error("the check runs before the policy opens its path")
		}
	}
	f.tick(t)
	if f.engine.checks != 1 {
		t.Errorf("%d checks, want 1", f.engine.checks)
	}

	// An operator that stops during the check writes no failure.
	f = newEngineFixture(t, engineSpec(testEngineAddress), engineServiceObject(nil))
	ctx, cancel := context.WithCancel(t.Context())
	f.engine.onCheck, f.engine.err = cancel, context.Canceled
	if err := f.Tick(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("tick: %v", err)
	}
	wantReady(t, f.object(t), metav1.ConditionUnknown, v1alpha1.SecretsEngineReasonNotChecked, "")
}

func TestEngineAddressRefused(t *testing.T) {
	for address, cause := range map[string]string{
		"https://[:]":                      "host",
		"https://engine.example.org:99999": "port",
	} {
		f := newEngineFixture(t, engineSpec(address, "192.0.2.7/32"))
		f.Open = providers.Open
		wantReady(t, f.tick(t), metav1.ConditionFalse, v1alpha1.SecretsEngineReasonSpecInvalid, cause)
	}
}

// TestEngineChecksRealProvider runs the reconciler with the real provider, so a
// change of one side cannot break the other.
func TestEngineChecksRealProvider(t *testing.T) {
	sealed := false
	calls := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls[r.URL.Path] = true
		if sealed {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"initialized":true,"sealed":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"initialized":true,"sealed":false}`))
	}))
	defer srv.Close()
	f := newEngineFixture(t, engineSpec(srv.URL, "127.0.0.0/8"))
	f.Open = providers.Open
	wantReady(t, f.tick(t), metav1.ConditionTrue, v1alpha1.SecretsEngineReasonReachable, "")
	sealed = true
	wantReady(t, f.tick(t), metav1.ConditionFalse, v1alpha1.SecretsEngineReasonEngineLocked, "")
	if len(calls) != 1 || !calls["/v1/sys/health"] {
		t.Errorf("calls %v, want only the health check", calls)
	}
}

func TestEngineUnchangedCheckWritesTimeOnly(t *testing.T) {
	f := newEngineFixture(t, engineSpec(testEngineAddress), engineServiceObject(nil))
	first := f.tick(t)
	gvr, err := crdstore.GVRFor[v1alpha1.SecretsEngine]()
	if err != nil {
		t.Fatal(err)
	}
	before := len(f.store.StatusPatches(gvr))
	second := f.tick(t)
	patches := f.store.StatusPatches(gvr)[before:]
	if len(patches) != 1 {
		t.Fatalf("%d status patches, want 1", len(patches))
	}
	body, err := crdstore.StatusPatchMap(gvr, patches[0].Status)
	if err != nil {
		t.Fatal(err)
	}
	if len(body) != 1 || body["lastCheckTime"] == nil {
		t.Errorf("the patch holds %v, want only lastCheckTime", body)
	}
	if second.Generation != first.Generation || len(second.Status.Conditions) != 1 ||
		!second.Status.Conditions[0].LastTransitionTime.Equal(&first.Status.Conditions[0].LastTransitionTime) {
		t.Errorf("the object changed: %+v", second)
	}
}

func TestEngineWriteKeepsOtherCondition(t *testing.T) {
	f := newEngineFixture(t, engineSpec(testEngineAddress), engineServiceObject(nil))
	// The other writer adds its fields during the check.
	f.engine.onCheck = func() {
		if _, err := crdstore.MutateStatus(t.Context(), f.store, "main", "", func(o *v1alpha1.SecretsEngine) (bool, error) {
			o.Status.Identity = &v1alpha1.SecretsEngineIdentity{Issuer: "https://varroa.example.org/api/v1/identity"}
			meta.SetStatusCondition(&o.Status.Conditions, metav1.Condition{Type: v1alpha1.SecretsEngineCondIdentityReady, Status: metav1.ConditionTrue, Reason: "KeysPresent"})
			return true, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	obj := f.tick(t)
	wantReady(t, obj, metav1.ConditionTrue, v1alpha1.SecretsEngineReasonReachable, "")
	if obj.Status.Identity == nil || !meta.IsStatusConditionTrue(obj.Status.Conditions, v1alpha1.SecretsEngineCondIdentityReady) {
		t.Errorf("the write of Ready removed the fields of the other writer: %+v", obj.Status)
	}
}

func TestEnginePolicy(t *testing.T) {
	f := newEngineFixture(t, engineSpec(testEngineAddress), engineServiceObject(nil))
	f.tick(t)
	np := f.network.policies[enginePolicyKey]
	if np == nil || len(np.Spec.Egress) != 1 || np.Spec.Egress[0].Ports[0].Port.IntValue() != 8200 {
		t.Fatalf("policy %+v, want one rule on the port of the pods", np)
	}
	if got := np.Spec.PodSelector.MatchLabels["app.kubernetes.io/component"]; got != "varroa-operator" || len(np.Spec.Ingress) != 0 {
		t.Errorf("the policy selects %q, want only the operator", got)
	}

	// A replica that just started has no last answer, and leaves the policy.
	f.Egress = NewEngineEgress(f.network, f.Now)
	f.network.serviceErr = context.DeadlineExceeded
	f.tick(t)
	if f.network.policies[enginePolicyKey] == nil {
		t.Error("a read error removed the policy")
	}

	// An absent Service gives no rule, and the message names it.
	f.network.serviceErr = nil
	delete(f.network.services, "secrets/engine")
	wantReady(t, f.tick(t), metav1.ConditionTrue, v1alpha1.SecretsEngineReasonReachable, "secrets/engine does not exist")
	if f.network.policies[enginePolicyKey] != nil {
		t.Error("the policy stays with no rule")
	}

	f.network.services["secrets/engine"] = engineServiceObject(nil)
	f.tick(t)
	f.PolicyEnabled = false
	f.tick(t)
	if f.network.policies[enginePolicyKey] != nil {
		t.Error("the policy stays with networkPolicy.enabled false")
	}
}

func TestEngineObjectRemoved(t *testing.T) {
	f := newEngineFixture(t, engineSpec(testEngineAddress), engineServiceObject(nil))
	f.tick(t)
	if err := crdstore.Delete[v1alpha1.SecretsEngine](t.Context(), f.store, "main", ""); err != nil {
		t.Fatal(err)
	}
	if err := f.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.network.policies[enginePolicyKey] != nil {
		t.Error("the policy stays after the object is gone")
	}
}

func TestEngineFeatureOff(t *testing.T) {
	f := newEngineFixture(t, engineSpec(testEngineAddress), engineServiceObject(nil))
	f.tick(t)
	checks := f.engine.checks
	if err := DeleteEnginePolicy(t.Context(), f.network, testNamespace); err != nil {
		t.Fatal(err)
	}
	if f.network.policies[enginePolicyKey] != nil {
		t.Error("the policy stays with the feature off")
	}
	if f.engine.checks != checks || f.network.writes != 0 {
		t.Error("the operator calls the engine or writes a Secret with the feature off")
	}
}

// coreAnswer is the answer of the core cluster in a test of a member.
type coreAnswer struct {
	reply identity.Reply
	err   error
}

func (c *coreAnswer) PublicKeys(context.Context) (identity.Reply, error) { return c.reply, c.err }

func newMemberFixture(t *testing.T, core *coreAnswer) *keyFixture {
	t.Helper()
	f := newKeyFixture(t)
	f.Keys, f.Issuer, f.Core = nil, "", core
	return f
}

func TestMemberWithNoCore(t *testing.T) {
	core := &coreAnswer{err: identity.ErrUnavailable}
	f := newMemberFixture(t, core)
	obj := f.tick(t)
	wantIdentityReady(t, obj, metav1.ConditionFalse, v1alpha1.SecretsEngineReasonCoreUnavailable, "secretsEngine.enabled")
	wantReady(t, obj, metav1.ConditionTrue, v1alpha1.SecretsEngineReasonReachable, "")

	// The keys of an earlier answer stay.
	core.reply = identity.Reply{Issuer: testIdentityIssuer, Audience: "varroa", Keys: []identity.PublicKey{{KID: "k1", State: "current", PEM: "pem"}}}
	core.err = nil
	f.tick(t)
	core.reply, core.err = identity.Reply{}, identity.ErrUnavailable
	obj = f.tick(t)
	wantIdentityReady(t, obj, metav1.ConditionFalse, v1alpha1.SecretsEngineReasonCoreUnavailable, "")
	if got := kids(t, obj); len(got) != 1 || got[0] != "k1" || obj.Status.Identity.Issuer != testIdentityIssuer {
		t.Errorf("identity %+v, want the last answer of the core", obj.Status.Identity)
	}
	if n := len(f.client.Actions()); n != 0 {
		t.Errorf("%d calls for the key Secret on a member", n)
	}
}

func TestMemberShowsCoreKeys(t *testing.T) {
	since := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	core := &coreAnswer{reply: identity.Reply{Issuer: testIdentityIssuer, Audience: "varroa", Keys: []identity.PublicKey{
		{KID: "k1", State: "current", PEM: "pem-1", Since: since}, {KID: "k2", State: "next", PEM: "pem-2", Since: since},
	}}}
	f := newMemberFixture(t, core)
	obj := f.tick(t)
	wantIdentityReady(t, obj, metav1.ConditionTrue, v1alpha1.SecretsEngineReasonKeysPublished, "core cluster")
	if got := kids(t, obj); len(got) != 2 || got[0] != "k1" || got[1] != "k2" {
		t.Errorf("keys %v, want the keys of the core", got)
	}
	if id := obj.Status.Identity; id.Issuer != testIdentityIssuer || id.Keys[0].PublicKeyPEM != "pem-1" || !id.Keys[0].Since.Time.Equal(since) {
		t.Errorf("identity %+v", id)
	}
	if c := meta.FindStatusCondition(obj.Status.Conditions, v1alpha1.SecretsEngineCondIdentityReady); strings.Contains(c.Message, "Warning") {
		t.Errorf("a warning for the same audience: %q", c.Message)
	}

	core.reply.Audience = "builds"
	wantIdentityReady(t, f.tick(t), metav1.ConditionTrue, v1alpha1.SecretsEngineReasonKeysPublished,
		`Warning: the audience of this object is "varroa", but the core cluster signs for "builds"`)
}
