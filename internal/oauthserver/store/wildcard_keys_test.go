package store

import (
	"context"
	"testing"
	"time"
)

// testWildcardKeys checks that an ID from a request or a client ID with a
// NATS wildcard token reads no record of another ID.
func testWildcardKeys(t *testing.T) {
	ctx := context.Background()

	t.Run("request reads name no record", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		raw := sessionJSON(t, "live", VarroaRequest{State: "pending"}, 0)
		if err := s.CreateRequest(ctx, "live", raw); err != nil {
			t.Fatalf("CreateRequest: %v", err)
		}
		for _, id := range []string{"*", ">"} {
			if _, _, _, err := s.ReadRequest(ctx, id); err != ErrNotFound {
				t.Fatalf("ReadRequest(%q) = %v; want ErrNotFound", id, err)
			}
		}
	})

	t.Run("client reads name no record", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		if err := s.CreatePending(ctx, &ClientRecord{ClientID: "dcr_live", ClientName: "L", CreatedAt: time.Now()}); err != nil {
			t.Fatalf("CreatePending: %v", err)
		}
		for _, id := range []string{"dcr_*", "*", ">"} {
			if _, _, err := s.Client(ctx, id); err != ErrNotFound {
				t.Fatalf("Client(%q) = %v; want ErrNotFound", id, err)
			}
		}
	})
}
