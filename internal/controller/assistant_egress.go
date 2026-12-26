package controller

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// assistantEgressPolicyName names the NetworkPolicy that opens the assistant's
// model-provider addresses. It lives in the release namespace.
const assistantEgressPolicyName = "varroa-assistant-egress"

// assistantEgressComponents are the pods that call a model provider: the BFF
// and the Tenant agent runner.
var assistantEgressComponents = []string{"varroa-bff", "varroa-agent"}

// assistantServiceEgress is the egress of one provider whose base URL names a
// Service. Exactly one of rule and problem is set.
type assistantServiceEgress struct {
	rule *networkingv1.NetworkPolicyEgressRule
	// problem says why the Service gives no rule.
	problem string
}

// assistantServiceRef answers the Service that a provider's base URL names, and
// the port that a client dials. ok is false when the host is not
// <service>.<namespace>.svc or <service>.<namespace>.svc.cluster.local. A
// shorter host can be a public name, so it is never read as a Service.
func assistantServiceRef(p v1alpha1.AssistantProvider) (namespace, name string, port int32, ok bool) {
	namespace, name, ok = serviceOfURL(p.BaseURL)
	if !ok {
		return "", "", 0, false
	}
	// Port of the provider overrides the CIDR rule only. The client always
	// dials the port of the base URL.
	p.Port = 0
	return namespace, name, p.EffectivePort(), true
}

// serviceOfURL answers the Service that the host of a URL names, with the rule
// of assistantServiceRef.
func serviceOfURL(rawURL string) (namespace, name string, ok bool) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", "", false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	host = strings.TrimSuffix(host, ".cluster.local")
	labels := strings.Split(host, ".")
	if len(labels) != 3 || labels[2] != "svc" {
		return "", "", false
	}
	for _, l := range labels[:2] {
		if len(validation.IsDNS1123Label(l)) > 0 {
			return "", "", false
		}
	}
	return labels[1], labels[0], true
}

// assistantServiceRule renders the rule to the pods behind a Service. A network
// plugin can match a packet after kube-proxy rewrites the Service address, so
// the rule names the pods and their target port, not the Service address and
// its port. A headless Service has no rewrite, so its rule takes the dialed
// port. A Service with no selector gives no rule, because an empty pod selector
// opens every pod of the namespace.
func assistantServiceRule(svc *corev1.Service, port int32) assistantServiceEgress {
	ref := svc.Namespace + "/" + svc.Name
	// An ExternalName Service has no endpoints. Its selector is ignored, and
	// the name resolves to the target outside the cluster.
	if svc.Spec.Type == corev1.ServiceTypeExternalName {
		return assistantServiceEgress{problem: fmt.Sprintf("Service %s has type ExternalName", ref)}
	}
	if len(svc.Spec.Selector) == 0 {
		return assistantServiceEgress{problem: fmt.Sprintf("Service %s has no pod selector", ref)}
	}
	target := intstr.FromInt32(port)
	if svc.Spec.ClusterIP != corev1.ClusterIPNone {
		found := false
		for _, sp := range svc.Spec.Ports {
			if sp.Port != port || (sp.Protocol != "" && sp.Protocol != corev1.ProtocolTCP) {
				continue
			}
			found = true
			if sp.TargetPort != (intstr.IntOrString{}) {
				target = sp.TargetPort
			}
			break
		}
		if !found {
			return assistantServiceEgress{problem: fmt.Sprintf("Service %s has no TCP port %d", ref, port)}
		}
	}
	selector := make(map[string]string, len(svc.Spec.Selector))
	for k, v := range svc.Spec.Selector {
		selector[k] = v
	}
	tcp := corev1.ProtocolTCP
	return assistantServiceEgress{rule: &networkingv1.NetworkPolicyEgressRule{
		To: []networkingv1.NetworkPolicyPeer{{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: svc.Namespace}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: selector},
		}},
		Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &target}},
	}}
}

// serviceReader reads one Service. An absent Service is a NotFound error.
type serviceReader interface {
	ReadService(ctx context.Context, name, namespace string) (*corev1.Service, error)
}

// readServiceEgress reads a Service and answers its rule. A Service that is
// absent, or that the operator may not read, is a problem. Any other read error
// is an error, because a short API fault says nothing about the Service. The
// rules of the assistant and of the secrets engine both come from here.
func readServiceEgress(ctx context.Context, r serviceReader, namespace, name string, port int32) (assistantServiceEgress, error) {
	svc, err := r.ReadService(ctx, name, namespace)
	switch {
	case err == nil:
		return assistantServiceRule(svc, port), nil
	case apierrors.IsNotFound(err):
		return assistantServiceEgress{problem: fmt.Sprintf("Service %s/%s does not exist", namespace, name)}, nil
	case apierrors.IsForbidden(err):
		return assistantServiceEgress{problem: fmt.Sprintf("the operator may not read Service %s/%s", namespace, name)}, nil
	default:
		return assistantServiceEgress{}, err
	}
}

