// Package identityrelay asks the recorder for identities on the bus. It is apart
// from package identity, so the mite, which has no bus, links no NATS client.
package identityrelay

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

// Relay asks the recorder for the identities of one process.
type Relay struct {
	// Conn has the inbox prefix of its user. The recorder answers no other inbox.
	Conn *bus.Conn
	// Cluster is the cluster of this process.
	Cluster string
	// Kind is the kind of the subject that this process can publish on.
	Kind string
	// Timeout is the wait for one answer. Zero is identity.RequestTimeout.
	Timeout time.Duration
}

// Token returns a signed identity of by. The fleet has one audience, so the name
// of the engine changes nothing. It is there for the interface of the reader.
func (r Relay) Token(ctx context.Context, by identity.Subject, _ string) (identity.Token, error) {
	reply, err := r.ask(ctx, identity.Request{Subject: by})
	if err != nil {
		return identity.Token{}, err
	}
	if reply.Token.Raw() == "" {
		return identity.Token{}, identity.ErrUnavailable
	}
	return reply.Token, nil
}

// PublicKeys returns the issuer, the audience, and the public keys of the core
// cluster. Only the kind operator gets an answer.
func (r Relay) PublicKeys(ctx context.Context) (identity.Reply, error) {
	reply, err := r.ask(ctx, identity.Request{PublicKeys: true})
	if err != nil {
		return identity.Reply{}, err
	}
	if reply.Issuer == "" || len(reply.Keys) == 0 {
		return identity.Reply{}, identity.ErrUnavailable
	}
	return reply, nil
}

func (r Relay) ask(ctx context.Context, req identity.Request) (identity.Reply, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return identity.Reply{}, fmt.Errorf("encode the identity request: %w", err)
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = identity.RequestTimeout
	}
	msg, err := r.Conn.RequestWithContext(ctx, bus.LedgerIdentitySubject(r.Cluster, r.Kind), data, timeout)
	switch {
	case bus.IsNoResponder(err):
		return identity.Reply{}, fmt.Errorf("%w: %w", identity.ErrUnavailable, identity.ErrNoAnswer)
	case err != nil:
		return identity.Reply{}, fmt.Errorf("%w: %w", identity.ErrUnavailable, err)
	}
	reply, err := identity.DecodeReply(msg.Data)
	if err != nil {
		return identity.Reply{}, fmt.Errorf("%w: %w", identity.ErrUnavailable, err)
	}
	switch reply.Reason {
	case "":
		return reply, nil
	case identity.ReasonRefused:
		return identity.Reply{}, identity.ErrRefused
	default:
		return identity.Reply{}, identity.ErrUnavailable
	}
}
