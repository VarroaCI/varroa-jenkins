package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

func egressPolicyKey() string { return testNamespace + "/" + assistantEgressPolicyName }

func reconcilerFor(store crdstore.Backend, secrets *fakeAssistantSecrets, enabled bool) *AssistantReconciler {
	return &AssistantReconciler{
		Store: store, Secrets: secrets, Namespace: testNamespace,
		NetworkPolicyEnabled: enabled, Logger: testLogger(),
	}
}

func storedStatus(t *testing.T, store crdstore.Backend) v1alpha1.AssistantConfigStatus {
	t.Helper()
	obj, err := crdstore.Get[v1alpha1.AssistantConfig](context.Background(), store, v1alpha1.AssistantConfigName, "")
	if err != nil {
		t.Fatalf("get assistant config: %v", err)
	}
	return obj.Status
}

func TestReconcilePrunesKeyOfRemovedProvider(t *testing.T) {
	store := crdstore.NewFake()
	assistantObject(t, store, keyProvider("smoke"))
	secrets := newFakeAssistantSecrets()
	secrets.secrets[testNamespace+"/"+v1alpha1.AssistantKeySecretName] = keySecret(true, map[string]string{"smoke": "sk-keep", "gone": "sk-drop"})
	if err := reconcilerFor(store, secrets, true).Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	data := secrets.secrets[testNamespace+"/"+v1alpha1.AssistantKeySecretName].Data
	if _, ok := data["gone"]; ok {
		t.Fatalf("key of a removed provider survived: %v", data)
	}
	if string(data["smoke"]) != "sk-keep" {
		t.Fatalf("key of a listed provider was removed: %v", data)
	}
}

// TestReconcilePrunesKeyOfProviderWithoutAPIKeyAuth pins that a listed provider
// with auth none loses a key that was stored for it.
func TestReconcilePrunesKeyOfProviderWithoutAPIKeyAuth(t *testing.T) {
	store := crdstore.NewFake()
	keyless := keyProvider("smoke")
	keyless.Auth = v1alpha1.AssistantAuthNone
	assistantObject(t, store, keyless)
	secrets := newFakeAssistantSecrets()
	secrets.secrets[testNamespace+"/"+v1alpha1.AssistantKeySecretName] = keySecret(true, map[string]string{"smoke": "sk-stale"})
	if err := reconcilerFor(store, secrets, true).Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if _, ok := secrets.secrets[testNamespace+"/"+v1alpha1.AssistantKeySecretName].Data["smoke"]; ok {
		t.Fatalf("key of a provider with auth none survived")
	}
}

// TestReconcileKeepsKeyStoredDuringTick pins the read order of a tick. A key
// that a responder stores while the tick runs belongs to a provider that is
// listed by then. The prune must keep it.
func TestReconcileKeepsKeyStoredDuringTick(t *testing.T) {
	store := crdstore.NewFake()
	assistantObject(t, store, keyProvider("smoke"))
	secrets := newFakeAssistantSecrets()
	secrets.secrets[testNamespace+"/"+v1alpha1.AssistantKeySecretName] = keySecret(true, map[string]string{"smoke": "sk-first"})
	secrets.beforeRead = func() {
		// The responder path: list a new provider, then store its key.
		cur, err := crdstore.Get[v1alpha1.AssistantConfig](context.Background(), store, v1alpha1.AssistantConfigName, "")
		if err != nil {
			t.Fatalf("read config in hook: %v", err)
		}
		cur.Spec.Providers = append(cur.Spec.Providers, keyProvider("added"))
		if err := crdstore.ApplyAt[v1alpha1.AssistantConfig](context.Background(), store, cur); err != nil {
			t.Fatalf("list provider in hook: %v", err)
		}
		secrets.secrets[testNamespace+"/"+v1alpha1.AssistantKeySecretName].Data["added"] = []byte("sk-added")
		secrets.beforeRead = nil
	}
	if err := reconcilerFor(store, secrets, true).Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if string(secrets.secrets[testNamespace+"/"+v1alpha1.AssistantKeySecretName].Data["added"]) != "sk-added" {
		t.Fatalf("the tick removed the key of a provider that was listed during the tick")
	}
}