// serviceEgress reads the Service of each provider whose base URL names one.
// The result is keyed by provider name. A Service that is absent, or that the
// operator may not read, is a problem of that provider alone. Any other read
// error ends the pass, so a short API fault never removes a working rule.
func (r *AssistantReconciler) serviceEgress(ctx context.Context, providers []v1alpha1.AssistantProvider) (map[string]assistantServiceEgress, error) {
	out := map[string]assistantServiceEgress{}
	for _, p := range providers {
		namespace, name, port, ok := assistantServiceRef(p)
		if !ok {
			continue
		}
		egress, err := readServiceEgress(ctx, r.Secrets, namespace, name, port)
		if err != nil {
			return nil, fmt.Errorf("read Service %s/%s of provider %s: %w", namespace, name, p.Name, err)
		}
		out[p.Name] = egress
	}
	return out, nil
}

// engineRules answers the rules to the secrets engine while a provider has an
// engine reference, and none in each other case. known is the known of
// EngineEgress.Rules.
func (r *AssistantReconciler) engineRules(ctx context.Context, providers []v1alpha1.AssistantProvider) (rules []networkingv1.NetworkPolicyEgressRule, known bool, err error) {
	if !slices.ContainsFunc(providers, func(p v1alpha1.AssistantProvider) bool { return p.EngineRef != nil }) {
		return nil, true, nil
	}
	return r.EngineEgress.storedRules(ctx, r.Store)
}

// assistantPortsInRange reports whether every port that a rule of p uses is a
// TCP port. The CIDR rule uses the explicit port. The Service rule uses the
// port written in the base URL. The raw value is read, because EffectivePort
// replaces a zero port with the scheme default.
func assistantPortsInRange(p v1alpha1.AssistantProvider) bool {
	if p.Port != 0 && (p.Port < 1 || p.Port > 65535) {
		return false
	}
	u, err := url.Parse(p.BaseURL)
	if err != nil || u.Port() == "" {
		return true
	}
	n, err := strconv.Atoi(u.Port())
	return err == nil && n >= 1 && n <= 65535
}

// buildAssistantEgressPolicy renders the egress policy of the assistant. A
// provider with at least one valid CIDR gets one rule on its effective port. A
// provider whose base URL names a Service gets the rule in services. The policy
// selects only the BFF and the agent runner, and it restricts egress only. It
// returns nil when no rule remains. The second result names each provider that
// lacks a rule it needs, with the cause. engine holds the rules to the secrets
// engine, one time for all providers.
func buildAssistantEgressPolicy(namespace string, providers []v1alpha1.AssistantProvider, services map[string]assistantServiceEgress, engine ...networkingv1.NetworkPolicyEgressRule) (*networkingv1.NetworkPolicy, []string) {
	ordered := append([]v1alpha1.AssistantProvider(nil), providers...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Name < ordered[j].Name })

	tcp := corev1.ProtocolTCP
	var rules []networkingv1.NetworkPolicyEgressRule
	var missing []string
	for _, p := range ordered {
		// Validation refuses such a port on the write path only. An object
		// applied with kubectl reaches this point, and the API server rejects
		// the whole policy for one bad port.
		if !assistantPortsInRange(p) {
			missing = append(missing, p.Name+" (port out of range)")
			continue
		}
		var peers []networkingv1.NetworkPolicyPeer
		cidrs := append([]string(nil), p.CIDRs...)
		sort.Strings(cidrs)
		for _, cidr := range cidrs {
			if _, _, err := net.ParseCIDR(cidr); err != nil {
				continue
			}
			peers = append(peers, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr}})
		}
		if len(peers) > 0 {
			rules = append(rules, networkingv1.NetworkPolicyEgressRule{
				To:    peers,
				Ports: []networkingv1.NetworkPolicyPort{portRule(&tcp, p.EffectivePort())},
			})
		}
		// CIDRs do not replace the Service rule: a range can fail to match the
		// address of a Service.
		svc, inCluster := services[p.Name]
		switch {
		case inCluster && svc.rule != nil:
			rules = append(rules, *svc.rule)
		case inCluster:
			missing = append(missing, fmt.Sprintf("%s (%s)", p.Name, svc.problem))
		case len(peers) == 0:
			missing = append(missing, p.Name+" (no CIDRs)")
		}
	}
	rules = append(rules, engine...)
	if len(rules) == 0 {
		return nil, missing
	}
	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      assistantEgressPolicyName,
			Namespace: namespace,
			Labels:    assistantKeyLabels(),
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key:      "app.kubernetes.io/component",
					Operator: metav1.LabelSelectorOpIn,
					Values:   append([]string(nil), assistantEgressComponents...),
				}},
			},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress:      rules,
		},
	}
	return np, missing
}
