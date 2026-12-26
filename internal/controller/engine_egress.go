package controller

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/secrets/providers"
)

// engineServiceLife is the time for which one read of a Service serves each
// policy of this replica.
const engineServiceLife = 30 * time.Second

// EngineNetworkStore is the part of the cluster client that the network rules
// to the secrets engine need.
type EngineNetworkStore interface {
	ReadService(ctx context.Context, name, namespace string) (*corev1.Service, error)
	ApplyNetworkPolicy(ctx context.Context, np *networkingv1.NetworkPolicy) error
	DeleteNetworkPolicy(ctx context.Context, name, namespace string) error
}

// EngineEgress renders the network rules to a secrets engine. It is safe for
// parallel use, so each policy of one replica can share its answers.
type EngineEgress struct {
	store EngineNetworkStore
	now   func() time.Time

	mu       sync.Mutex
	services map[engineService]engineServiceAnswer
}

type engineService struct {
	namespace, name string
	port            int32
}

type engineServiceAnswer struct {
	egress assistantServiceEgress
	read   time.Time
}

// NewEngineEgress returns an EngineEgress with no answer yet.
func NewEngineEgress(store EngineNetworkStore, now func() time.Time) *EngineEgress {
	return &EngineEgress{store: store, now: now, services: map[engineService]engineServiceAnswer{}}
}

// storedRules answers the rules to the stored engine, and none with no engine or on
// a nil EngineEgress, which is the feature off. known is the known of Rules.
func (e *EngineEgress) storedRules(ctx context.Context, store crdstore.Backend) (rules []networkingv1.NetworkPolicyEgressRule, known bool, err error) {
	if e == nil {
		return nil, true, nil
	}
	engines, err := crdstore.List[v1alpha1.SecretsEngine](ctx, store, "", "")
	if err != nil {
		return nil, false, fmt.Errorf("list the secrets engine: %w", err)
	}
	// Each reader holds one engine, the oldest one.
	engine := v1alpha1.OldestSecretsEngine(engines)
	if engine == nil {
		return nil, true, nil
	}
	// The Ready condition of the object reports the problem of a rule.
	rules, _, known = e.Rules(ctx, engine.Spec)
	return rules, known, nil
}

// Rules answers the rules from a pod to the engine of spec: one for its address
// ranges, and one for the pods of the Service that its address names. problem
// names each part that gives no rule, with the cause.
//
// known is false when the Service read failed and this replica has no earlier
// answer. The caller then leaves its whole policy as it is, because a policy
// with no engine rule stops each read.
func (e *EngineEgress) Rules(ctx context.Context, spec v1alpha1.SecretsEngineSpec) (rules []networkingv1.NetworkPolicyEgressRule, problem string, known bool) {
	address := providers.Address(spec)
	port, err := enginePort(address)
	if err != nil {
		return nil, err.Error(), true
	}

	var problems []string
	var peers []networkingv1.NetworkPolicyPeer
	for _, cidr := range slices.Sorted(slices.Values(spec.Egress.CIDRs)) {
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			problems = append(problems, fmt.Sprintf("the address range %q is not valid", cidr))
			continue
		}
		peers = append(peers, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr}})
	}
	if len(peers) > 0 {
		tcp := corev1.ProtocolTCP
		rules = append(rules, networkingv1.NetworkPolicyEgressRule{
			To:    peers,
			Ports: []networkingv1.NetworkPolicyPort{portRule(&tcp, port)},
		})
	}

	namespace, name, inCluster := serviceOfURL(address)
	if !inCluster {
		if len(peers) == 0 {
			problems = append(problems, "the address names no Service of the cluster, and egress.cidrs has no valid range")
		}
		return rules, strings.Join(problems, "; "), true
	}
	egress, known := e.service(ctx, engineService{namespace: namespace, name: name, port: port})
	if !known {
		return nil, "", false
	}
	if egress.rule != nil {
		rules = append(rules, *egress.rule.DeepCopy())
	} else {
		problems = append(problems, egress.problem)
	}
	return rules, strings.Join(problems, "; "), true
}

// service answers the rule of a Service. An answer of the API server serves for
// engineServiceLife. A failed read is no answer: the last one then stays.
func (e *EngineEgress) service(ctx context.Context, key engineService) (assistantServiceEgress, bool) {
	e.mu.Lock()
	last, found := e.services[key]
	e.mu.Unlock()
	if found && e.now().Sub(last.read) < engineServiceLife {
		return last.egress, true
	}
	egress, err := readServiceEgress(ctx, e.store, key.namespace, key.name, key.port)
	if err != nil {
		slog.Default().Warn("read the Service of the secrets engine",
			"service", key.namespace+"/"+key.name, "keepsLastRule", found, "error", err)
		return last.egress, found
	}
	e.mu.Lock()
	e.services[key] = engineServiceAnswer{egress: egress, read: e.now()}
	e.mu.Unlock()
	return egress, true
}

// enginePort answers the port of the address, or the port of its scheme.
func enginePort(address string) (int32, error) {
	u, err := url.Parse(address)
	if err != nil || u.Hostname() == "" {
		return 0, fmt.Errorf("the address of the engine is not a URL with a valid host")
	}
	if u.Port() == "" {
		if u.Scheme == "http" {
			return 80, nil
		}
		return 443, nil
	}
	n, err := strconv.ParseInt(u.Port(), 10, 32)
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("the port of the address of the engine is not from 1 to 65535")
	}
	return int32(n), nil
}
