package identity

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// The files of the keys. A Secret has one data key for each file.
const (
	FileCurrent  = "current.pem"
	FileNext     = "next.pem"
	FilePrevious = "previous.pub"
	// FileRotatedAt holds the time when the keys got their present states.
	FileRotatedAt = "rotated-at"
)

// The states of a key.
const (
	StateCurrent  = "current"
	StateNext     = "next"
	StatePrevious = "previous"
)

const (
	keyBits        = 2048
	reloadInterval = 10 * time.Second
	pemPrivate     = "PRIVATE KEY"
	pemPublic      = "PUBLIC KEY"
)

// ErrNoKey says that a KeySet has read no usable key yet.
var ErrNoKey = errors.New("no identity key is loaded")

// FileError names a key file that is not usable. It holds no byte of the file.
type FileError struct {
	File    string
	Problem string
}

func (e *FileError) Error() string { return e.File + " " + e.Problem }

// PublicKey is the public part of one key.
type PublicKey struct {
	KID   string
	State string
	PEM   string
	// Since is the time when the key got this state.
	Since time.Time
}

// MintKeys makes the files of a new key set. The answer holds private keys: a
// caller only stores it.
func MintKeys(now time.Time) (map[string][]byte, error) {
	current, err := newPrivateKey()
	if err != nil {
		return nil, err
	}
	next, err := newPrivateKey()
	if err != nil {
		return nil, err
	}
	return map[string][]byte{FileCurrent: current, FileNext: next, FileRotatedAt: formatTime(now)}, nil
}

// RotateKeys returns the files after one rotation, and leaves data as it is.
// The next key becomes the current key, and only the public part of the old
// current key stays. The answer holds private keys: a caller only stores it.
func RotateKeys(data map[string][]byte, now time.Time) (map[string][]byte, error) {
	keys, err := PublicKeysOf(data)
	if err != nil {
		return nil, err
	}
	next, err := newPrivateKey()
	if err != nil {
		return nil, err
	}
	return map[string][]byte{
		FileCurrent:   slices.Clone(data[FileNext]),
		FileNext:      next,
		FilePrevious:  []byte(keys[0].PEM),
		FileRotatedAt: formatTime(now),
	}, nil
}

// PublicKeysOf returns the public keys of the files: current, next, and
// previous when it exists. A file that is not usable gives a *FileError.
func PublicKeysOf(data map[string][]byte) ([]PublicKey, error) {
	r, err := parseRing(data)
	return r.public, err
}

// Thumbprint returns the RFC 7638 thumbprint of a public key, with SHA-256.
func Thumbprint(key crypto.PublicKey) (string, error) {
	sum, err := (&jose.JSONWebKey{Key: key}).Thumbprint(crypto.SHA256)
	if err != nil {
		return "", fmt.Errorf("thumbprint of the public key: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(sum), nil
}

// ring is one version of the key files. The private key is inside sign, because
// fmt prints the fields of a struct and never the variables of a function.
type ring struct {
	public []PublicKey
	sign   func(claims []byte) (string, error)
}

func parseRing(data map[string][]byte) (ring, error) {
	since, err := time.Parse(time.RFC3339, string(data[FileRotatedAt]))
	if err != nil {
		return ring{}, &FileError{FileRotatedAt, "holds no time"}
	}
	current, err := parsePrivate(data, FileCurrent)
	if err != nil {
		return ring{}, err
	}
	next, err := parsePrivate(data, FileNext)
	if err != nil {
		return ring{}, err
	}
	type stated struct {
		state, file string
		key         *rsa.PublicKey
	}
	states := []stated{{StateCurrent, FileCurrent, &current.PublicKey}, {StateNext, FileNext, &next.PublicKey}}
	if text, ok := data[FilePrevious]; ok {
		previous, err := parsePublic(text)
		if err != nil {
			return ring{}, &FileError{FilePrevious, "holds no RSA public key"}
		}
		states = append(states, stated{StatePrevious, FilePrevious, previous})
	}
	var r ring
	for _, s := range states {
		kid, err := Thumbprint(s.key)
		if err != nil {
			return ring{}, err
		}
		// The status and the JWKS name a key by its id, so an id is there once.
		if slices.ContainsFunc(r.public, func(k PublicKey) bool { return k.KID == kid }) {
			return ring{}, &FileError{s.file, "holds a key that another file also holds"}
		}
		text, err := encodePublic(s.key)
		if err != nil {
			return ring{}, err
		}
		r.public = append(r.public, PublicKey{KID: kid, State: s.state, PEM: text, Since: since})
	}
	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: current, KeyID: r.public[0].KID}},
		(&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		return ring{}, &FileError{FileCurrent, "holds a key that cannot sign"}
	}
	r.sign = func(claims []byte) (string, error) {
		signed, err := signer.Sign(claims)
		if err != nil {
			return "", err
		}
		return signed.CompactSerialize()
	}
	return r, nil
}

