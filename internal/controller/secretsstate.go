package controller

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/secrets/providers"
)

// secretsStateRepeat is the time after which a cell gets the same SecretsState
// again.
const secretsStateRepeat = 5 * time.Minute

// SecretsStateTransport is the part of the bus transport that a
// SecretsStateSender needs.
type SecretsStateTransport interface {
	// ConnEpoch answers the epoch of the mite connection, and false with no
	// connection.
	ConnEpoch(ns, name string) (int64, bool)
	// OfferSecretsState publishes the command and returns with no wait for the
	// answer. done gets nil after the gateway forwarded the command. A command
	// that cannot be published calls done before the return.
	OfferSecretsState(ns, name string, state *mitev1.SecretsState, done func(error))
}

// SecretsStateSender sends the secrets engine and the declarations of its tenants
// to each cell. It exists only with the feature on. It is safe for parallel use.
type SecretsStateSender struct {
	Store     crdstore.Backend
	Transport SecretsStateTransport
	Now       func() time.Time
	Logger    *slog.Logger

	sent sentStates
}

// sentStates holds the last state command of each cell, in memory only. A new
// owner of a cell has no entry, so it sends the command again. It is safe for
// parallel use.
type sentStates struct {
	mu   sync.Mutex
	last map[string]*sentState
}

// sentState is one command. at is zero until the gateway confirms it.
type sentState struct {
	epoch    int64
	revision string
	waiting  bool
	at       time.Time
}

// Offer sends SecretsState to the cell cr when its connection or the content is
// new, or five minutes after the last confirmed command. It sends nothing to a
// cell with no connection. It does not wait for the gateway. A command with no
// answer goes out again at the next pass.
//
// The error is nats.ErrMaxPayload for a command that NATS refuses. The mite
// then keeps its last state.
func (s *SecretsStateSender) Offer(ctx context.Context, cr *v1alpha1.Controller) error {
	if !v1alpha1.IsCell(cr) {
		return nil
	}
	epoch, connected := s.Transport.ConnEpoch(cr.Namespace, cr.Name)
	if !connected {
		return nil
	}
	engines, err := crdstore.List[v1alpha1.SecretsEngine](ctx, s.Store, "", "")
	if err != nil {
		return fmt.Errorf("list the secrets engine: %w", err)
	}
	// A failed read sends nothing. A command without the declarations of one tenant
	// would take them away from its builds.
	tenants, err := placedTenants(ctx, s.Store, s.Logger, cr)
	if err != nil {
		return err
	}
	state, err := buildSecretsState(v1alpha1.OldestSecretsEngine(engines), tenants)
	if err != nil {
		return err
	}

	key := cr.Namespace + "/" + cr.Name
	command := &sentState{epoch: epoch, revision: state.Revision, waiting: true}
	if !s.sent.start(key, command, s.Now(), secretsStateRepeat) {
		return nil
	}
	// refused has the error only when done runs before OfferSecretsState returns.
	refused := make(chan error, 1)
	s.Transport.OfferSecretsState(cr.Namespace, cr.Name, state, func(err error) {
		if s.sent.finish(key, command, s.Now(), err) && err != nil {
			s.Logger.Info("secrets state not delivered; the next pass sends it again", "controller", key, "error", err)
		}
		refused <- err
	})
	select {
	case err := <-refused:
		if errors.Is(err, nats.ErrMaxPayload) {
			return err
		}
	default:
	}
	return nil
}

// Forget drops the entry of one controller.
func (s *SecretsStateSender) Forget(ns, name string) { s.sent.forget(ns + "/" + name) }

func (s *sentStates) forget(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.last, key)
}

// forgetMatching drops each entry whose key matches.
func (s *sentStates) forgetMatching(match func(key string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.last, func(key string, _ *sentState) bool { return match(key) })
}

// start records command and answers true when the cell needs it: the connection or
// the revision is new, or repeat has passed since the last confirmed command.
func (s *sentStates) start(key string, command *sentState, now time.Time, repeat time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if last := s.last[key]; last != nil && last.epoch == command.epoch && last.revision == command.revision &&
		(last.waiting || now.Sub(last.at) < repeat) {
		return false
	}
	if s.last == nil {
		s.last = map[string]*sentState{}
	}
	s.last[key] = command
	return true
}

