package identity

import (
	"encoding/json"
	"errors"
	"time"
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
