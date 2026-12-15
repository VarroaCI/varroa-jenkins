package store

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/luikyv/go-oidc/pkg/goidc"
)

// roundTrip encodes v as JSON and decodes it into a new value of its type.
func roundTrip[T any](t *testing.T, v T) T {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	var out T
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal %T: %v", v, err)
	}
	return out
}

func TestRecords(t *testing.T) {
	// UTC times without a monotonic reading survive a JSON round trip.
	at := time.Unix(1_800_000_000, 0).UTC()
	snap := Snapshot{ID: "dcr_x", Name: "App", Kind: "dynamic", IDHost: "", RedirectURI: "http://127.0.0.1/cb",
		GrantTypes: []string{"authorization_code", "refresh_token"}, LoopbackOnly: true}
	decider := Decider{Sub: "s", PreferredUsername: "alice", Email: "a@example.com", Name: "Alice", Owner: "alice",
		OwnerKind: "user", UserRef: "alice", UserUID: "uid-1", Extra: map[string]string{"k": "v"}}
	varroa := VarroaRequest{State: "pending", Decision: "approved", Nonce: "n", BrowserHash: "h", BoundTo: "alice",
		Ceiling: "mcp:write", Scope: "mcp:read mcp:write", DecidedAt: at, Client: snap, Decider: decider}

	t.Run("round trip", func(t *testing.T) {
		grant := GrantRecord{
			Grant:     goidc.Grant{ID: "0123456789abcdef0123456789abcdef", ClientID: "dcr_x", Scopes: "mcp:read", CreatedAt: 5},
			Owner:     "alice",
			OwnerKind: "user",
			UserRef:   "alice",
			UserUID:   "uid-1",
			Client:    snap,
			Identity:  Identity{Sub: "s", Email: "a@example.com", Name: "Alice", PreferredUsername: "alice", Extra: map[string]string{"k": "v"}},
			Refresh:   Refresh{Current: []byte("0123456789abcdef"), Previous: PackPrevious([]PreviousEntry{{Hash: []byte("fedcba9876543210"), T: at}})},
			AccessTokens: []AccessEntry{
				{Hash: "aa", ExpiresAt: at, Scope: "mcp:read", Canonical: true},
			},
			CreatedAt:         at,
			AbsoluteExpiresAt: at.Add(time.Hour),
			LastUsedAt:        at,
			RevokedReason:     "user",
		}
		client := ClientRecord{ClientID: "dcr_x", ClientName: "App", RedirectURIs: []string{"https://a.example/cb"},
			GrantTypes: []string{"authorization_code"}, CreatedAt: at, LastUsedAt: at}
		tombstone := ClientRecord{ClientID: "dcr_x", Deleted: true, DeletedAt: at}
		replay := Replay{GrantID: "g", ClientID: "c", P: "p", Status: 200, ContentType: "application/json",
			Salt: []byte("salt"), Nonce: []byte("nonce"), Ciphertext: []byte("ciphertext")}

		if got := roundTrip(t, varroa); !reflect.DeepEqual(got, varroa) {
			t.Errorf("VarroaRequest = %+v; want %+v", got, varroa)
		}
		if got := roundTrip(t, grant); !reflect.DeepEqual(got, grant) {
			t.Errorf("GrantRecord = %+v; want %+v", got, grant)
		}
		if got := roundTrip(t, client); !reflect.DeepEqual(got, client) {
			t.Errorf("ClientRecord = %+v; want %+v", got, client)
		}
		if got := roundTrip(t, tombstone); !reflect.DeepEqual(got, tombstone) {
			t.Errorf("tombstone = %+v; want %+v", got, tombstone)
		}
		if got := roundTrip(t, replay); !reflect.DeepEqual(got, replay) {
			t.Errorf("Replay = %+v; want %+v", got, replay)
		}
		if got := roundTrip(t, CodeIndex{GrantID: "g"}); got.GrantID != "g" {
			t.Errorf("CodeIndex = %+v", got)
		}
	})

	t.Run("D12 field names", func(t *testing.T) {
		b, err := json.Marshal(ClientRecord{ClientID: "dcr_x", Deleted: true, DeletedAt: at})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var fields map[string]any
		if err := json.Unmarshal(b, &fields); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(fields) != 3 || fields["clientId"] != "dcr_x" || fields["deleted"] != true || fields["deletedAt"] == nil {
			t.Fatalf("tombstone fields = %v; want clientId, deleted, and deletedAt only", fields)
		}
	})

	t.Run("DecodeVarroa", func(t *testing.T) {
		as := &goidc.AuthnSession{ID: "req1", Store: map[string]any{"varroa": varroa}}
		saved := roundTrip(t, *as)
		if _, isMap := saved.Store["varroa"].(map[string]any); !isMap {
			t.Fatalf("a loaded session holds %T; want map[string]any", saved.Store["varroa"])
		}
		fromMap, err := DecodeVarroa(saved.Store["varroa"])
		if err != nil {
			t.Fatalf("decode the map: %v", err)
		}
		fromStruct, err := DecodeVarroa(varroa)
		if err != nil {
			t.Fatalf("decode the struct: %v", err)
		}
		if !reflect.DeepEqual(fromMap, varroa) || !reflect.DeepEqual(fromStruct, varroa) {
			t.Fatalf("decoded %+v and %+v; want %+v", fromMap, fromStruct, varroa)
		}
		if _, err := DecodeVarroa(func() {}); err == nil {
			t.Fatal("DecodeVarroa accepted a value that JSON cannot encode")
		}
	})

	t.Run("BrowserMatches", func(t *testing.T) {
		raw := make([]byte, 32)
		_, _ = rand.Read(raw)
		cookie := base64.RawURLEncoding.EncodeToString(raw)
		hash := BrowserHash(cookie)
		if !BrowserMatches(cookie, hash) {
			t.Fatal("the cookie value does not match its hash")
		}
		for name, v := range map[string]string{"raw bytes": string(raw), "another value": cookie + "x", "empty": ""} {
			if BrowserMatches(v, hash) {
				t.Errorf("%s matches the hash", name)
			}
		}
	})

	t.Run("hashes", func(t *testing.T) {
		if got := Owner16("alice"); len(got) != 16 || got != Owner16("alice") || got == Owner16("bob") {
			t.Errorf("Owner16 = %q", got)
		}
		if got := Hash32("code"); len(got) != 32 {
			t.Errorf("Hash32 = %q; want 32 hex characters", got)
		}
	})
}
