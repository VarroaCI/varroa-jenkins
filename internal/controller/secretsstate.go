package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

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

// SecretsStateSender sends the secrets engine to each cell. It exists only with
// the feature on. It is safe for parallel use.
type SecretsStateSender struct {
	Store     crdstore.Backend
	Transport SecretsStateTransport
	Now       func() time.Time
	Logger    *slog.Logger

	mu sync.Mutex
	// sent holds the last command of each cell, in memory only. A new owner of
	// a cell has no entry, so it sends the command again.
	sent map[string]*sentSecretsState
}

// sentSecretsState is one command. at is zero until the gateway confirms it.
type sentSecretsState struct {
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
	state, err := buildSecretsState(v1alpha1.OldestSecretsEngine(engines), nil)
	if err != nil {
		return err
	}

	key := cr.Namespace + "/" + cr.Name
	command := &sentSecretsState{epoch: epoch, revision: state.Revision, waiting: true}
	if !s.start(key, command) {
		return nil
	}
	// refused has the error only when done runs before OfferSecretsState returns.
	refused := make(chan error, 1)
	s.Transport.OfferSecretsState(cr.Namespace, cr.Name, state, func(err error) {
		s.finish(key, command, err)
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
func (s *SecretsStateSender) Forget(ns, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sent, ns+"/"+name)
}

// start records command and answers true when the cell needs it.
func (s *SecretsStateSender) start(key string, command *sentSecretsState) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if last := s.sent[key]; last != nil && last.epoch == command.epoch && last.revision == command.revision &&
		(last.waiting || s.Now().Sub(last.at) < secretsStateRepeat) {
		return false
	}
	if s.sent == nil {
		s.sent = map[string]*sentSecretsState{}
	}
	s.sent[key] = command
	return true
}

// finish records the answer of the gateway. The answer of a command that a newer
// one replaced changes nothing.
func (s *SecretsStateSender) finish(key string, command *sentSecretsState, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sent[key] != command {
		return
	}
	if err != nil {
		delete(s.sent, key)
		s.Logger.Info("secrets state not delivered; the next pass sends it again", "controller", key, "error", err)
		return
	}
	command.waiting, command.at = false, s.Now()
}

// buildSecretsState answers the command for one cell: the engine with its spec,
// and the revision, which is the hash of the content. It holds no value. With a nil
// engine, the command names none, and the mite drops the settings that it has. No
// declaration exists yet, so the tenants add nothing.
func buildSecretsState(engine *v1alpha1.SecretsEngine, _ []v1alpha1.Tenant) (*mitev1.SecretsState, error) {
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
	state.Revision = hex.EncodeToString(h.Sum(nil))
	return state, nil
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
