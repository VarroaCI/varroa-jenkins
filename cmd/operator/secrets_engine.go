package main

import (
	"context"
	"log/slog"
	"os"
	"time"

	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identityrelay"
	"github.com/varroaci/varroa-jenkins/internal/secrets/providers"
)

// engineInterval is the time between two checks of the secrets engine.
const engineInterval = 30 * time.Second

// identityIssuerEnv holds the issuer of the identities. The chart sets it only on
// the core cluster, so a process with no such variable makes no key.
const identityIssuerEnv = "VARROA_IDENTITY_ISSUER"

// identityKeys returns the reconciler of the identity keys and the issuer. The
// reconciler is nil on a member cluster.
func identityKeys(client kubernetes.Interface, namespace string) (*controller.IdentityKeyReconciler, string) {
	issuer, core := os.LookupEnv(identityIssuerEnv)
	if !core {
		return nil, ""
	}
	return &controller.IdentityKeyReconciler{Client: client, Namespace: namespace, Now: time.Now}, issuer
}

// coreIdentity asks the recorder of the core cluster for the public keys.
func coreIdentity(conn *bus.Conn, cluster string) controller.CoreIdentity {
	return identityrelay.Relay{Conn: conn, Cluster: cluster, Kind: bus.IdentityKindOperator}
}

// secretsEngineCells turns the engine on for the cells, and answers the rules of
// the egress policies, which the cells and the check of the engine share. It does
// nothing and answers nil with the feature off.
func secretsEngineCells(enabled bool, reconciler *controller.Reconciler, store crdstore.Backend, network controller.EngineNetworkStore, tr controller.SecretsStateTransport, logger *slog.Logger) *controller.EngineEgress {
	if !enabled {
		return nil
	}
	egress := controller.NewEngineEgress(network, time.Now)
	reconciler.SetSecretsState(&controller.SecretsStateSender{Store: store, Transport: tr, Now: time.Now, Logger: logger}, egress)
	return egress
}

// secretsEngineRunnable returns the runnable of the secrets engine for the
// leader. With the feature on, it checks the engine each 30 seconds. With the
// feature off, it only removes the network policy that an earlier install made.
// The Secret of the identity keys stays, so the trust of the engine stays too.
// keys is nil on a member cluster, which asks core for the public keys.
func secretsEngineRunnable(enabled bool, store crdstore.Backend, network controller.EngineNetworkStore, egress *controller.EngineEgress, keys *controller.IdentityKeyReconciler, core controller.CoreIdentity, issuer, namespace string, policyEnabled bool, logger *slog.Logger) manager.Runnable {
	if !enabled {
		return &onceRunnable{
			name:  "secrets-engine-off",
			retry: engineInterval,
			run: func(ctx context.Context) error {
				return controller.DeleteEnginePolicy(ctx, network, namespace)
			},
			logger: logger,
		}
	}
	reconciler := &controller.EngineReconciler{
		Store:         store,
		Network:       network,
		Open:          providers.Open,
		Egress:        egress,
		Namespace:     namespace,
		PolicyEnabled: policyEnabled,
		Keys:          keys,
		Issuer:        issuer,
		Now:           time.Now,
		Logger:        logger.With("component", "secrets_engine"),
	}
	if keys == nil {
		reconciler.Core = core
	}
	return &tickerRunnable{
		name:      "secrets-engine",
		interval:  engineInterval,
		immediate: true,
		tick: func(ctx context.Context) {
			if err := reconciler.Tick(ctx); err != nil && ctx.Err() == nil {
				logger.Warn("secrets engine tick", "error", err)
			}
		},
		logger: logger,
	}
}
