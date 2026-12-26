package controller

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

func TestBuildAssistantEgressPolicyOneRulePerProvider(t *testing.T) {
	a := keyProvider("alpha")
	a.CIDRs = []string{"192.0.2.10/32", "192.0.2.0/24"}
	b := keyProvider("beta")
	b.CIDRs = []string{"198.51.100.7/32"}
	np, missing := buildAssistantEgressPolicy(testNamespace, []v1alpha1.AssistantProvider{b, a}, nil)
	if np == nil || len(missing) != 0 {
		t.Fatalf("policy %v, missing %v", np, missing)
	}
	if len(np.Spec.Egress) != 2 {
		t.Fatalf("egress rules %d, want one per provider", len(np.Spec.Egress))
	}
	if len(np.Spec.Egress[0].To) != 2 || np.Spec.Egress[0].To[0].IPBlock.CIDR != "192.0.2.0/24" {
		t.Fatalf("first rule holds %+v, want alpha's CIDRs sorted", np.Spec.Egress[0].To)
	}
	if np.Name != assistantEgressPolicyName || np.Namespace != testNamespace {
		t.Fatalf("policy %s/%s, want %s/%s", np.Namespace, np.Name, testNamespace, assistantEgressPolicyName)
	}
}

func TestBuildAssistantEgressPolicySkipsProviderWithoutCIDRs(t *testing.T) {
	bare := keyProvider("bare")
	bare.CIDRs = nil
	np, missing := buildAssistantEgressPolicy(testNamespace, []v1alpha1.AssistantProvider{keyProvider("smoke"), bare}, nil)
	if np == nil || len(np.Spec.Egress) != 1 {
		t.Fatalf("want one rule for the provider with CIDRs, got %v", np)
	}
	if len(missing) != 1 || missing[0] != "bare (no CIDRs)" {
		t.Fatalf("missing %v, want [bare (no CIDRs)]", missing)
	}
	if np, missing := buildAssistantEgressPolicy(testNamespace, []v1alpha1.AssistantProvider{bare}, nil); np != nil || len(missing) != 1 {
		t.Fatalf("no rule must give no policy, got %v and %v", np, missing)
	}
}

