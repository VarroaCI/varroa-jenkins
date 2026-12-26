package main

import (
	"context"

	"k8s.io/client-go/dynamic"

	"github.com/varroaci/varroa-jenkins/internal/assistantconfig"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/secrets/enginewatch"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identityrelay"
)

// modelKeySource returns the source of the model keys for the Tenant agents, or nil
// with the secrets engine off. It has no Report: only the BFF publishes a refused key.
func modelKeySource(ctx context.Context, enabled bool, dyn dynamic.Interface, conn *bus.Conn, cluster string) *assistantconfig.EngineSource {
	if !enabled {
		return nil
	}
	return &assistantconfig.EngineSource{
		Engines: enginewatch.Start(ctx, dyn).Current,
		Tokens:  identityrelay.Relay{Conn: conn, Cluster: cluster, Kind: bus.IdentityKindAssistant},
	}
}
