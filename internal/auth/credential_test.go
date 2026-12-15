package auth

import (
	"context"
	"reflect"
	"testing"
)

// TestCredentialKind checks the credential round trip through the context,
// the MayWrite rule of each kind, and the kinds that the middleware sets.
func TestCredentialKind(t *testing.T) {
	t.Run("context", func(t *testing.T) {
		kinds := []CredentialKind{"session", "apikey", "oauth", "ticket", "schedule", "tenantagent"}
		for _, k := range kinds {
			want := Credential{Kind: k, KeyPrefix: "p", ClientID: "c", ClientName: "n", GrantID: "g", Scopes: []string{"mcp:read"}}
			ctx := ContextWithCredential(context.Background(), want)
			got, ok := CredentialFrom(ctx)
			if !ok || !reflect.DeepEqual(got, want) {
				t.Fatalf("kind %s: got %+v ok %v, want %+v", k, got, ok, want)
			}
		}
		if _, ok := CredentialFrom(context.Background()); ok {
			t.Fatal("a context with no credential reports one")
		}
	})

	t.Run("may-write", func(t *testing.T) {
		if !(Credential{Kind: "apikey"}).MayWrite() {
			t.Error("apikey must be allowed to write")
		}
		if !(Credential{Kind: "oauth", Scopes: []string{"mcp:write"}}).MayWrite() {
			t.Error("oauth with mcp:write must be allowed to write")
		}
		if (Credential{Kind: "oauth", Scopes: []string{"mcp:read"}}).MayWrite() {
			t.Error("oauth without mcp:write must not be allowed to write")
		}
		if (Credential{Kind: "oauth"}).MayWrite() {
			t.Error("oauth with no scope must not be allowed to write")
		}
	})

	t.Run("middleware", credentialKindMiddleware)
}
