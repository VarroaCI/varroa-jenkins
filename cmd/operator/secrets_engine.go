package main

import (
	"context"
	"log/slog"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/secrets/providers"
)

// engineInterval is the time between two checks of the secrets engine.
const engineInterval = 30 * time.Second

// secretsEngineRunnable returns the runnable of the secrets engine for the
// leader. With the feature on, it checks the engine each 30 seconds. With the
// feature off, it only removes the network policy that an earlier install made.
func secretsEngineRunnable(enabled bool, store crdstore.Backend, network controller.EngineNetworkStore, namespace string, policyEnabled bool, logger *slog.Logger) manager.Runnable {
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
		Egress:        controller.NewEngineEgress(network, time.Now),
		Namespace:     namespace,
		PolicyEnabled: policyEnabled,
		Now:           time.Now,
		Logger:        logger.With("component", "secrets_engine"),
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
