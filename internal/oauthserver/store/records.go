// Package store keeps the OAuth records of the BFF in four NATS KV buckets.
// The grant record is the only authoritative record. The code index, the
// replay records, and the client touch are auxiliary. No record holds a token
// in clear text.
package store

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/luikyv/go-oidc/pkg/goidc"
)

// Snapshot is the client of one request, as the authorize route found it.
// The callback reads the client from the snapshot, never from a new lookup.
type Snapshot struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Kind        string   `json:"kind"`
	Verified    bool     `json:"verified"`
	IDHost      string   `json:"idHost"`
	RedirectURI string   `json:"redirectUri"`
	GrantTypes  []string `json:"grantTypes"`
	// LoopbackOnly is true when each registered redirect URI is http on a
	// loopback host.
	LoopbackOnly bool `json:"loopbackOnly"`
}

// Decider is the account that approved or denied a request. OwnerKind is
// "user" or "ldap". An "ldap" decider has no UserRef and no UserUID.
type Decider struct {
	Sub               string            `json:"sub"`
	PreferredUsername string            `json:"preferredUsername"`
	Email             string            `json:"email"`
	Name              string            `json:"name"`
	Owner             string            `json:"owner"`
	OwnerKind         string            `json:"ownerKind"`
	UserRef           string            `json:"userRef"`
	UserUID           string            `json:"userUID"`
	Extra             map[string]string `json:"extra,omitempty"`
}

// VarroaRequest is the Varroa part of a request. It is the value of
// AuthnSession.Store["varroa"] under the key req.<requestId>.
type VarroaRequest struct {
	State       string    `json:"state"`
	Decision    string    `json:"decision"`
	Nonce       string    `json:"nonce"`
	BrowserHash string    `json:"browserHash"`
	BoundTo     string    `json:"boundTo"`
	Ceiling     string    `json:"ceiling"`
	Scope       string    `json:"scope"`
	DecidedAt   time.Time `json:"decidedAt"`
	Client      Snapshot  `json:"client"`
	Decider     Decider   `json:"decider"`
}

// RequestView is one request as the consent routes read it.
type RequestView struct {
	ID        string
	ExpiresAt time.Time
	Varroa    VarroaRequest
}

// Decision is the answer of a user on a request. Decision is "approved" or
// "denied".
type Decision struct {
	Decision  string
	Scope     string
	DecidedAt time.Time
	Decider   Decider
}

// CodeIndex is the value of code.<hash32>. It names the grant of a code.
type CodeIndex struct {
	GrantID string `json:"grantId"`
}

// Replay is the value of replay.<hNew16>: the sealed answer of one refresh.
type Replay struct {
	GrantID     string `json:"grantId"`
	ClientID    string `json:"clientId"`
	P           string `json:"p"`
	Status      int    `json:"status"`
	ContentType string `json:"contentType"`
	Salt        []byte `json:"salt"`
	Nonce       []byte `json:"nonce"`
	Ciphertext  []byte `json:"ciphertext"`
}

// AccessEntry is one issued access token of a grant. Hash is the hex
// SHA-256 of the token. Scope is the canonical scope.
type AccessEntry struct {
	Hash      string    `json:"hash"`
	ExpiresAt time.Time `json:"expiresAt"`
	Scope     string    `json:"scope"`
	Canonical bool      `json:"canonical"`
}

// Refresh holds the refresh token hashes of a grant. Current is the first 16
// bytes of the SHA-256 of the live token. Previous is the packed list of the
// replaced tokens (PackPrevious).
type Refresh struct {
	Current  []byte `json:"current"`
	Previous string `json:"previous"`
}

// Identity is the identity that a grant answers to the MCP endpoint.
type Identity struct {
	Sub               string            `json:"sub"`
	Email             string            `json:"email"`
	Name              string            `json:"name"`
	PreferredUsername string            `json:"preferredUsername"`
	Extra             map[string]string `json:"extra,omitempty"`
}

