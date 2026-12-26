package main

import (
	"errors"
	"sync"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/assistantconfig"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/enginewatch"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identityrelay"
)

// keyRefusalEvery is the shortest time between two equal events of a refused key.
const keyRefusalEvery = time.Hour

// modelKeySource returns the source of the model keys for the assistant. engines is
// nil with the secrets engine off, and the source is then nil.
func modelKeySource(engines *enginewatch.Engines, conn *bus.Conn, cluster string, publish func(activity.Event)) *assistantconfig.EngineSource {
	if engines == nil {
		return nil
	}
	refusals := &keyRefusals{cluster: cluster, publish: publish, now: time.Now}
	return &assistantconfig.EngineSource{
		Engines: engines.Current,
		Tokens:  identityrelay.Relay{Conn: conn, Cluster: cluster, Kind: bus.IdentityKindAssistant},
		Report:  refusals.note,
	}
}

// keyRefusals publishes the activity events of the refused keys. Its list is in
// memory only, so a new process can repeat an event.
type keyRefusals struct {
	cluster string
	publish func(activity.Event)
	now     func() time.Time

	mu   sync.Mutex
	sent map[[2]string]time.Time
}

// note publishes the event of one refused key. The event has no tenant, because the
// providers belong to the whole installation. It holds no role and no path.
func (k *keyRefusals) note(providerName string, err error) {
	refused := secrets.NewError(secrets.ReasonEngineUnreachable)
	_ = errors.As(err, &refused)
	now, reason := k.now().UTC(), string(refused.Reason)
	if !k.take([2]string{providerName, reason}, now) {
		return
	}
	message := "The read of the key of the model provider " + providerName + " failed: " + reason
	if claim := secrets.KnownClaim(refused.Claim); claim != "" {
		message += " (" + claim + ")"
	}
	k.publish(activity.Event{
		Timestamp: now, Type: activity.SecretRefusedType, Source: "assistant", Cluster: k.cluster,
		Severity: "warning", SecretName: providerName, Reason: reason, Message: message + ".",
	})
}

// take reports whether the event of key goes out now, and notes it. A key that is
// too old leaves the list.
func (k *keyRefusals) take(key [2]string, now time.Time) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	for old, at := range k.sent {
		if now.Sub(at) >= keyRefusalEvery {
			delete(k.sent, old)
		}
	}
	if _, held := k.sent[key]; held {
		return false
	}
	if k.sent == nil {
		k.sent = map[[2]string]time.Time{}
	}
	k.sent[key] = now
	return true
}