// TestReconcileAdoptsUnlabelledSecret pins that a Secret created by hand gets
// the operator labels, and that only its listed keys survive.
func TestReconcileAdoptsUnlabelledSecret(t *testing.T) {
	store := crdstore.NewFake()
	assistantObject(t, store, keyProvider("smoke"))
	secrets := newFakeAssistantSecrets()
	secrets.secrets[testNamespace+"/"+v1alpha1.AssistantKeySecretName] = keySecret(false, map[string]string{"smoke": "sk-hand", "stray": "sk-stray"})
	if err := reconcilerFor(store, secrets, true).Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	s := secrets.secrets[testNamespace+"/"+v1alpha1.AssistantKeySecretName]
	if s.Labels["app.kubernetes.io/managed-by"] != "varroa-operator" {
		t.Fatalf("hand-made Secret was not adopted: %v", s.Labels)
	}
	if string(s.Data["smoke"]) != "sk-hand" {
		t.Fatalf("listed key of the adopted Secret was lost")
	}
	if _, ok := s.Data["stray"]; ok {
		t.Fatalf("unlisted key of the adopted Secret survived")
	}
}

// TestReconcileKeepsSecretWithoutObject pins that a missing AssistantConfig
// never removes a stored credential.
func TestReconcileKeepsSecretWithoutObject(t *testing.T) {
	store := crdstore.NewFake()
	secrets := newFakeAssistantSecrets()
	secrets.secrets[testNamespace+"/"+v1alpha1.AssistantKeySecretName] = keySecret(true, map[string]string{"smoke": "sk-kept"})
	if err := reconcilerFor(store, secrets, true).Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if string(secrets.secrets[testNamespace+"/"+v1alpha1.AssistantKeySecretName].Data["smoke"]) != "sk-kept" {
		t.Fatalf("a missing object removed a stored key")
	}
}

func TestReconcileAppliesEgressPolicy(t *testing.T) {
	store := crdstore.NewFake()
	assistantObject(t, store, keyProvider("smoke"))
	secrets := newFakeAssistantSecrets()
	if err := reconcilerFor(store, secrets, true).Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if secrets.policies[egressPolicyKey()] == nil {
		t.Fatalf("egress policy was not applied")
	}
}

func TestReconcileDeletesPolicyWhenNetworkPolicyOff(t *testing.T) {
	store := crdstore.NewFake()
	assistantObject(t, store, keyProvider("smoke"))
	secrets := newFakeAssistantSecrets()
	secrets.policies[egressPolicyKey()] = &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: assistantEgressPolicyName, Namespace: testNamespace}}
	if err := reconcilerFor(store, secrets, false).Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if secrets.policies[egressPolicyKey()] != nil {
		t.Fatalf("egress policy survived with network policy off")
	}
}

func TestReconcileDeletesPolicyWhenNoRule(t *testing.T) {
	store := crdstore.NewFake()
	noCIDR := keyProvider("smoke")
	noCIDR.CIDRs = nil
	assistantObject(t, store, noCIDR)
	secrets := newFakeAssistantSecrets()
	secrets.policies[egressPolicyKey()] = &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: assistantEgressPolicyName, Namespace: testNamespace}}
	if err := reconcilerFor(store, secrets, true).Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if secrets.policies[egressPolicyKey()] != nil {
		t.Fatalf("egress policy survived with no rule")
	}
}

// TestReconcileWritesStatusKeySet pins the key state that the dashboard reads.
func TestReconcileWritesStatusKeySet(t *testing.T) {
	store := crdstore.NewFake()
	assistantObject(t, store, keyProvider("smoke"), keyProvider("other"))
	secrets := newFakeAssistantSecrets()
	secrets.secrets[testNamespace+"/"+v1alpha1.AssistantKeySecretName] = keySecret(true, map[string]string{"smoke": "sk-set"})
	if err := reconcilerFor(store, secrets, true).Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	status := storedStatus(t, store)
	got := map[string]bool{}
	for _, p := range status.Providers {
		got[p.Name] = p.KeySet
	}
	if !got["smoke"] || got["other"] {
		t.Fatalf("keySet per provider: %v, want smoke true and other false", got)
	}
}

// engineProvider is a listed provider whose key is in the secrets engine.
func engineProvider(name string) v1alpha1.AssistantProvider {
	p := keyProvider(name)
	p.EngineRef = &v1alpha1.AssistantEngineRef{Engine: "main", Role: "models", Path: "secret/models/" + name, Field: "key"}
	return p
}

