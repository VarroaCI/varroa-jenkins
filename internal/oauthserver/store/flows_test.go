package store

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/luikyv/go-oidc/pkg/goidc"
)

// sessionJSON encodes an authorization session that holds vr under the
// varroa key, as the authorize route stores it.
func sessionJSON(t *testing.T, id string, vr VarroaRequest, expires int) []byte {
	t.Helper()
	raw, err := json.Marshal(goidc.AuthnSession{ID: id, ExpiresAt: expires, Store: map[string]any{"varroa": vr}})
	if err != nil {
		t.Fatalf("encode session: %v", err)
	}
	return raw
}

// testFlows checks the request share of the flows bucket, the request update
// at a revision, the code and replay reads, and the not-found answers.
func testFlows(t *testing.T) {
	ctx := context.Background()

	t.Run("request share refuses while codes and replays pass", func(t *testing.T) {
		s, _ := newTestStore(t, Config{Counts: Counts{Flows: 4}})
		raw := sessionJSON(t, "r", VarroaRequest{State: "s"}, 0)
		for _, id := range []string{"r1", "r2"} {
			if err := s.CreateRequest(ctx, id, raw); err != nil {
				t.Fatalf("CreateRequest %s: %v", id, err)
			}
		}
		full, err := s.RequestShareFull(ctx)
		if err != nil || !full {
			t.Fatalf("RequestShareFull = %v, %v; want true at the share", full, err)
		}
		if err := s.CreateRequest(ctx, "r3", raw); err != ErrFull {
			t.Fatalf("CreateRequest at the share = %v; want ErrFull", err)
		}
		if err := s.CreateCode(ctx, Hash32("code-1"), "grant-1"); err != nil {
			t.Fatalf("CreateCode at the share: %v", err)
		}
		if err := s.CreateReplay(ctx, "replay-1", Replay{GrantID: "grant-1"}); err != nil {
			t.Fatalf("CreateReplay at the share: %v", err)
		}
		if err := s.CreateCode(ctx, Hash32("code-2"), "grant-2"); err != ErrFull {
			t.Fatalf("CreateCode at the bucket count = %v; want ErrFull", err)
		}
	})

	t.Run("request update at an old revision conflicts", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		raw := sessionJSON(t, "u", VarroaRequest{State: "s"}, 0)
		if err := s.CreateRequest(ctx, "u1", raw); err != nil {
			t.Fatalf("CreateRequest: %v", err)
		}
		_, _, rev, err := s.ReadRequest(ctx, "u1")
		if err != nil {
			t.Fatalf("ReadRequest: %v", err)
		}
		if _, err := s.UpdateRequest(ctx, "u1", raw, rev); err != nil {
			t.Fatalf("update at the current revision: %v", err)
		}
		if _, err := s.UpdateRequest(ctx, "u1", raw, rev); err != ErrConflict {
			t.Fatalf("update at an old revision = %v; want ErrConflict", err)
		}
	})

	t.Run("request view decodes the varroa state", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		at := testNow()
		vr := VarroaRequest{
			State: "state-value", Nonce: "nonce-value", BrowserHash: "hash-value",
			Client:    Snapshot{ID: "client-a", Name: "Client A", Kind: "dynamic", GrantTypes: []string{"authorization_code"}},
			Decider:   Decider{Sub: "subject", Owner: "user:x", Extra: map[string]string{"k": "v"}},
			DecidedAt: at,
		}
		expires := int(at.Add(time.Minute).Unix())
		if err := s.CreateRequest(ctx, "v1", sessionJSON(t, "v1", vr, expires)); err != nil {
			t.Fatalf("CreateRequest: %v", err)
		}
		view, raw, rev, err := s.ReadRequest(ctx, "v1")
		if err != nil || rev == 0 || len(raw) == 0 {
			t.Fatalf("ReadRequest = %v, revision %d, %v; want the request", view.ID, rev, err)
		}
		if view.ID != "v1" || view.ExpiresAt.Unix() != int64(expires) || !reflect.DeepEqual(view.Varroa, vr) {
			t.Fatalf("view = %+v; want the request ID, its expiry, and the varroa state", view)
		}
	})

	t.Run("code and replay round trip, and missing ones are not found", func(t *testing.T) {
		s, _ := newTestStore(t, Config{})
		if err := s.CreateCode(ctx, Hash32("code-a"), "grant-a"); err != nil {
			t.Fatalf("CreateCode: %v", err)
		}
		idx, err := s.ReadCode(ctx, Hash32("code-a"))
		if err != nil || idx.GrantID != "grant-a" {
			t.Fatalf("ReadCode = %+v, %v; want the grant of the code", idx, err)
		}
		rec := Replay{GrantID: "grant-a", ClientID: "client-a", P: "p", Status: 200, ContentType: "application/json",
			Salt: []byte{1, 2}, Nonce: []byte{3, 4}, Ciphertext: []byte{5, 6}}
		if err := s.CreateReplay(ctx, "rep-a", rec); err != nil {
			t.Fatalf("CreateReplay: %v", err)
		}
		got, err := s.ReadReplay(ctx, "rep-a")
		if err != nil || !reflect.DeepEqual(got, rec) {
			t.Fatalf("ReadReplay = %+v, %v; want the record", got, err)
		}
		if _, err := s.ReadCode(ctx, Hash32("missing")); err != ErrNotFound {
			t.Fatalf("ReadCode of a missing code = %v; want ErrNotFound", err)
		}
		if _, err := s.ReadReplay(ctx, "missing"); err != ErrNotFound {
			t.Fatalf("ReadReplay of a missing replay = %v; want ErrNotFound", err)
		}
		if _, _, _, err := s.ReadRequest(ctx, "missing"); err != ErrNotFound {
			t.Fatalf("ReadRequest of a missing request = %v; want ErrNotFound", err)
		}
	})
}