// finish records the answer of the gateway. The answer of a command that a newer
// one replaced changes nothing, and finish then answers false.
func (s *sentStates) finish(key string, command *sentState, now time.Time, err error) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last[key] != command {
		return false
	}
	if err != nil {
		delete(s.last, key)
		return true
	}
	command.waiting, command.at = false, now
	return true
}

// buildSecretsState answers the command for one cell: the engine with its spec, the
// declarations of tenants, and the revision, which is the hash of the content. It
// holds no value. With a nil engine, the command names none, and the mite drops the
// settings that it has.
func buildSecretsState(engine *v1alpha1.SecretsEngine, tenants []*v1alpha1.Tenant) (*mitev1.SecretsState, error) {
	state := &mitev1.SecretsState{}
	if engine != nil {
		// An error gives an empty spec: the object can hold a private key in its CA
		// bundle. The Ready condition of the object has the text of the error, and
		// each read of the mite gives InvalidReference.
		sendable, _ := providers.ForCell(engine.Spec)
		spec, err := json.Marshal(sendable)
		if err != nil {
			return nil, fmt.Errorf("encode the secrets engine: %w", err)
		}
		state.EngineName, state.EngineJson = engine.Name, string(spec)
	}
	h := sha256.New()
	writeFramedPart(h, "engine", state.EngineName)
	writeFramedPart(h, "spec", state.EngineJson)
	for _, tenant := range slices.SortedFunc(slices.Values(tenants), func(a, b *v1alpha1.Tenant) int { return cmp.Compare(a.Name, b.Name) }) {
		declarations := cellDeclarations(tenant)
		if len(declarations) == 0 {
			continue
		}
		raw, err := json.Marshal(declarations)
		if err != nil {
			return nil, fmt.Errorf("encode the declarations of tenant %q: %w", tenant.Name, err)
		}
		state.Tenants = append(state.Tenants, &mitev1.TenantSecrets{Tenant: tenant.Name, CredentialsJson: string(raw)})
		writeFramedPart(h, "tenant", tenant.Name)
		writeFramedPart(h, "credentials", string(raw))
	}
	state.Revision = hex.EncodeToString(h.Sum(nil))
	return state, nil
}

// cellDeclarations answers the declarations that a cell needs. A build never sees
// one with the use agentTask, so no cell gets it.
func cellDeclarations(tenant *v1alpha1.Tenant) []v1alpha1.EngineCredential {
	if tenant.Spec.Pipelines == nil || tenant.Spec.Pipelines.Secrets == nil {
		return nil
	}
	var out []v1alpha1.EngineCredential
	for _, c := range tenant.Spec.Pipelines.Secrets.Credentials {
		if c.Use != v1alpha1.EngineCredentialUseAgentTask {
			out = append(out, c)
		}
	}
	return out
}

// declarationsChanged passes only an update of a Tenant that changes the
// declarations of a cell. The placement pass writes the status of each Tenant, and
// no such write starts a pass of a cell.
func declarationsChanged() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			before, okBefore := e.ObjectOld.(*v1alpha1.Tenant)
			after, okAfter := e.ObjectNew.(*v1alpha1.Tenant)
			return okBefore && okAfter && !equality.Semantic.DeepEqual(cellDeclarations(before), cellDeclarations(after))
		},
	}
}

// SetSecretsState turns the secrets engine on for the cells. sender sends the
// engine to each cell, and egress renders the rules of the cell policies. With
// no call, no cell gets a command, a rule, or the field secrets_engine.
func (r *Reconciler) SetSecretsState(sender *SecretsStateSender, egress *EngineEgress) {
	r.secretsState, r.engineEgress = sender, egress
}

// offerSecretsState runs before each gate of the pass, so no gate holds the
// engine of a cell. It answers an error only for a command that NATS refuses.
func (r *Reconciler) offerSecretsState(ctx context.Context, cr *v1alpha1.Controller) error {
	if r.secretsState == nil {
		return nil
	}
	err := r.secretsState.Offer(ctx, cr)
	if err != nil && !errors.Is(err, nats.ErrMaxPayload) {
		r.Logger.Warn("send the secrets state", "controller", cr.Namespace+"/"+cr.Name, "error", err)
		return nil
	}
	return err
}
