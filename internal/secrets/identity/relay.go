package identity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// RequestTimeout is the longest wait for one answer. The recorder drops a
// request that is older, because nobody waits for it.
const RequestTimeout = 3500 * time.Millisecond

// The reasons of an answer with no token. They are the texts of the reasons of
// package secrets.
const (
	ReasonUnavailable = "IdentityUnavailable"
	ReasonRefused     = "IdentityRefused"
)

var (
	// ErrRefused says that the recorder refuses the identity. The same request
	// never works.
	ErrRefused = errors.New("the recorder refuses the identity")
	// ErrUnavailable says that the recorder gave no usable answer.
	ErrUnavailable = errors.New("the recorder signs no identity now")
	// ErrNoAnswer marks a request that nobody received. Only such a request is
	// safe to repeat.
	ErrNoAnswer = errors.New("no answer")
)

// Request is one question to the recorder, in JSON. It has no cluster, issuer, or
// audience: the subject gives the first, and the recorder has the others.
type Request struct {
	Subject Subject `json:"subject"`
	// Namespace, Cell, and CellInstance name the cell that asks. The gateway
	// fills them from the certificate of the mite.
	Namespace    string `json:"namespace,omitempty"`
	Cell         string `json:"cell,omitempty"`
	CellInstance string `json:"cellInstance,omitempty"`
	// PublicKeys asks for the issuer, the audience, and the public keys. Such a
	// request gets no token, and only the operator can send it.
	PublicKeys bool `json:"publicKeys,omitempty"`
}

// Reply is one answer of the recorder. It holds a Token, a Reason, or the public
// keys. Its printed form and its JSON hold no token: only EncodeReply writes one.
type Reply struct {
	Token    Token       `json:"-"`
	Reason   string      `json:"reason,omitempty"`
	Issuer   string      `json:"issuer,omitempty"`
	Audience string      `json:"audience,omitempty"`
	Keys     []PublicKey `json:"keys,omitempty"`
}

// wireReply is the form of a Reply on the bus. It has the plain token, so only
// EncodeReply and DecodeReply hold one.
type wireReply struct {
	Reply
	Token     string `json:"token,omitempty"`
	ExpiresAt int64  `json:"expiresAtUnix,omitempty"`
}

// EncodeReply returns the message for the requester. The message holds the token,
// so a caller sends it as the reply of a core NATS request and does nothing else
// with it.
func EncodeReply(r Reply) ([]byte, error) {
	w := wireReply{Reply: r, Token: r.Token.Raw()}
	if w.Token != "" {
		w.ExpiresAt = r.Token.Expires().Unix()
	}
	return json.Marshal(w)
}

// DecodeReply reads a message of EncodeReply. Its error holds no part of data.
func DecodeReply(data []byte) (Reply, error) {
	var w wireReply
	if err := json.Unmarshal(data, &w); err != nil {
		return Reply{}, errors.New("the answer of the recorder is not valid")
	}
	if w.Token != "" {
		w.Reply.Token = NewToken(w.Token, time.Unix(w.ExpiresAt, 0))
	}
	return w.Reply, nil
}

// Relay asks the recorder for the identities of one process.
type Relay struct {
	// Conn has the inbox prefix of its user. The recorder answers no other inbox.
	Conn *bus.Conn
	// Cluster is the cluster of this process.
	Cluster string
	// Kind is the kind of the subject that this process can publish on.
	Kind string
	// Timeout is the wait for one answer. Zero is RequestTimeout.
	Timeout time.Duration
}

// Token returns a signed identity of by. The fleet has one audience, so the name
// of the engine changes nothing. It is there for the interface of the reader.
func (r Relay) Token(ctx context.Context, by Subject, _ string) (Token, error) {
	reply, err := r.ask(ctx, Request{Subject: by})
	if err != nil {
		return Token{}, err
	}
	if reply.Token.Raw() == "" {
		return Token{}, ErrUnavailable
	}
	return reply.Token, nil
}

// PublicKeys returns the issuer, the audience, and the public keys of the core
// cluster. Only the kind operator gets an answer.
func (r Relay) PublicKeys(ctx context.Context) (Reply, error) {
	reply, err := r.ask(ctx, Request{PublicKeys: true})
	if err != nil {
		return Reply{}, err
	}
	if reply.Issuer == "" || len(reply.Keys) == 0 {
		return Reply{}, ErrUnavailable
	}
	return reply, nil
}

func (r Relay) ask(ctx context.Context, req Request) (Reply, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return Reply{}, fmt.Errorf("encode the identity request: %w", err)
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = RequestTimeout
	}
	msg, err := r.Conn.RequestWithContext(ctx, bus.LedgerIdentitySubject(r.Cluster, r.Kind), data, timeout)
	switch {
	case bus.IsNoResponder(err):
		return Reply{}, fmt.Errorf("%w: %w", ErrUnavailable, ErrNoAnswer)
	case err != nil:
		return Reply{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	reply, err := DecodeReply(msg.Data)
	if err != nil {
		return Reply{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	switch reply.Reason {
	case "":
		return reply, nil
	case ReasonRefused:
		return Reply{}, ErrRefused
	default:
		return Reply{}, ErrUnavailable
	}
}
