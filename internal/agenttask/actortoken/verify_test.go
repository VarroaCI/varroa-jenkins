package actortoken

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

const (
	issuer = "https://idp.ate-system.svc"
	runID  = "019a0000-0000-7000-8000-000000000001"
)

type issuerFixture struct {
	keys  jose.JSONWebKeySet
	reads int
	down  bool
	now   time.Time
	v     *Verifier
}

func newIssuer(t *testing.T) *issuerFixture {
	t.Helper()
	f := &issuerFixture{now: time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.reads++
		if f.down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(f.keys)
	}))
	t.Cleanup(srv.Close)
	f.v = &Verifier{
		JWKSURL: srv.URL, Issuer: issuer, Audience: "varroa-agent-tasks", Atespace: "varroa",
		HTTP: srv.Client(), Now: func() time.Time { return f.now },
	}
	return f
}

// newKey makes a P-256 key. It publishes the public half when publish is true.
func (f *issuerFixture) newKey(t *testing.T, kid string, publish bool) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if publish {
		f.keys.Keys = append(f.keys.Keys, jose.JSONWebKey{Key: key.Public(), KeyID: kid, Algorithm: "ES256", Use: "sig"})
	}
	return key
}

func (f *issuerFixture) claims() jwt.Claims {
	return jwt.Claims{
		Issuer: issuer, Subject: "actor/varroa/" + runID, Audience: jwt.Audience{"varroa-agent-tasks"},
		IssuedAt: jwt.NewNumericDate(f.now), Expiry: jwt.NewNumericDate(f.now.Add(time.Hour)),
	}
}

func sign(t *testing.T, alg jose.SignatureAlgorithm, key any, kid string, claims jwt.Claims) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: jose.JSONWebKey{Key: key, KeyID: kid}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestVerifyAcceptsAnActorToken(t *testing.T) {
	f := newIssuer(t)
	key := f.newKey(t, "k1", true)
	raw := sign(t, jose.ES256, key, "k1", f.claims())
	for range 2 {
		if got, err := f.v.Verify(context.Background(), raw); err != nil || got != runID {
			t.Fatalf("Verify = %q, %v", got, err)
		}
	}
	if f.reads != 1 {
		t.Errorf("the key set was read %d times, want 1", f.reads)
	}
	f.now = f.now.Add(keySetTTL)
	if _, err := f.v.Verify(context.Background(), raw); err != nil || f.reads != 2 {
		t.Errorf("after the cache time: %v, %d reads", err, f.reads)
	}
}

func TestVerifyRefuses(t *testing.T) {
	f := newIssuer(t)
	key := f.newKey(t, "k1", true)
	edited := func(edit func(c *jwt.Claims)) string {
		c := f.claims()
		edit(&c)
		return sign(t, jose.ES256, key, "k1", c)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f.keys.Keys = append(f.keys.Keys, jose.JSONWebKey{Key: rsaKey.Public(), KeyID: "rsa", Algorithm: "RS256", Use: "sig"})

	for name, raw := range map[string]string{
		"wrong audience": edited(func(c *jwt.Claims) { c.Audience = jwt.Audience{"other"} }),
		"no audience":    edited(func(c *jwt.Claims) { c.Audience = nil }),
		"wrong issuer":   edited(func(c *jwt.Claims) { c.Issuer = "https://idp.other.svc" }),
		"wrong atespace": edited(func(c *jwt.Claims) { c.Subject = "actor/other/" + runID }),
		"longer subject": edited(func(c *jwt.Claims) { c.Subject += "/more" }),
		"no run id":      edited(func(c *jwt.Claims) { c.Subject = "actor/varroa/" }),
		"other subject":  edited(func(c *jwt.Claims) { c.Subject = runID }),
		"expired":        edited(func(c *jwt.Claims) { c.Expiry = jwt.NewNumericDate(f.now.Add(-time.Minute)) }),
		"no expiry":      edited(func(c *jwt.Claims) { c.Expiry = nil }),
		"RS256":          sign(t, jose.RS256, rsaKey, "rsa", f.claims()),
		"other key":      sign(t, jose.ES256, f.newKey(t, "", false), "k1", f.claims()),
		"no key id":      sign(t, jose.ES256, key, "", f.claims()),
		"not a token":    "a.b.c",
	} {
		got, err := f.v.Verify(context.Background(), raw)
		if got != "" || !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Verify = %q, %v", name, got, err)
		}
		if err != nil && strings.Contains(err.Error(), raw) {
			t.Errorf("%s: the error holds the token", name)
		}
	}
}

func TestVerifyReadsTheKeySetAgainForAnUnknownKey(t *testing.T) {
	f := newIssuer(t)
	first := f.newKey(t, "k1", true)
	if _, err := f.v.Verify(context.Background(), sign(t, jose.ES256, first, "k1", f.claims())); err != nil {
		t.Fatal(err)
	}
	second := f.newKey(t, "k2", true)
	raw := sign(t, jose.ES256, second, "k2", f.claims())
	if _, err := f.v.Verify(context.Background(), raw); !errors.Is(err, ErrInvalid) || f.reads != 1 {
		t.Errorf("a new key set: %v, %d reads", err, f.reads)
	}
	f.now = f.now.Add(keySetMinAge)
	if got, err := f.v.Verify(context.Background(), raw); err != nil || got != runID || f.reads != 2 {
		t.Errorf("Verify = %q, %v after %d reads", got, err, f.reads)
	}
}

func TestVerifyWithNoKeySetIsNoRefusal(t *testing.T) {
	f := newIssuer(t)
	key := f.newKey(t, "k1", true)
	f.down = true
	raw := sign(t, jose.ES256, key, "k1", f.claims())
	if _, err := f.v.Verify(context.Background(), raw); !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrInvalid) {
		t.Errorf("error = %v", err)
	}
	f.down = false
	if _, err := f.v.Verify(context.Background(), raw); err != nil {
		t.Errorf("after the issuer is back: %v", err)
	}
}
