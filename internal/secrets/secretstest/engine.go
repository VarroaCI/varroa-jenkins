package secretstest

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"
)

// EngineAdmin is the administrator of a new engine in a container. It makes the
// unlock key and the root token, and no test prints them.
type EngineAdmin struct {
	address string
	root    string
	unlock  string
}

// NewEngineAdmin sets up an engine that nobody initialized before. The engine
// trusts Issuer and the public keys of trusted, and has the mounts MountV1 and
// MountV2.
func NewEngineAdmin(t *testing.T, address string, trusted []string) *EngineAdmin {
	t.Helper()
	a := &EngineAdmin{address: address}
	a.waitFor(t, "the first answer", func(status int) bool { return status == http.StatusNotImplemented })
	var made struct {
		Keys []string `json:"keys_base64"`
		Root string   `json:"root_token"`
	}
	a.Do(t, http.MethodPut, "sys/init", map[string]any{"secret_shares": 1, "secret_threshold": 1}, &made)
	a.root, a.unlock = made.Root, made.Keys[0]
	a.Unseal(t)

	a.Do(t, http.MethodPost, "sys/auth/jwt", map[string]any{"type": "jwt"}, nil)
	a.Do(t, http.MethodPost, "auth/jwt/config", map[string]any{
		"bound_issuer":           Issuer,
		"jwt_validation_pubkeys": trusted,
	}, nil)
	a.Do(t, http.MethodPost, "sys/mounts/"+MountV1, map[string]any{"type": "kv", "options": map[string]any{"version": "1"}}, nil)
	a.Do(t, http.MethodPost, "sys/mounts/"+MountV2, map[string]any{"type": "kv", "options": map[string]any{"version": "2"}}, nil)
	return a
}

// Unseal unlocks the engine.
func (a *EngineAdmin) Unseal(t *testing.T) {
	t.Helper()
	a.Do(t, http.MethodPut, "sys/unseal", map[string]any{"key": a.unlock}, nil)
	a.waitFor(t, "an unlocked engine", func(status int) bool { return status == http.StatusOK })
}

// waitFor asks for the health with no standby option, so 200 is an engine that
// can write.
func (a *EngineAdmin) waitFor(t *testing.T, what string, done func(status int) bool) {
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

// Do sends one request of the administrator. A failure shows the status and the
// path, and no body.
func (a *EngineAdmin) Do(t *testing.T, method, path string, body, into any) {
	t.Helper()
	status, answer := a.call(t, a.root, method, path, body)
	if status >= 300 {
		t.Fatalf("%s %s: status %d", method, path, status)
	}
	if into != nil {
		if err := json.Unmarshal(answer, into); err != nil {
			t.Fatal(err)
		}
	}
}

// Login shows an identity to the engine for a role. It answers the token of the
// engine and its lifetime in seconds, or the text of the refusal.
func (a *EngineAdmin) Login(t *testing.T, role, identity string) (token string, seconds int, refusal string) {
	t.Helper()
	status, answer := a.call(t, "", http.MethodPost, "auth/jwt/login", map[string]any{"role": role, "jwt": identity})
	var out struct {
		Errors []string `json:"errors"`
		Auth   struct {
			Token   string `json:"client_token"`
			Seconds int    `json:"lease_duration"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(answer, &out); err != nil {
		t.Fatalf("login with the role %s: status %d, and the answer is not JSON", role, status)
	}
	if status != http.StatusOK {
		if len(out.Errors) == 0 {
			t.Fatalf("login with the role %s: status %d with no text", role, status)
		}
		return "", 0, out.Errors[0]
	}
	return out.Auth.Token, out.Auth.Seconds, ""
}

// Reads reports whether a token of the engine reads an API path.
func (a *EngineAdmin) Reads(t *testing.T, token, path string) bool {
	t.Helper()
	status, _ := a.call(t, token, http.MethodGet, path, nil)
	return status == http.StatusOK
}

func (a *EngineAdmin) call(t *testing.T, token, method, path string, body any) (int, []byte) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, a.address+"/v1/"+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: status %d, %v", method, path, resp.StatusCode, err)
	}
	return resp.StatusCode, answer
}
