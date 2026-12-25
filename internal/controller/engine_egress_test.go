package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

const testEngineAddress = "http://engine.secrets.svc:80"

func engineSpec(address string, cidrs ...string) v1alpha1.SecretsEngineSpec {
	return v1alpha1.SecretsEngineSpec{
		Audience: "varroa",
		Egress:   v1alpha1.SecretsEngineEgress{CIDRs: cidrs},
		OpenBao:  &v1alpha1.OpenBaoSpec{Address: address},
	}
}

func engineServiceObject(mutate func(*corev1.Service)) *corev1.Service {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "engine", Namespace: "secrets"},
		Spec: corev1.ServiceSpec{
			ClusterIP: "10.96.0.30",
			Selector:  map[string]string{"app": "engine"},
			Ports:     []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(8200)}},
		},
	}
	if mutate != nil {
		mutate(svc)
	}
	return svc
}

// networkWith returns a store that holds the Services.
func networkWith(services ...*corev1.Service) *fakeAssistantSecrets {
	f := newFakeAssistantSecrets()
	for _, s := range services {
		f.services[s.Namespace+"/"+s.Name] = s
	}
	return f
}

func TestEngineRuleNamesPodPort(t *testing.T) {
	e := NewEngineEgress(networkWith(engineServiceObject(nil)), time.Now)
	rules, problem, known := e.Rules(t.Context(), engineSpec(testEngineAddress))
	if !known || problem != "" || len(rules) != 1 {
		t.Fatalf("rules %+v, problem %q, known %v", rules, problem, known)
	}
	to, ports := rules[0].To, rules[0].Ports
	if len(to) != 1 || to[0].PodSelector.MatchLabels["app"] != "engine" ||
		to[0].NamespaceSelector.MatchLabels[corev1.LabelMetadataName] != "secrets" {
		t.Errorf("peers %+v, want the pods of the Service", to)
	}
	if len(ports) != 1 || ports[0].Port.IntValue() != 8200 || *ports[0].Protocol != corev1.ProtocolTCP {
		t.Errorf("ports %+v, want TCP 8200", ports)
	}
}

func TestEngineRuleKeepsLastGood(t *testing.T) {
	now := time.Now()
	network := networkWith(engineServiceObject(nil))
	e := NewEngineEgress(network, func() time.Time { return now })
	port := func() int {
		t.Helper()
		rules, _, known := e.Rules(t.Context(), engineSpec(testEngineAddress))
		if !known || len(rules) != 1 {
			t.Fatalf("rules %+v, known %v", rules, known)
		}
		return rules[0].Ports[0].Port.IntValue()
	}
	if got := port(); got != 8200 {
		t.Fatalf("port %d", got)
	}

	// The answer serves for 30 seconds.
	network.services["secrets/engine"] = engineServiceObject(func(s *corev1.Service) {
		s.Spec.Ports[0].TargetPort = intstr.FromInt32(8300)
	})
	now = now.Add(29 * time.Second)
	if got := port(); got != 8200 {
		t.Errorf("port %d after 29 seconds, want the answer of the cache", got)
	}

	// A read error keeps the last answer for any time.
	network.serviceErr = context.DeadlineExceeded
	now = now.Add(time.Hour)
	if got := port(); got != 8200 {
		t.Errorf("port %d after a read error, want the last answer", got)
	}

	network.serviceErr = nil
	if got := port(); got != 8300 {
		t.Errorf("port %d after the API server answers again, want 8300", got)
	}
}

func TestEngineRuleFromRange(t *testing.T) {
	network := networkWith()
	network.serviceErr = apierrors.NewForbidden(corev1.Resource("services"), "engine", errors.New("no"))
	e := NewEngineEgress(network, time.Now)
	rules, problem, known := e.Rules(t.Context(), engineSpec(testEngineAddress, "10.4.0.0/24"))
	if !known || len(rules) != 1 || rules[0].To[0].IPBlock.CIDR != "10.4.0.0/24" || rules[0].Ports[0].Port.IntValue() != 80 {
		t.Fatalf("rules %+v, known %v, want one rule to 10.4.0.0/24 on the port of the address", rules, known)
	}
	if !strings.Contains(problem, "secrets/engine") {
		t.Errorf("problem %q does not name the Service", problem)
	}
}

// TestEngineServiceNotUsable has one case for each row of the table "When the
// operator cannot use the Service".
func TestEngineServiceNotUsable(t *testing.T) {
	forbidden := apierrors.NewForbidden(corev1.Resource("services"), "engine", errors.New("no"))
	cases := []struct {
		name    string
		service *corev1.Service
		err     error
		problem string
		unknown bool
	}{
		{name: "absent", problem: "secrets/engine does not exist"},
		{name: "forbidden", err: forbidden, problem: "may not read Service secrets/engine"},
		{name: "no selector", problem: "has no pod selector", service: engineServiceObject(func(s *corev1.Service) { s.Spec.Selector = nil })},
		{name: "no such port", problem: "has no TCP port 80", service: engineServiceObject(func(s *corev1.Service) { s.Spec.Ports[0].Port = 81 })},
		{name: "external name", problem: "has type ExternalName", service: engineServiceObject(func(s *corev1.Service) { s.Spec.Type = corev1.ServiceTypeExternalName })},
		{name: "other read error with no earlier answer", err: context.DeadlineExceeded, unknown: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			network := networkWith()
			if tc.service != nil {
				network = networkWith(tc.service)
			}
			network.serviceErr = tc.err
			rules, problem, known := NewEngineEgress(network, time.Now).Rules(t.Context(), engineSpec(testEngineAddress, "10.4.0.0/24"))
			if tc.unknown {
				if known || rules != nil {
					t.Fatalf("rules %+v, known %v, want no answer", rules, known)
				}
				return
			}
			if !known || len(rules) != 1 || rules[0].To[0].IPBlock == nil {
				t.Errorf("rules %+v, known %v, want only the rule of the range", rules, known)
			}
			if !strings.Contains(problem, tc.problem) {
				t.Errorf("problem %q, want %q", problem, tc.problem)
			}
		})
	}
}

func TestEngineRuleOfAddress(t *testing.T) {
	cases := []struct {
		name, address string
		cidrs         []string
		port          int
		problem       string
	}{
		{name: "https default port", address: "https://engine.example.org", cidrs: []string{"192.0.2.7/32"}, port: 443},
		{name: "own port", address: "https://engine.example.org:8200", cidrs: []string{"192.0.2.7/32"}, port: 8200},
		{name: "no range", address: "https://engine.example.org", problem: "names no Service"},
		{name: "bad range", address: "https://engine.example.org", cidrs: []string{"192.0.2.0/33", "192.0.2.7/32"}, port: 443, problem: `"192.0.2.0/33" is not valid`},
		{name: "bad port", address: "https://engine.example.org:99999", cidrs: []string{"192.0.2.7/32"}, problem: "port"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rules, problem, known := NewEngineEgress(networkWith(), time.Now).Rules(t.Context(), engineSpec(tc.address, tc.cidrs...))
			if !known || !strings.Contains(problem, tc.problem) || (tc.problem == "" && problem != "") {
				t.Errorf("problem %q, known %v", problem, known)
			}
			switch {
			case tc.port == 0 && len(rules) != 0:
				t.Errorf("rules %+v, want none", rules)
			case tc.port != 0 && (len(rules) != 1 || len(rules[0].To) != 1 || rules[0].Ports[0].Port.IntValue() != tc.port):
				t.Errorf("rules %+v, want one range on port %d", rules, tc.port)
			}
		})
	}
}