func TestReferenceRemovesStoredKey(t *testing.T) {
	store := crdstore.NewFake()
	assistantObject(t, store, engineProvider("smoke"), keyProvider("other"))
	secrets := newFakeAssistantSecrets()
	secrets.secrets[testNamespace+"/"+v1alpha1.AssistantKeySecretName] = keySecret(true, map[string]string{"smoke": "sk-drop", "other": "sk-keep"})
	if err := reconcilerFor(store, secrets, true).Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	data := secrets.secrets[testNamespace+"/"+v1alpha1.AssistantKeySecretName].Data
	if len(data) != 1 || string(data["other"]) != "sk-keep" {
		t.Errorf("the Secret has %d keys, want the key of the other provider alone", len(data))
	}
	for _, p := range storedStatus(t, store).Providers {
		if p.KeySet != (p.Name == "other") {
			t.Errorf("keySet of %s is %v", p.Name, p.KeySet)
		}
	}
}

// TestReconcileConditionNamesProviderWithoutCIDRs pins the EgressReady condition
// when a listed provider has no CIDRs.
func TestReconcileConditionNamesProviderWithoutCIDRs(t *testing.T) {
	store := crdstore.NewFake()
	missing := keyProvider("lonely")
	missing.CIDRs = nil
	assistantObject(t, store, keyProvider("smoke"), missing)
	secrets := newFakeAssistantSecrets()
	if err := reconcilerFor(store, secrets, true).Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	status := storedStatus(t, store)
	var cond *metav1.Condition
	for i := range status.Conditions {
		if status.Conditions[i].Type == v1alpha1.AssistantConfigCondEgressReady {
			cond = &status.Conditions[i]
		}
	}
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != v1alpha1.AssistantEgressReasonMissing {
		t.Fatalf("EgressReady condition %+v, want False ProviderEgressMissing", cond)
	}
	if !strings.Contains(cond.Message, "lonely") || strings.Contains(cond.Message, "smoke") {
		t.Fatalf("condition message %q must name only lonely", cond.Message)
	}
	// The policy still renders for the provider that has CIDRs.
	if secrets.policies[egressPolicyKey()] == nil {
		t.Fatalf("policy for the provider with CIDRs was not applied")
	}
}

func egressCondition(t *testing.T, store crdstore.Backend) metav1.Condition {
	t.Helper()
	for _, c := range storedStatus(t, store).Conditions {
		if c.Type == v1alpha1.AssistantConfigCondEgressReady {
			return c
		}
	}
	t.Fatal("no EgressReady condition")
	return metav1.Condition{}
}

func serviceProvider(cidrs ...string) v1alpha1.AssistantProvider {
	p := keyProvider("local")
	p.BaseURL = "http://gateway.models.svc/v1"
	p.CIDRs = cidrs
	return p
}

// TestReconcileOpensServiceProvider pins that a provider whose base URL names a
// Service needs no CIDRs, and that its CIDRs still give their own rule.
func TestReconcileOpensServiceProvider(t *testing.T) {
	for _, cidrs := range [][]string{nil, {"10.96.0.20/32"}} {
		store := crdstore.NewFake()
		assistantObject(t, store, serviceProvider(cidrs...))
		secrets := newFakeAssistantSecrets()
		secrets.services["models/gateway"] = modelService(nil)
		if err := reconcilerFor(store, secrets, true).Tick(context.Background()); err != nil {
			t.Fatalf("tick: %v", err)
		}
		np := secrets.policies[egressPolicyKey()]
		if np == nil || len(np.Spec.Egress) != 1+len(cidrs) {
			t.Fatalf("cidrs %v: policy %+v, want the Service rule and one rule for the CIDRs", cidrs, np)
		}
		last := np.Spec.Egress[len(np.Spec.Egress)-1]
		if last.To[0].PodSelector == nil || last.Ports[0].Port.IntValue() != 8080 {
			t.Fatalf("cidrs %v: rule %+v, want the pods of the Service on 8080", cidrs, last)
		}
		cond := egressCondition(t, store)
		if cond.Status != metav1.ConditionTrue || !strings.Contains(cond.Message, "does not test the connection") {
			t.Fatalf("cidrs %v: condition %+v", cidrs, cond)
		}
	}
}

