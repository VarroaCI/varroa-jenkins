package store

import (
	"context"
	"testing"
)

func TestTx(t *testing.T) {
	tx := &Tx{Route: "code"}
	got, ok := TxFrom(ContextWithTx(context.Background(), tx))
	if !ok || got != tx {
		t.Fatalf("TxFrom = %p, %v; want %p, true", got, ok, tx)
	}
	if got, ok := TxFrom(context.Background()); ok || got != nil {
		t.Fatalf("TxFrom of a context with no Tx = %p, %v; want nil, false", got, ok)
	}
	if got, ok := TxFrom(ContextWithTx(context.Background(), nil)); ok || got != nil {
		t.Fatalf("TxFrom of a nil Tx = %p, %v; want nil, false", got, ok)
	}
	tx.setRevision("req.a", 7)
	if tx.Revisions["req.a"] != 7 {
		t.Fatalf("setRevision on a nil map: %v", tx.Revisions)
	}
}