func TestBuildAssistantEgressPolicyUsesEffectivePort(t *testing.T) {
	cases := []struct {
		name    string
		baseURL string
		port    int32
		want    int32
	}{
		{"https default", "https://model.test/v1", 0, 443},
		{"http default", "http://model.test/v1", 0, 80},
		{"explicit port in URL", "https://model.test:8443/v1", 0, 8443},
		{"explicit port wins", "https://model.test:8443/v1", 11434, 11434},
	}
	for _, tc := range cases {
		p := keyProvider("p")
		p.BaseURL = tc.baseURL
		p.Port = tc.port
		np, _ := buildAssistantEgressPolicy(testNamespace, []v1alpha1.AssistantProvider{p}, nil)
		if np == nil {
			t.Fatalf("%s: no policy", tc.name)
		}
		got := np.Spec.Egress[0].Ports[0].Port.IntVal
		if got != tc.want {
			t.Fatalf("%s: port %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestBuildAssistantEgressPolicySelectsBFFAndAgent(t *testing.T) {
	np, _ := buildAssistantEgressPolicy(testNamespace, []v1alpha1.AssistantProvider{keyProvider("smoke")}, nil)
	if np == nil {
		t.Fatal("no policy")
	}
	reqs := np.Spec.PodSelector.MatchExpressions
	if len(reqs) != 1 || reqs[0].Key != "app.kubernetes.io/component" || reqs[0].Operator != "In" {
		t.Fatalf("pod selector %+v", reqs)
	}
	got := map[string]bool{}
	for _, v := range reqs[0].Values {
		got[v] = true
	}
	if len(got) != 2 || !got["varroa-bff"] || !got["varroa-agent"] {
		t.Fatalf("selector values %v, want varroa-bff and varroa-agent only", reqs[0].Values)
	}
	if len(np.Spec.PolicyTypes) != 1 || np.Spec.PolicyTypes[0] != networkingv1.PolicyTypeEgress {
		t.Fatalf("policy types %v, want Egress only", np.Spec.PolicyTypes)
	}
	if np.Spec.Ingress != nil {
		t.Fatalf("policy restricts ingress: %+v", np.Spec.Ingress)
	}
}

func TestBuildAssistantEgressPolicySkipsInvalidCIDR(t *testing.T) {
	bad := keyProvider("bad")
	bad.CIDRs = []string{"not-a-cidr", "192.0.2.300/24"}
	np, missing := buildAssistantEgressPolicy(testNamespace, []v1alpha1.AssistantProvider{bad}, nil)
	if np != nil {
		t.Fatalf("a provider with only invalid CIDRs opened a rule: %+v", np.Spec.Egress)
	}
	if len(missing) != 1 || missing[0] != "bad (no CIDRs)" {
		t.Fatalf("missing %v, want [bad (no CIDRs)]", missing)
	}
	mixed := keyProvider("mixed")
	mixed.CIDRs = []string{"not-a-cidr", "192.0.2.0/24"}
	np, _ = buildAssistantEgressPolicy(testNamespace, []v1alpha1.AssistantProvider{mixed}, nil)
	if np == nil || len(np.Spec.Egress[0].To) != 1 {
		t.Fatalf("the valid CIDR of a mixed list was dropped")
	}
}

func modelService(mutate func(*corev1.Service)) *corev1.Service {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "gateway", Namespace: "models"},
		Spec: corev1.ServiceSpec{
			ClusterIP: "10.96.0.20",
			Selector:  map[string]string{"app": "gateway"},
			Ports: []corev1.ServicePort{
				{Name: "udp", Protocol: corev1.ProtocolUDP, Port: 80, TargetPort: intstr.FromInt32(9999)},
				{Name: "http", Protocol: corev1.ProtocolTCP, Port: 80, TargetPort: intstr.FromInt32(8080)},
			},
		},
	}
	if mutate != nil {
		mutate(svc)
	}
	return svc
}

func TestAssistantServiceRef(t *testing.T) {
	cases := []struct {
		baseURL string
		port    int32
		want    string
		dial    int32
	}{
		{"http://gateway.models.svc/v1", 0, "models/gateway", 80},
		{"https://gateway.models.svc.cluster.local/v1", 0, "models/gateway", 443},
		{"http://Gateway.models.svc.cluster.local.:8000/v1", 0, "models/gateway", 8000},
		{"http://gateway.models.svc:8000", 9000, "models/gateway", 8000},
		{"http://gateway.models/v1", 0, "", 0},
		{"http://gateway/v1", 0, "", 0},
		{"https://gateway.models.svc.example.test/v1", 0, "", 0},
		{"http://pod-0.gateway.models.svc/v1", 0, "", 0},
		{"http://.models.svc/v1", 0, "", 0},
		{"http://192.0.2.7:8000/v1", 0, "", 0},
		{"", 0, "", 0},
	}
	for _, tc := range cases {
		namespace, name, port, ok := assistantServiceRef(v1alpha1.AssistantProvider{BaseURL: tc.baseURL, Port: tc.port})
		if ok != (tc.want != "") {
			t.Errorf("%q: ok %v, want Service %q", tc.baseURL, ok, tc.want)
			continue
		}
		if ok && (namespace+"/"+name != tc.want || port != tc.dial) {
			t.Errorf("%q: %s/%s port %d, want %s port %d", tc.baseURL, namespace, name, port, tc.want, tc.dial)
		}
	}
}

func TestAssistantServiceRulePort(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*corev1.Service)
		want   intstr.IntOrString
	}{
		{"numeric target port", nil, intstr.FromInt32(8080)},
		{"named target port", func(s *corev1.Service) { s.Spec.Ports[1].TargetPort = intstr.FromString("http") }, intstr.FromString("http")},
		{"unset target port", func(s *corev1.Service) { s.Spec.Ports[1].TargetPort = intstr.IntOrString{} }, intstr.FromInt32(80)},
		{"headless", func(s *corev1.Service) { s.Spec.ClusterIP = corev1.ClusterIPNone }, intstr.FromInt32(80)},
	}
	for _, tc := range cases {
		got := assistantServiceRule(modelService(tc.mutate), 80)
		if got.rule == nil {
			t.Errorf("%s: no rule: %s", tc.name, got.problem)
			continue
		}
		if len(got.rule.Ports) != 1 || *got.rule.Ports[0].Port != tc.want || *got.rule.Ports[0].Protocol != corev1.ProtocolTCP {
			t.Errorf("%s: ports %+v, want TCP %s", tc.name, got.rule.Ports, tc.want.String())
		}
		// One peer carries both selectors. Two peers would open every pod of the
		// namespace.
		if len(got.rule.To) != 1 || got.rule.To[0].NamespaceSelector == nil || got.rule.To[0].PodSelector == nil ||
			got.rule.To[0].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "models" ||
			got.rule.To[0].PodSelector.MatchLabels["app"] != "gateway" {
			t.Errorf("%s: peers %+v", tc.name, got.rule.To)
		}
	}
}

