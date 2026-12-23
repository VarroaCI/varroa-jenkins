package token

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// maxFutureIat is how far a token's iat may lie ahead of this clock.
const maxFutureIat = 60 * time.Second

// KeyFile verifies tokens with the HMAC key of a mounted file.
type KeyFile struct {
	path string

	mu  sync.Mutex
	key []byte
}

// OpenKeyFile reads the key. A missing or short key fails here, so a broken
// mount stops the process before it serves a request.
func OpenKeyFile(path string) (*KeyFile, error) {
	key, err := ReadKey(path)
	if err != nil {
		return nil, err
	}
	return &KeyFile{path: path, key: key}, nil
}

// PeekKeyID returns the key id of a token with no check. The result routes a
// token to its verifier and proves nothing.
func PeekKeyID(raw string) (kid string, ok bool) {
	parts := strings.Split(raw, ".")
	var hdr header
	if len(parts) != 3 || decodePart(parts[0], &hdr) != nil {
		return "", false
	}
	return hdr.Kid, true
}

// PeekAudience returns the audience of a token with no check. The result
// routes a token to its verifier and proves nothing.
func PeekAudience(raw string) (aud string, ok bool) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return "", false
	}
	var c struct {
		Aud string `json:"aud"`
	}
	if decodePart(parts[1], &c) != nil {
		return "", false
	}
	return c.Aud, true
}

// Verify returns the claims of a token after the check of the algorithm, the
// key id, the signature, and the times. The caller checks the audience and each
// claim that names an object.
func (k *KeyFile) Verify(raw, kid string, now time.Time, life time.Duration) (Claims, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return Claims{}, errors.New("not a signed token")
	}
	var hdr header
	if err := decodePart(parts[0], &hdr); err != nil {
		return Claims{}, fmt.Errorf("header: %w", err)
	}
	if hdr.Alg != "HS256" || hdr.Kid != kid {
		return Claims{}, errors.New("unsupported header")
	}
	var c Claims
	if err := decodePart(parts[1], &c); err != nil {
		return Claims{}, fmt.Errorf("payload: %w", err)
	}
	if err := k.checkSignature(parts); err != nil {
		return Claims{}, err
	}
	if !time.Unix(c.Exp, 0).After(now) {
		return Claims{}, errors.New("token expired")
	}
	if time.Unix(c.Iat, 0).After(now.Add(maxFutureIat)) {
		return Claims{}, errors.New("token issued in the future")
	}
	if c.Exp-c.Iat > int64(life/time.Second) {
		return Claims{}, errors.New("token lifetime too long")
	}
	return c, nil
}

// checkSignature checks the HMAC over the signing input. On a mismatch it
// reads the key file once more, so a rotated key takes effect without a
// restart.
func (k *KeyFile) checkSignature(parts []string) error {
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return fmt.Errorf("signature: %w", err)
	}
	signing := parts[0] + "." + parts[1]
	k.mu.Lock()
	defer k.mu.Unlock()
	if macMatches(k.key, signing, sig) {
		return nil
	}
	key, err := ReadKey(k.path)
	if err != nil || !macMatches(key, signing, sig) {
		return errors.New("signature mismatch")
	}
	k.key = key
	return nil
}

// macMatches reports whether sig is the HMAC-SHA256 of signing under key.
func macMatches(key []byte, signing string, sig []byte) bool {
	if len(key) == 0 {
		return false
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(signing))
	return hmac.Equal(mac.Sum(nil), sig)
}

// decodePart decodes one unpadded base64url JSON segment.
func decodePart(seg string, into any) error {
	b, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, into)
}
