package store

import "context"

// Tx is the request transaction of one OAuth route. The route wrapper puts it
// into the request context, and each manager reads it. Route is one of
// "authorize", "callback", "code", "refresh", and "revoke". Revisions holds
// the leader revision of each key that the route read. On the token route
// the managers write nothing: they stage the change in Stage, and the
// wrapper commits it at the revision of the read.
type Tx struct {
	Route        string
	Revisions    map[string]uint64
	Request      *RequestView
	Snapshot     *Snapshot
	RedirectURI  string
	Decider      *Decider
	Grant        *GrantRecord
	GrantKey     string
	Stage        GrantStage
	Fault        bool
	RevokeFailed bool
	Refusal      string
	GrantsHeld   bool
	Release      func()
}

// GrantStage holds the staged fields of one grant commit.
type GrantStage struct {
	ConsumedAt       int
	JWKThumbprint    string
	CertThumbprint   string
	RefreshCurrent   []byte
	RefreshExpiresAt int
	Access           *AccessEntry
}

type txKey struct{}

// ContextWithTx returns a copy of ctx that holds tx.
func ContextWithTx(ctx context.Context, tx *Tx) context.Context {
	return context.WithValue(ctx, txKey{}, tx)
}

// TxFrom returns the Tx of ctx, and false when ctx holds none.
func TxFrom(ctx context.Context) (*Tx, bool) {
	tx, ok := ctx.Value(txKey{}).(*Tx)
	return tx, ok && tx != nil
}

func (tx *Tx) setRevision(key string, rev uint64) {
	if tx.Revisions == nil {
		tx.Revisions = map[string]uint64{}
	}
	tx.Revisions[key] = rev
}