func TestAssistantServiceRuleRefusesUnusableService(t *testing.T) {
	noSelector := assistantServiceRule(modelService(func(s *corev1.Service) { s.Spec.Selector = nil }), 80)
	if noSelector.rule != nil || noSelector.problem != "Service models/gateway has no pod selector" {
		t.Errorf("no selector: %+v", noSelector)
	}
	noPort := assistantServiceRule(modelService(nil), 8080)
	if noPort.rule != nil || noPort.problem != "Service models/gateway has no TCP port 8080" {
		t.Errorf("no port: %+v", noPort)
	}
}

// TestAssistantServiceRuleRefusesExternalName pins that an ExternalName Service
// gives no pod rule, even with a selector and a TCP port. Kubernetes ignores the
// selector, so the rule would open egress to pods that the provider never uses.
func TestAssistantServiceRuleRefusesExternalName(t *testing.T) {
	ext := assistantServiceRule(modelService(func(s *corev1.Service) {
		s.Spec.Type = corev1.ServiceTypeExternalName
		s.Spec.ExternalName = "llm.example.test"
		s.Spec.ClusterIP = ""
	}), 8080)
	if ext.rule != nil || ext.problem != "Service models/gateway has type ExternalName" {
		t.Errorf("external name: %+v", ext)
	}
}

// TestBuildAssistantEgressPolicyRefusesPortOutOfRange pins that no rule carries
// a port outside 1 to 65535. An object applied without validation reaches the
// builder, and the API server rejects the whole policy for one bad port.
func TestBuildAssistantEgressPolicyRefusesPortOutOfRange(t *testing.T) {
	bad := keyProvider("bad")
	bad.BaseURL = "https://model.test:65536/v1"
	explicit := keyProvider("explicit")
	explicit.Port = 70000
	zero := keyProvider("zero")
	zero.BaseURL = "http://model.test:0/v1"
	good := keyProvider("good")
	good.BaseURL = "https://model.test:8443/v1"
	np, missing := buildAssistantEgressPolicy(testNamespace, []v1alpha1.AssistantProvider{bad, explicit, zero, good}, nil)
	if np == nil || len(np.Spec.Egress) != 1 {
		t.Fatalf("want one rule for the valid provider, got %+v", np)
	}
	if got := np.Spec.Egress[0].Ports[0].Port.IntVal; got != 8443 {
		t.Fatalf("valid provider port %d, want 8443", got)
	}
	if len(missing) != 3 {
		t.Fatalf("missing %v, want three port out-of-range entries", missing)
	}
	for _, m := range missing {
		if !strings.Contains(m, "port out of range") {
			t.Fatalf("missing entry %q lacks the cause", m)
		}
	}
}

const assistantEgressGoldenPath = "testdata/assistant-egress.golden.yaml"