// GrantRecord is the value of grant.<owner16>.<random16>. Grant.AuthCode,
// Grant.RefreshToken, and Grant.Store are always empty at rest. AccessTokens
// holds 4 entries at most.
type GrantRecord struct {
	Grant             goidc.Grant   `json:"grant"`
	Owner             string        `json:"owner"`
	OwnerKind         string        `json:"ownerKind"`
	UserRef           string        `json:"userRef"`
	UserUID           string        `json:"userUID"`
	Client            Snapshot      `json:"client"`
	Identity          Identity      `json:"identity"`
	Refresh           Refresh       `json:"refresh"`
	AccessTokens      []AccessEntry `json:"accessTokens"`
	CreatedAt         time.Time     `json:"createdAt"`
	AbsoluteExpiresAt time.Time     `json:"absoluteExpiresAt"`
	LastUsedAt        time.Time     `json:"lastUsedAt"`
	RevokedReason     string        `json:"revokedReason,omitempty"`
}

// ClientRecord is the value of client.<clientId> of a dynamic client. A
// tombstone holds only ClientID, Deleted, and DeletedAt, and exists in the
// active bucket only.
type ClientRecord struct {
	ClientID     string    `json:"clientId"`
	ClientName   string    `json:"clientName,omitempty"`
	RedirectURIs []string  `json:"redirectUris,omitempty"`
	GrantTypes   []string  `json:"grantTypes,omitempty"`
	CreatedAt    time.Time `json:"createdAt,omitzero"`
	LastUsedAt   time.Time `json:"lastUsedAt,omitzero"`
	Deleted      bool      `json:"deleted,omitempty"`
	DeletedAt    time.Time `json:"deletedAt,omitzero"`
}

// Errors of the store. ErrFull and ErrTooLarge answer 503. ErrGrantLimit
// answers 409 with the code grant_limit. ErrGrantTooLarge sends the callback
// to the error page with the code server_error. ErrFetchBusy is the answer
// of the metadata fetcher when it refuses a lookup for load.
var (
	ErrNotFound       = errors.New("oauth store: not found")
	ErrConflict       = errors.New("oauth store: conflict")
	ErrFull           = errors.New("oauth store: admission count reached")
	ErrTooLarge       = errors.New("oauth store: value too large")
	ErrGrantTooLarge  = errors.New("oauth store: grant above 11 KiB")
	ErrGrantLimit     = errors.New("oauth store: grant limit reached")
	ErrOwnerGone      = errors.New("oauth store: owner gone")
	ErrOwnerRead      = errors.New("oauth store: owner read failed")
	ErrRevokeConflict = errors.New("oauth store: revocation conflict")
	ErrFetchBusy      = errors.New("oauth store: metadata fetch busy")
)

// Owner16 gives the first 16 hex characters of the SHA-256 of an owner key.
// It is the first part of a grant ID and of a grant key.
func Owner16(ownerKey string) string {
	sum := sha256.Sum256([]byte(ownerKey))
	return hex.EncodeToString(sum[:])[:16]
}

// Hash32 gives the first 32 hex characters of the SHA-256 of v.
func Hash32(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])[:32]
}

// BindingCookiePrefix starts the name of the binding cookie of a request:
// varroa_oauth_<request id>. The authorize route sets the cookie. The
// callback and the consent request routes read it.
const BindingCookiePrefix = "varroa_oauth_"

// BrowserHash gives the hex SHA-256 of a binding cookie value, as the
// browser sends it.
func BrowserHash(cookieValue string) string {
	sum := sha256.Sum256([]byte(cookieValue))
	return hex.EncodeToString(sum[:])
}

// BrowserMatches compares the hash of a binding cookie value with a stored
// hash in constant time.
func BrowserMatches(cookieValue, hash string) bool {
	return subtle.ConstantTimeCompare([]byte(BrowserHash(cookieValue)), []byte(hash)) == 1
}

// DecodeVarroa decodes AuthnSession.Store["varroa"]. The session holds the
// struct in the request that wrote it and a map after a load from the store,
// so each reader decodes through JSON.
func DecodeVarroa(v any) (VarroaRequest, error) {
	var out VarroaRequest
	b, err := json.Marshal(v)
	if err != nil {
		return VarroaRequest{}, err
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return VarroaRequest{}, err
	}
	return out, nil
}
