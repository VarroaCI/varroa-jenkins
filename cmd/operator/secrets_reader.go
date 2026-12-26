package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller/forgeops"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identityrelay"
	"github.com/varroaci/varroa-jenkins/internal/secrets/providers"
)

// secretEventEvery is the shortest time between two equal events of a read. A read
// of the operator names no run.
const secretEventEvery = time.Hour

// forgeEngine returns the declared credentials for the forge calls. It answers nil
// with the feature off.
func forgeEngine(enabled bool, store crdstore.Backend, conn *bus.Conn, cluster string, publish func(activity.Event), logger *slog.Logger) *forgeops.EngineCredentials {
	if !enabled {
		return nil
	}
	reader := newEngineReader(store, identityrelay.Relay{Conn: conn, Cluster: cluster, Kind: bus.IdentityKindOperator}, logger)
	events := &secretEvents{cluster: cluster, publish: publish, now: time.Now}
	return &forgeops.EngineCredentials{Reader: reader, Events: events.note}
}

// engineReader is the secrets.Reader of the operator. It reads the SecretsEngine
// object at each read, so a change of the object needs no restart.
type engineReader struct {
	store  crdstore.Backend
	tokens secrets.TokenSource
	open   func(v1alpha1.SecretsEngineSpec) (secrets.Provider, error)
	logger *slog.Logger

	mu sync.Mutex
	// uid and generation name the object that reader is for.
	uid        types.UID
	generation int64
	reader     secrets.Reader
}

func newEngineReader(store crdstore.Backend, tokens secrets.TokenSource, logger *slog.Logger) *engineReader {
	return &engineReader{store: store, tokens: tokens, open: providers.Open, logger: logger}
}

// Read implements secrets.Reader.
func (r *engineReader) Read(ctx context.Context, by secrets.Subject, refs []secrets.Ref) ([]secrets.Secret, error) {
	reader, err := r.current(ctx)
	if err != nil {
		return nil, err
	}
	return reader.Read(ctx, by, refs)
}

// current returns the reader of the object that counts now. An object that this
// process cannot read is a refusal that a later read can pass.
func (r *engineReader) current(ctx context.Context) (secrets.Reader, error) {
	ctx, cancel := context.WithTimeout(ctx, secrets.DefaultLimits.Identity)
	defer cancel()
	engines, err := crdstore.List[v1alpha1.SecretsEngine](ctx, r.store, "", "")
	if err != nil {
		r.logger.Warn("read the SecretsEngine object", "error", err)
		return nil, secrets.NewError(secrets.ReasonIdentityUnavailable)
	}
	engine := v1alpha1.OldestSecretsEngine(engines)
	if engine == nil {
		return nil, secrets.NewError(secrets.ReasonInvalidReference)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reader != nil && r.uid == engine.UID && r.generation == engine.Generation {
		return r.reader, nil
	}
	provider, err := r.open(engine.Spec)
	if err != nil {
		// The Ready condition of the object has the text of the error.
		return nil, secrets.NewError(secrets.ReasonInvalidReference)
	}
	r.uid, r.generation = engine.UID, engine.Generation
	r.reader = secrets.NewReader(map[string]secrets.Provider{engine.Name: provider}, r.tokens)
	return r.reader, nil
}

// secretEvents publishes the activity events of the reads of the operator. Its list
// is in memory only, so a new process can repeat an event.
type secretEvents struct {
	cluster string
	publish func(activity.Event)
	now     func() time.Time

	mu   sync.Mutex
	sent map[string]time.Time
}

// note publishes the event of one read of the credential name. An equal event goes
// out one time in an hour. The event holds no value, no role, and no path.
func (s *secretEvents) note(tenant, name string, err error) {
	e := activity.Event{
		Timestamp: s.now().UTC(), Type: activity.SecretReadType, Source: "operator", Actor: "operator",
		Cluster: s.cluster, Severity: "info", ItemPath: tenant, Tenant: activity.PipelinesTenant(tenant), SecretName: name,
		Message: "The secrets engine gave " + name + ".",
	}
	if err != nil {
		refused := secrets.NewError(secrets.ReasonEngineUnreachable)
		_ = errors.As(err, &refused)
		e.Type, e.Severity, e.Reason = activity.SecretRefusedType, "warning", string(refused.Reason)
		e.Message = "The read of " + name + " failed: " + e.Reason
		if claim := secrets.KnownClaim(refused.Claim); claim != "" {
			e.Message += " (" + claim + ")"
		}
		e.Message += "."
	}
	if s.take(strings.Join([]string{tenant, e.Type, name, e.Reason}, "\x00"), e.Timestamp) {
		s.publish(e)
	}
}

// take reports whether the event of key goes out now, and notes it. The keys come
// from the declarations of the tenants. A key that is too old leaves the list.
func (s *secretEvents) take(key string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, at := range s.sent {
		if now.Sub(at) >= secretEventEvery {
			delete(s.sent, k)
		}
	}
	if _, held := s.sent[key]; held {
		return false
	}
	if s.sent == nil {
		s.sent = map[string]time.Time{}
	}
	s.sent[key] = now
	return true
}
