package openbao

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/secretstest"
)

// engineAdmin is the administrator of a new engine of the test. It makes the
// unlock key, the root token, and the signing keys of this run.
type engineAdmin struct {
	address string
	root    string
	unlock  string
	keys    map[secretstest.KeyName]*rsa.PrivateKey
}

// newEngineAdmin sets up an engine that nobody initialized before.
func newEngineAdmin(t *testing.T, address string) *engineAdmin {
	t.Helper()
	a := &engineAdmin{address: address, keys: map[secretstest.KeyName]*rsa.PrivateKey{}}
	for _, name := range []secretstest.KeyName{secretstest.KeyCurrent, secretstest.KeyNext, secretstest.KeyUnknown} {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		a.keys[name] = key
	}
	a.waitFor(t, "the first answer", func(status int) bool { return status == http.StatusNotImplemented })
	var made struct {
		Keys []string `json:"keys_base64"`
		Root string   `json:"root_token"`
	}
	a.do(t, http.MethodPut, "sys/init", map[string]any{"secret_shares": 1, "secret_threshold": 1}, &made)
	a.root, a.unlock = made.Root, made.Keys[0]
	a.unseal(t)

	a.do(t, http.MethodPost, "sys/auth/jwt", map[string]any{"type": "jwt"}, nil)
	a.do(t, http.MethodPost, "auth/jwt/config", map[string]any{
		"bound_issuer":           secretstest.Issuer,
		"jwt_validation_pubkeys": []string{a.publicKey(t, secretstest.KeyCurrent), a.publicKey(t, secretstest.KeyNext)},
	}, nil)
	a.do(t, http.MethodPost, "sys/mounts/"+secretstest.MountV1, map[string]any{"type": "kv", "options": map[string]any{"version": "1"}}, nil)
	a.do(t, http.MethodPost, "sys/mounts/"+secretstest.MountV2, map[string]any{"type": "kv", "options": map[string]any{"version": "2"}}, nil)
	return a
}

func (a *engineAdmin) fixture(t *testing.T) secretstest.Fixture {
	t.Helper()
	provider, err := New(v1alpha1.OpenBaoSpec{Address: a.address, KVMounts: []v1alpha1.KVMount{
		{Path: secretstest.MountV1, Version: 1}, {Path: secretstest.MountV2, Version: 2},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return secretstest.Fixture{
		Provider: provider,
		Write: func(t *testing.T, path string, data map[string]any) {
			api, v2 := dataPath(path)
			if v2 {
				data = map[string]any{"data": data}
			}
			a.do(t, http.MethodPost, api, data, nil)
		},
		Delete: func(t *testing.T, path string) {
			api, _ := dataPath(path)
			a.do(t, http.MethodDelete, api, nil, nil)
		},
		Allow: a.allow,
		Lock:  func(t *testing.T) { a.do(t, http.MethodPut, "sys/seal", nil, nil) },
		Unlock: func(t *testing.T) {
			a.unseal(t)
		},
		Sign: a.sign,
		Has:  func(c secretstest.Capability) bool { return c == secretstest.CapabilityKVVersions },
	}
}

// dataPath returns the path of the API for a reference.
func dataPath(path string) (api string, v2 bool) {
	if rest, ok := strings.CutPrefix(path, secretstest.MountV2+"/"); ok {
		return secretstest.MountV2 + "/data/" + rest, true
	}
	return path, false
}

func (a *engineAdmin) allow(t *testing.T, r secretstest.Rule) {
	t.Helper()
	var policy strings.Builder
	for _, p := range r.Paths {
		api, _ := dataPath(p)
		fmt.Fprintf(&policy, "path %q { capabilities = [\"read\"] }\n", api)
	}
	a.do(t, http.MethodPut, "sys/policies/acl/"+r.Role, map[string]any{"policy": policy.String()}, nil)
	a.do(t, http.MethodPost, "auth/jwt/role/"+r.Role, map[string]any{
		"role_type": "jwt", "user_claim": "sub", "bound_audiences": []string{secretstest.Audience},
		"bound_claims": r.Claims, "token_policies": []string{r.Role}, "token_ttl": "60s",
	}, nil)
}

func (a *engineAdmin) unseal(t *testing.T) {
	t.Helper()
	a.do(t, http.MethodPut, "sys/unseal", map[string]any{"key": a.unlock}, nil)
	a.waitFor(t, "an unlocked engine", func(status int) bool { return status == http.StatusOK })
}

// waitFor asks for the health with no standby option, so 200 is an engine that
// can write.
func (a *engineAdmin) waitFor(t *testing.T, what string, done func(status int) bool) {
	t.Helper()
	for range 300 {
		resp, err := http.Get(a.address + "/v1/sys/health")
		if err == nil {
			_ = resp.Body.Close()
			if done(resp.StatusCode) {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("the engine %s does not reach this state: %s", a.address, what)
}

// do sends one request of the administrator. A failure shows the status and the
// path, and no body.
func (a *engineAdmin) do(t *testing.T, method, path string, body, into any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, a.address+"/v1/"+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(tokenHeader, a.root)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode >= 300 {
		t.Fatalf("%s %s: status %d, %v", method, path, resp.StatusCode, err)
	}
	if into != nil {
		if err := json.Unmarshal(answer, into); err != nil {
			t.Fatal(err)
		}
	}
}

func (a *engineAdmin) publicKey(t *testing.T, name secretstest.KeyName) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(&a.keys[name].PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func (a *engineAdmin) sign(t *testing.T, name secretstest.KeyName, claims map[string]any) secrets.Token {
	t.Helper()
	return secretstest.NewToken(signRS256(t, a.keys[name], claims), claims)
}

func signRS256(t *testing.T, key *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	body, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding
	text := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc.EncodeToString(body)
	sum := sha256.Sum256([]byte(text))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return text + "." + enc.EncodeToString(sig)
}