func newPrivateKey() ([]byte, error) {
	key, err := rsa.GenerateKey(rand.Reader, keyBits)
	if err != nil {
		return nil, fmt.Errorf("make an identity key: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("encode an identity key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: pemPrivate, Bytes: der}), nil
}

// parsePrivate drops the error of the parser, so no text about a private key
// leaves this function.
func parsePrivate(data map[string][]byte, file string) (*rsa.PrivateKey, error) {
	bad := &FileError{file, fmt.Sprintf("holds no RSA private key of %d bits or more", keyBits)}
	block, _ := pem.Decode(data[file])
	if block == nil || block.Type != pemPrivate {
		return nil, bad
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, bad
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok || key.N.BitLen() < keyBits {
		return nil, bad
	}
	return key, nil
}

func parsePublic(text []byte) (*rsa.PublicKey, error) {
	block, _ := pem.Decode(text)
	if block == nil || block.Type != pemPublic {
		return nil, errors.New("the text holds no public key in PEM form")
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse the public key: %w", err)
	}
	key, ok := parsed.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("the public key is no RSA key")
	}
	return key, nil
}

func encodePublic(key *rsa.PublicKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		return "", fmt.Errorf("encode the public key: %w", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: pemPublic, Bytes: der})), nil
}

func formatTime(t time.Time) []byte { return []byte(t.UTC().Format(time.RFC3339)) }

// KeySet signs with the key files of a directory. It prints [redacted].
type KeySet struct {
	dir string

	mu   sync.RWMutex
	ring ring
}

// LoadKeySet reads the key files of dir. With an error, the KeySet is usable
// too: it has no key until Run reads good files.
func LoadKeySet(dir string) (*KeySet, error) {
	s := &KeySet{dir: dir}
	return s, s.reload()
}

// Run reads the files every 10 seconds until ctx ends. Files that are not usable
// change nothing, so the last good key continues to sign.
func (s *KeySet) Run(ctx context.Context, logger *slog.Logger) {
	ticker := time.NewTicker(reloadInterval)
	defer ticker.Stop()
	kid, problem := "", ""
	for {
		text := ""
		if err := s.reload(); err != nil {
			text = err.Error()
		}
		if text != problem && text != "" {
			logger.Warn("the identity key files are not usable, the last good key stays", "error", text)
		}
		problem = text
		if keys := s.PublicKeys(); len(keys) > 0 && keys[0].KID != kid {
			kid = keys[0].KID
			logger.Info("the current identity key", "kid", kid)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Sign returns the signed form of claims with the current key. exp is the end of
// the token, and claims must hold the same time.
func (s *KeySet) Sign(claims any, exp time.Time) (Token, error) {
	s.mu.RLock()
	sign := s.ring.sign
	s.mu.RUnlock()
	if sign == nil {
		return Token{}, ErrNoKey
	}
	body, err := json.Marshal(claims)
	if err != nil {
		return Token{}, fmt.Errorf("encode the claims: %w", err)
	}
	raw, err := sign(body)
	if err != nil {
		return Token{}, fmt.Errorf("sign the identity: %w", err)
	}
	return NewToken(raw, exp), nil
}

// PublicKeys returns the public keys, with the current key first.
func (s *KeySet) PublicKeys() []PublicKey {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.ring.public)
}

func (s *KeySet) reload() error {
	data, err := readKeyFiles(s.dir)
	if err != nil {
		return err
	}
	r, err := parseRing(data)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ring = r
	return nil
}

// readKeyFiles reads one version of the files. The kubelet changes a mounted
// Secret with one move of the link ..data, so the resolved directory never
// mixes two versions.
func readKeyFiles(dir string) (map[string][]byte, error) {
	if target, err := filepath.EvalSymlinks(filepath.Join(dir, "..data")); err == nil {
		dir = target
	}
	data := map[string][]byte{}
	for _, name := range []string{FileCurrent, FileNext, FilePrevious, FileRotatedAt} {
		text, err := os.ReadFile(filepath.Join(dir, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read the identity keys: %w", err)
		}
		data[name] = text
	}
	return data, nil
}

// Format prints [redacted] for each verb.
func (*KeySet) Format(s fmt.State, _ rune) { _, _ = io.WriteString(s, redacted) }

// String returns [redacted].
func (*KeySet) String() string { return redacted }

// LogValue returns [redacted].
func (*KeySet) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalJSON returns an error.
func (*KeySet) MarshalJSON() ([]byte, error) { return nil, errKeySetEncode }

var errKeySetEncode = errors.New("an identity key set has no encoded form")
