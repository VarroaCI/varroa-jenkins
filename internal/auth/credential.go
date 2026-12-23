package auth

import (
	"context"
	"errors"
	"slices"
)

// ErrUnavailable marks a verifier that could not read its store. The caller
// answers 503.
var ErrUnavailable = errors.New("verification temporarily unavailable")

// CredentialKind names the kind of credential that authenticated a request.
type CredentialKind string

// The credential kinds.
const (
	CredentialSession     CredentialKind = "session"
	CredentialAPIKey      CredentialKind = "apikey"
	CredentialOAuth       CredentialKind = "oauth"
	CredentialTicket      CredentialKind = "ticket"
	CredentialSchedule    CredentialKind = "schedule"
	CredentialTenantAgent CredentialKind = "tenantagent"
	CredentialAgentTask   CredentialKind = "agenttask"
)

// Credential describes the one credential that the middleware verified.
type Credential struct {
	Kind       CredentialKind
	KeyPrefix  string
	ClientID   string
	ClientName string
	GrantID    string
	Scopes     []string
}

type credentialKey struct{}

// ContextWithCredential returns a copy of ctx that carries c.
func ContextWithCredential(ctx context.Context, c Credential) context.Context {
	return context.WithValue(ctx, credentialKey{}, c)
}

// CredentialFrom returns the credential of the request, when one is set.
func CredentialFrom(ctx context.Context) (Credential, bool) {
	c, ok := ctx.Value(credentialKey{}).(Credential)
	return c, ok
}

// MayWrite reports whether the credential may call a write tool. Only an
// OAuth credential without the scope mcp:write may not.
func (c Credential) MayWrite() bool {
	if c.Kind != CredentialOAuth {
		return true
	}
	return slices.Contains(c.Scopes, "mcp:write")
}
