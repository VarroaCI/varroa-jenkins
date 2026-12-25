package main

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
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
	r, ok := secretsEngineRunnable(false, store, network, "varroa-system", true, slog.New(slog.DiscardHandler)).(*onceRunnable)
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

func TestSecretsEngineRunnableOn(t *testing.T) {
	r, ok := secretsEngineRunnable(true, crdstore.NewFake(), &policyDeletes{deletes: 1}, "varroa-system", true, slog.New(slog.DiscardHandler)).(*tickerRunnable)
	if !ok {
		t.Fatal("the feature is on, and the runnable is not a tickerRunnable")
	}
	if !r.NeedLeaderElection() || r.interval != 30*time.Second || !r.immediate {
		t.Errorf("runnable %+v, want the leader, 30 seconds, and a first tick at once", r)
	}
	r.tick(t.Context())
}