// TestAssistantPolicyGolden holds the bytes of the policy for a provider with a
// range, a provider with a Service, and a provider with both. Run with -update
// to write the file again after a deliberate change.
func TestAssistantPolicyGolden(t *testing.T) {
	outside := keyProvider("outside")
	outside.CIDRs = []string{"198.51.100.7/32", "192.0.2.0/24"}
	inside := keyProvider("inside")
	inside.BaseURL = "http://model.inference.svc.cluster.local:80/v1"
	inside.CIDRs = nil
	both := keyProvider("both")
	both.BaseURL = "http://model.inference.svc/v1"
	both.CIDRs = []string{"203.0.113.0/24"}
	both.Port = 8443

	store := crdstore.NewFake()
	assistantObject(t, store, outside, inside, both)
	secrets := newFakeAssistantSecrets()
	secrets.services = map[string]*corev1.Service{"inference/model": {
		ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: "inference"},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "model"},
			Ports:    []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(11434)}},
		},
	}}
	if err := reconcilerFor(store, secrets, true).Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, err := sigsyaml.Marshal(secrets.policies[egressPolicyKey()])
	if err != nil {
		t.Fatal(err)
	}
	if *updateCellNetworkPolicyGolden {
		if err := os.WriteFile(assistantEgressGoldenPath, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(assistantEgressGoldenPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("the policy changed:\n%s\nwant:\n%s", got, want)
	}
}

func TestAssistantPolicyWithReference(t *testing.T) {
	now := time.Now()
	store := crdstore.NewFake()
	crdstore.MustSeed(store, &v1alpha1.SecretsEngine{ObjectMeta: metav1.ObjectMeta{Name: "main"}, Spec: engineSpec(testEngineAddress)})
	assistantObject(t, store, keyProvider("a"))
	network := networkWith(engineServiceObject(nil))
	r := reconcilerFor(store, network, true)
	r.EngineEgress = NewEngineEgress(network, func() time.Time { return now })
	// tick returns the ports of the rules of the policy, and nil with no policy.
	tick := func(providers ...v1alpha1.AssistantProvider) []int {
		t.Helper()
		stored, err := crdstore.Get[v1alpha1.AssistantConfig](t.Context(), store, v1alpha1.AssistantConfigName, "")
		if err != nil {
			t.Fatal(err)
		}
		stored.Spec.Providers = providers
		if err := crdstore.ApplyAt(t.Context(), store, stored); err != nil {
			t.Fatal(err)
		}
		if err := r.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		np := network.policies[egressPolicyKey()]
		if np == nil {
			return nil
		}
		var ports []int
		for _, rule := range np.Spec.Egress {
			ports = append(ports, rule.Ports[0].Port.IntValue())
		}
		return ports
	}
	check := func(step string, got []int, want ...int) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("%s: the rules have the ports %v, want %v", step, got, want)
		}
	}
	check("no reference", tick(keyProvider("a"), keyProvider("b")), 443, 443)
	check("two references", tick(engineProvider("a"), engineProvider("b")), 443, 443, 8200)
	if to := network.policies[egressPolicyKey()].Spec.Egress[2].To; len(to) != 1 || to[0].PodSelector.MatchLabels["app"] != "engine" {
		t.Errorf("the engine rule has the peers %+v, want the pods of the Service", to)
	}

	// The engine rule needs no rule of a provider beside it.
	bare := engineProvider("a")
	bare.CIDRs = nil
	check("no address range", tick(bare), 8200)
	if c := egressCondition(t, store); c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, "a (no CIDRs)") {
		t.Errorf("condition %+v, want the provider with no rule", c)
	}
	check("the last reference went away", tick(keyProvider("a")), 443)

	r.EngineEgress = nil
	check("the feature off", tick(engineProvider("a")), 443)

	// A replica with no answer for the Service leaves the whole policy as it is, and
	// it writes the status.
	r.EngineEgress = NewEngineEgress(network, func() time.Time { return now })
	check("before the read fault", tick(engineProvider("a")), 443, 8200)
	r.EngineEgress = NewEngineEgress(network, func() time.Time { return now })
	network.serviceErr = context.DeadlineExceeded
	check("a read fault with no answer", tick(engineProvider("a"), engineProvider("b")), 443, 8200)
	if n := len(storedStatus(t, store).Providers); n != 2 {
		t.Errorf("the status names %d providers, want 2", n)
	}
}
