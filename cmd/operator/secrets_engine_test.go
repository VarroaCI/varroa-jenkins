package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

// policyDeletes counts the calls of the network client. The first delete fails.
type policyDeletes struct{ deletes, others int }

func (p *policyDeletes) ReadService(context.Context, string, string) (*corev1.Service, error) {
	p.others++
	return nil, errors.New("not expected")
}

func (p *policyDeletes) ApplyNetworkPolicy(context.Context, *networkingv1.NetworkPolicy) error {
	p.others++
	return nil
}

func (p *policyDeletes) DeleteNetworkPolicy(context.Context, string, string) error {
	p.deletes++
	if p.deletes == 1 {
		return errors.New("the API server is away")
	}
	return nil
}

func TestSecretsEngineRunnableOff(t *testing.T) {
	network := &policyDeletes{}
	store := crdstore.NewFake()
	gvr, err := crdstore.GVRFor[v1alpha1.SecretsEngine]()
	if err != nil {
		t.Fatal(err)
	}
	store.FailAlways("list", gvr, errors.New("the feature is off"))
	r, ok := secretsEngineRunnable(false, store, network, nil, nil, nil, "", "varroa-system", true, slog.New(slog.DiscardHandler)).(*onceRunnable)
	if !ok {
		t.Fatal("the feature is off, and the runnable is not a onceRunnable")
	}
	r.retry = time.Millisecond
	if !r.NeedLeaderElection() {
		t.Error("the delete runs on each replica")
	}
	if err := r.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if network.deletes != 2 || network.others != 0 {
		t.Errorf("%d deletes and %d other calls, want one failed and one good delete", network.deletes, network.others)
	}
}

// TestSecretsEngineCellsOff passes no reconciler: with the feature off, a use of
// it is a panic.
func TestSecretsEngineCellsOff(t *testing.T) {
	if egress := secretsEngineCells(false, nil, nil, nil, nil, slog.New(slog.DiscardHandler)); egress != nil {
		t.Error("the cells have engine rules with the feature off")
	}
}

func TestSecretsEngineRunnableOn(t *testing.T) {
	r, ok := secretsEngineRunnable(true, crdstore.NewFake(), &policyDeletes{deletes: 1}, nil, nil, nil, "", "varroa-system", true, slog.New(slog.DiscardHandler)).(*tickerRunnable)
	if !ok {
		t.Fatal("the feature is on, and the runnable is not a tickerRunnable")
	}
	if !r.NeedLeaderElection() || r.interval != 30*time.Second || !r.immediate {
		t.Errorf("runnable %+v, want the leader, 30 seconds, and a first tick at once", r)
	}
	r.tick(t.Context())
}

// askedCore counts the questions to the core cluster.
type askedCore struct{ asked int }

func (c *askedCore) PublicKeys(context.Context) (identity.Reply, error) {
	c.asked++
	return identity.Reply{}, identity.ErrUnavailable
}

// TestOnlyMemberAsksCore pins that the core operator uses its own keys, and that
// a member with the feature off asks nothing.
func TestOnlyMemberAsksCore(t *testing.T) {
	store := crdstore.NewFake()
	crdstore.MustSeed(store, &v1alpha1.SecretsEngine{ObjectMeta: metav1.ObjectMeta{Name: "main", UID: "uid-1"}})
	keys := &controller.IdentityKeyReconciler{Client: fake.NewSimpleClientset(), Namespace: "varroa-system", Now: time.Now}
	for _, tc := range []struct {
		name string
		keys *controller.IdentityKeyReconciler
		on   bool
		want int
	}{{"member", nil, true, 1}, {"core", keys, true, 0}, {"member with the feature off", nil, false, 0}} {
		core := &askedCore{}
		r := secretsEngineRunnable(tc.on, store, &policyDeletes{deletes: 1}, nil, tc.keys, core, "", "varroa-system", false, slog.New(slog.DiscardHandler))
		if ticker, ok := r.(*tickerRunnable); ok {
			ticker.tick(t.Context())
		} else if err := r.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		if core.asked != tc.want {
			t.Errorf("the %s asks the core %d times, want %d", tc.name, core.asked, tc.want)
		}
	}
}

// TestFeatureOffMakesNoKey starts the runnable of the core operator in both
// states of the feature.
func TestFeatureOffMakesNoKey(t *testing.T) {
	t.Setenv(identityIssuerEnv, "https://varroa.example.test/api/v1/identity")
	client := fake.NewSimpleClientset()
	keys, issuer := identityKeys(client, "varroa-system")
	if keys == nil || issuer == "" {
		t.Fatal("the core operator has no key reconciler")
	}
	store := crdstore.NewFake()
	crdstore.MustSeed(store, &v1alpha1.SecretsEngine{ObjectMeta: metav1.ObjectMeta{Name: "main", UID: "uid-1"}})
	logger := slog.New(slog.DiscardHandler)
	off := secretsEngineRunnable(false, store, &policyDeletes{deletes: 1}, nil, keys, nil, issuer, "varroa-system", false, logger)
	if err := off.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := len(client.Actions()); n != 0 {
		t.Errorf("%d calls for the key Secret with the feature off", n)
	}
	on, ok := secretsEngineRunnable(true, store, &policyDeletes{deletes: 1}, nil, keys, nil, issuer, "varroa-system", false, logger).(*tickerRunnable)
	if !ok {
		t.Fatal("the feature is on, and the runnable is not a tickerRunnable")
	}
	on.tick(t.Context())
	if _, err := client.CoreV1().Secrets("varroa-system").Get(t.Context(), "varroa-identity-keys", metav1.GetOptions{}); err != nil {
		t.Errorf("no key Secret with the feature on: %v", err)
	}
}

func TestMemberHasNoKeyReconciler(t *testing.T) {
	t.Setenv(identityIssuerEnv, "x")
	if err := os.Unsetenv(identityIssuerEnv); err != nil {
		t.Fatal(err)
	}
	if keys, issuer := identityKeys(fake.NewSimpleClientset(), "varroa-system"); keys != nil || issuer != "" {
		t.Error("an operator with no issuer makes keys")
	}
}