// TestReconcileNamesUnresolvedService pins that CIDRs do not hide a Service that
// gives no rule, and that another provider keeps its rule.
func TestReconcileNamesUnresolvedService(t *testing.T) {
	cases := map[string]error{
		"Service models/gateway does not exist":            nil,
		"the operator may not read Service models/gateway": apierrors.NewForbidden(corev1.Resource("services"), "gateway", errors.New("denied")),
	}
	for want, serviceErr := range cases {
		store := crdstore.NewFake()
		assistantObject(t, store, keyProvider("smoke"), serviceProvider("10.96.0.20/32"))
		secrets := newFakeAssistantSecrets()
		secrets.serviceErr = serviceErr
		if err := reconcilerFor(store, secrets, true).Tick(context.Background()); err != nil {
			t.Fatalf("tick: %v", err)
		}
		cond := egressCondition(t, store)
		if cond.Status != metav1.ConditionFalse || cond.Reason != v1alpha1.AssistantEgressReasonMissing ||
			cond.Message != "no egress rule for provider(s): local ("+want+")" {
			t.Fatalf("condition %+v, want local with %q", cond, want)
		}
		if np := secrets.policies[egressPolicyKey()]; np == nil || len(np.Spec.Egress) != 2 {
			t.Fatalf("policy %+v, want the two CIDR rules", np)
		}
	}
}

// TestReconcileNamesExternalNameService pins that an ExternalName Service gives
// a missing-rule status that names the Service and its type, and that the
// CIDR rules stay in the policy.
func TestReconcileNamesExternalNameService(t *testing.T) {
	store := crdstore.NewFake()
	assistantObject(t, store, keyProvider("smoke"), serviceProvider("10.96.0.20/32"))
	secrets := newFakeAssistantSecrets()
	secrets.services["models/gateway"] = modelService(func(s *corev1.Service) {
		s.Spec.Type = corev1.ServiceTypeExternalName
		s.Spec.ExternalName = "llm.example.test"
		s.Spec.ClusterIP = ""
	})
	if err := reconcilerFor(store, secrets, true).Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	cond := egressCondition(t, store)
	want := "no egress rule for provider(s): local (Service models/gateway has type ExternalName)"
	if cond.Status != metav1.ConditionFalse || cond.Reason != v1alpha1.AssistantEgressReasonMissing || cond.Message != want {
		t.Fatalf("condition %+v, want %q", cond, want)
	}
	if np := secrets.policies[egressPolicyKey()]; np == nil || len(np.Spec.Egress) != 2 {
		t.Fatalf("policy %+v, want the two CIDR rules", np)
	}
}

// TestReconcileKeepsPolicyOnServiceReadFault pins that a short API fault leaves
// the live policy as it is.
func TestReconcileKeepsPolicyOnServiceReadFault(t *testing.T) {
	store := crdstore.NewFake()
	assistantObject(t, store, serviceProvider())
	secrets := newFakeAssistantSecrets()
	live := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: assistantEgressPolicyName, Namespace: testNamespace}}
	secrets.policies[egressPolicyKey()] = live
	secrets.serviceErr = apierrors.NewServiceUnavailable("down")
	if err := reconcilerFor(store, secrets, true).Tick(context.Background()); err == nil {
		t.Fatal("tick hid the read fault")
	}
	if secrets.policies[egressPolicyKey()] != live {
		t.Fatal("the read fault changed the live policy")
	}
}

func TestReconcileDeletesPolicyWhenDisabledDespiteServiceReadFault(t *testing.T) {
	store := crdstore.NewFake()
	assistantObject(t, store, serviceProvider())
	secrets := newFakeAssistantSecrets()
	live := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: assistantEgressPolicyName, Namespace: testNamespace}}
	secrets.policies[egressPolicyKey()] = live
	secrets.serviceErr = apierrors.NewServiceUnavailable("down")
	if err := reconcilerFor(store, secrets, false).Tick(context.Background()); err != nil {
		t.Fatalf("a disabled policy read a Service: %v", err)
	}
	if _, ok := secrets.policies[egressPolicyKey()]; ok {
		t.Fatal("the disabled policy stayed in place after a Service read fault")
	}
}
