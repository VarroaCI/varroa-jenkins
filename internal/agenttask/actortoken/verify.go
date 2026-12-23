// Package actortoken checks the token that Agent Substrate gives to the egress
// gateway for one actor. The name of an actor is the run id.
package actortoken

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

const (
	keySetTTL = 5 * time.Minute
	// keySetMinAge is the least age of a key set that an unknown key id reads
	// again, so tokens with random key ids do not become a load on the issuer.
	keySetMinAge = 10 * time.Second
	// maxKeySetBytes bounds the key set answer.
	maxKeySetBytes = 1 << 20
	leeway         = 30 * time.Second
)

var (
	// ErrInvalid refuses a token.
	ErrInvalid = errors.New("the actor token is not valid")
	// ErrUnavailable means that the key set cannot be read. It is no refusal of
	// the token: a later check can succeed.
	ErrUnavailable = errors.New("the key set of the actor tokens is not available")
)

// Verifier checks actor tokens. Do not copy it after the first use.
type Verifier struct {
	JWKSURL  string
	Issuer   string
	Audience string
	Atespace string
	HTTP     *http.Client
	// Now is the clock. Nil means time.Now.
	Now func() time.Time

	mu     sync.Mutex
	keys   jose.JSONWebKeySet
	readAt time.Time
}

func (v *Verifier) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

// Verify returns the run id of a token. Each error is ErrInvalid or
// ErrUnavailable, and no error holds a part of the token.
func (v *Verifier) Verify(ctx context.Context, raw string) (runID string, err error) {
	tok, err := jwt.ParseSigned(raw, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil || len(tok.Headers) != 1 || tok.Headers[0].KeyID == "" {
		return "", fmt.Errorf("%w: not a signed ES256 token with a key id", ErrInvalid)
	}
	key, err := v.key(ctx, tok.Headers[0].KeyID)
	if err != nil {
		return "", err
	}
	var claims jwt.Claims
	if tok.Claims(key, &claims) != nil {
		return "", fmt.Errorf("%w: signature", ErrInvalid)
	}
	// ValidateWithLeeway accepts a token that has no expiry.
	if claims.Expiry == nil {
		return "", fmt.Errorf("%w: no expiry", ErrInvalid)
	}
	if claims.ValidateWithLeeway(jwt.Expected{Issuer: v.Issuer, AnyAudience: jwt.Audience{v.Audience}, Time: v.now()}, leeway) != nil {
		return "", fmt.Errorf("%w: issuer, audience, or time", ErrInvalid)
	}
	runID, ok := strings.CutPrefix(claims.Subject, "actor/"+v.Atespace+"/")
	if !ok || runID == "" || strings.Contains(runID, "/") {
		return "", fmt.Errorf("%w: subject", ErrInvalid)
	}
	return runID, nil
}

// key returns the public key of a key id. An unknown key id reads the set one
// more time.
func (v *Verifier) key(ctx context.Context, kid string) (*jose.JSONWebKey, error) {
	v.mu.Lock()
	keys, age := v.keys, v.now().Sub(v.readAt)
	v.mu.Unlock()
	if age < keySetTTL {
		if key := find(keys, kid); key != nil {
			return key, nil
		}
		if age < keySetMinAge {
			return nil, fmt.Errorf("%w: unknown key", ErrInvalid)
		}
	}
	keys, err := v.read(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	v.mu.Lock()
	v.keys, v.readAt = keys, v.now()
	v.mu.Unlock()
	if key := find(keys, kid); key != nil {
		return key, nil
	}
	return nil, fmt.Errorf("%w: unknown key", ErrInvalid)
}

func find(keys jose.JSONWebKeySet, kid string) *jose.JSONWebKey {
	for _, key := range keys.Key(kid) {
		if key.IsPublic() && key.Valid() {
			return &key
		}
	}
	return nil
}

func (v *Verifier) read(ctx context.Context) (jose.JSONWebKeySet, error) {
	var keys jose.JSONWebKeySet
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.JWKSURL, nil)
	if err != nil {
		return keys, err
	}
	resp, err := v.HTTP.Do(req)
	if err != nil {
		return keys, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return keys, fmt.Errorf("status %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxKeySetBytes)).Decode(&keys); err != nil {
		return keys, fmt.Errorf("decode: %w", err)
	}
	return keys, nil
}
