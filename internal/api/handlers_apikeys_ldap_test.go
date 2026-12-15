package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/apikey"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/auth/identity"
	"github.com/varroaci/varroa-jenkins/internal/auth/ldap"
	"github.com/varroaci/varroa-jenkins/internal/auth/local"
	"github.com/varroaci/varroa-jenkins/internal/signing"
)

const (
	ldapTestIssuer   = "https://bff.test"
	ldapTestClientID = "varroa"
)

// ldapTestServer answers a server in ldap mode, its key store, and a signer
// that mints session tokens of its ldap provider.
func ldapTestServer(t *testing.T) (*Server, *fakeKeyStore, *signing.Signer) {
	t.Helper()
	signer, err := signing.New()
	if err != nil {
		t.Fatalf("signing.New: %v", err)
	}
	store := newFakeKeyStore()
	s := &Server{deps: &Dependencies{
		KeyVerifier:    apikey.NewVerifier(store, "ns"),
		LDAP:           ldap.New(signer, ldap.Config{URL: "ldap://ldap.invalid"}, ldapTestIssuer, ldapTestClientID, time.Hour, ""),
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		IdentityConfig: IdentityConfig{Mode: string(auth.AuthModeLDAP)},
	}}
	return s, store, signer
}

// ldapRequest answers a request with an ldap-shaped session token for sub and
// aud as its bearer value, and with the claims that the auth middleware sets.
func ldapRequest(t *testing.T, signer *signing.Signer, aud, sub, body string, claims *auth.Claims) *http.Request {
	t.Helper()
	r := reqWithClaims(http.MethodPost, "/api/v1/me/apikeys", body, claims)
	r.Header.Set("Authorization", "Bearer "+ldapSessionToken(t, signer, aud, sub))
	return r
}

// ldapSessionToken signs an ldap-shaped session token for sub and aud.
func ldapSessionToken(t *testing.T, signer *signing.Signer, aud, sub string) string {
	t.Helper()
	now := time.Now()
	token, err := signer.SignJWT(map[string]any{
		"iss":                ldapTestIssuer,
		"aud":                aud,
		"sub":                sub,
		"preferred_username": sub,
		"groups":             []string{"directory-admins"},
		"iat":                now.Unix(),
		"exp":                now.Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatalf("SignJWT: %v", err)
	}
	return token
}

// localProviderToken renders a session token of the local provider, which
// shares the signer, issuer, and audience of the ldap provider in these tests.
func localProviderToken(t *testing.T, signer *signing.Signer) string {
	t.Helper()
	lp := local.New(signer, nil, nil, "ns", ldapTestIssuer, ldapTestClientID, time.Hour, "")
	now := time.Now()
	token, _, err := lp.RenewSession(&auth.Claims{
		Subject:           "alex",
		PreferredUsername: "alex",
		Groups:            []string{"varroa-admins"},
		UserUID:           "uid-alex",
		IssuedAt:          now,
	}, now)
	if err != nil {
		t.Fatalf("RenewSession: %v", err)
	}
	return token
}

func tokenOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var resp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return resp["token"]
}

// An ldap session makes an ldap key. The key answers the stored identity with
// no group, also when a User object with the same name holds groups.
func TestCreateKeyLDAPSession(t *testing.T) {
	s, store, signer := ldapTestServer(t)
	store.users["alex"] = &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "alex", UID: "uid-alex"},
		Status:     v1alpha1.UserStatus{ObservedGroups: []string{"varroa-admins"}},
	}
	alex := &auth.Claims{Subject: "alex", PreferredUsername: "alex", Groups: []string{"directory-admins"}}

	w := httptest.NewRecorder()
	s.handleCreateKey(w, ldapRequest(t, signer, ldapTestClientID, "alex", `{"name":"ci"}`, alex))
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", w.Code, w.Body.String())
	}
	token := tokenOf(t, w)
	prefix, _, _ := apikey.Parse(token)
	data := store.secrets["apikey-"+prefix]
	if got := string(data["ownerKind"]); got != "ldap" {
		t.Errorf("ownerKind = %q, want ldap", got)
	}
	if got := string(data["keyName"]); got != "ci" {
		t.Errorf("keyName = %q, want ci", got)
	}
	if _, ok := data["userUID"]; ok {
		t.Error("an ldap key stores userUID")
	}

	got, err := s.deps.KeyVerifier.VerifyFresh(context.Background(), token)
	if err != nil {
		t.Fatalf("VerifyFresh: %v", err)
	}
	if got.Subject != "alex" || len(got.Groups) != 0 {
		t.Errorf("verify = %q %v, want alex with no groups", got.Subject, got.Groups)
	}

	// The session rotates its key into a new ldap key.
	w = httptest.NewRecorder()
	s.handleRotateOwnKey(w, ldapRequest(t, signer, ldapTestClientID, "alex", "", alex), prefix)
	if w.Code != http.StatusOK {
		t.Fatalf("rotate = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	newPrefix, _, _ := apikey.Parse(tokenOf(t, w))
	if got := string(store.secrets["apikey-"+newPrefix]["ownerKind"]); got != "ldap" {
		t.Errorf("rotated ownerKind = %q, want ldap", got)
	}
}

// In ldap mode, a credential that is not an ldap session token of the caller
// makes no ldap key: it needs a User object, so it answers 409.
func TestCreateKeyLDAPModeOtherCredential(t *testing.T) {
	s, store, signer := ldapTestServer(t)
	alex := &auth.Claims{Subject: "alex", PreferredUsername: "alex"}

	cases := map[string]*http.Request{
		"another audience": ldapRequest(t, signer, "other-client", "alex", "", alex),
		"another subject":  ldapRequest(t, signer, ldapTestClientID, "blair", "", alex),
	}

	for name, r := range cases {
		w := httptest.NewRecorder()
		s.handleCreateKey(w, r)
		if w.Code != http.StatusConflict {
			t.Errorf("%s: create = %d, want 409; body=%s", name, w.Code, w.Body.String())
		}
	}
	if len(store.secrets) != 0 {
		t.Errorf("stored %d keys, want none", len(store.secrets))
	}
}

// A local or an OIDC deployment has no ldap provider, so no session there
// makes an ldap key, also with an ldap-shaped bearer token.
func TestCreateKeyNoLDAPMarkerOutsideLDAPMode(t *testing.T) {
	signer, err := signing.New()
	if err != nil {
		t.Fatalf("signing.New: %v", err)
	}
	for _, mode := range []auth.AuthMode{auth.AuthModeLocal, auth.AuthModeOIDC} {
		t.Run(string(mode), func(t *testing.T) {
			claims := &auth.Claims{Subject: "alice", PreferredUsername: "alice"}
			store := newFakeKeyStore()
			owner := store.addUser(identity.UserResourceName(claims, mode))
			s := &Server{deps: &Dependencies{
				KeyVerifier:    apikey.NewVerifier(store, "ns"),
				Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
				IdentityConfig: IdentityConfig{Mode: string(mode)},
			}}
			w := httptest.NewRecorder()
			s.handleCreateKey(w, ldapRequest(t, signer, ldapTestClientID, "alice", "", claims))
			if w.Code != http.StatusCreated {
				t.Fatalf("create = %d, want 201; body=%s", w.Code, w.Body.String())
			}
			prefix, _, _ := apikey.Parse(tokenOf(t, w))
			data := store.secrets["apikey-"+prefix]
			if _, ok := data["ownerKind"]; ok {
				t.Errorf("the key stores ownerKind %q", data["ownerKind"])
			}
			if got := string(data["userUID"]); got != string(owner.UID) {
				t.Errorf("userUID = %q, want %q", got, owner.UID)
			}
		})
	}
}

// keyRequest answers a request that authenticates with an API key, with the
// claims that the auth middleware sets for that key.
func keyRequest(t *testing.T, v *apikey.Verifier, token string) *http.Request {
	t.Helper()
	claims, err := v.VerifyFresh(context.Background(), token)
	if err != nil {
		t.Fatalf("VerifyFresh: %v", err)
	}
	r := reqWithClaims(http.MethodPost, "/api/v1/me/apikeys", "", claims)
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}

// In ldap mode, an ldap key creates and rotates ldap keys with its own stored
// identity, as varroactl does with its stored key.
func TestLDAPKeyCredentialCreatesAndRotates(t *testing.T) {
	s, store, _ := ldapTestServer(t)
	v := s.deps.KeyVerifier
	identity := &auth.Claims{Subject: "alex", PreferredUsername: "alex", Email: "alex@example.com", Groups: []string{"directory-admins"}}
	prefix, _, token, err := v.GenerateLDAPKey(context.Background(), identity, 0, "cli")
	if err != nil {
		t.Fatalf("GenerateLDAPKey: %v", err)
	}

	w := httptest.NewRecorder()
	s.handleRotateOwnKey(w, keyRequest(t, v, token), prefix)
	if w.Code != http.StatusOK {
		t.Fatalf("rotate = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	rotated := tokenOf(t, w)
	rotatedPrefix, _, _ := apikey.Parse(rotated)
	data := store.secrets["apikey-"+rotatedPrefix]
	if got := string(data["ownerKind"]); got != "ldap" {
		t.Errorf("rotated ownerKind = %q, want ldap", got)
	}
	for k, want := range map[string]string{"subject": "alex", "preferredUsername": "alex", "email": "alex@example.com", "keyName": "cli"} {
		if got := string(data[k]); got != want {
			t.Errorf("rotated %s = %q, want %q", k, got, want)
		}
	}
	for _, k := range []string{"userRef", "userUID"} {
		if _, ok := data[k]; ok {
			t.Errorf("rotated key stores %s", k)
		}
	}
	if _, ok := store.secrets["apikey-"+prefix]; ok {
		t.Error("the old key survived the rotate")
	}
	got, err := v.VerifyFresh(context.Background(), rotated)
	if err != nil || len(got.Groups) != 0 {
		t.Fatalf("VerifyFresh of the rotated key = %v, %v; want no groups", got, err)
	}

	w = httptest.NewRecorder()
	s.handleCreateKey(w, keyRequest(t, v, rotated))
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", w.Code, w.Body.String())
	}
	createdPrefix, _, _ := apikey.Parse(tokenOf(t, w))
	if got := string(store.secrets["apikey-"+createdPrefix]["ownerKind"]); got != "ldap" {
		t.Errorf("created ownerKind = %q, want ldap", got)
	}
}

// A revoked ldap key creates and rotates nothing.
func TestLDAPKeyCredentialRevoked(t *testing.T) {
	s, store, _ := ldapTestServer(t)
	v := s.deps.KeyVerifier
	identity := &auth.Claims{Subject: "alex", PreferredUsername: "alex"}
	prefix, _, token, err := v.GenerateLDAPKey(context.Background(), identity, 0, "")
	if err != nil {
		t.Fatalf("GenerateLDAPKey: %v", err)
	}
	other, _, _, err := v.GenerateLDAPKey(context.Background(), identity, 0, "")
	if err != nil {
		t.Fatalf("GenerateLDAPKey: %v", err)
	}
	r := keyRequest(t, v, token)
	if err := v.Revoke(context.Background(), prefix); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	before := len(store.secrets)

	w := httptest.NewRecorder()
	s.handleCreateKey(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("create = %d, want 401; body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	s.handleRotateOwnKey(w, r, other)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("rotate = %d, want 401; body=%s", w.Code, w.Body.String())
	}
	if len(store.secrets) != before {
		t.Errorf("keys = %d, want %d", len(store.secrets), before)
	}
}

// In a deployment with an ldap provider, a key with an owner object makes no
// ldap key. It needs a User object of the ldap name, so create answers 409.
func TestLDAPModeOwnedKeyCredential(t *testing.T) {
	s, store, _ := ldapTestServer(t)
	v := s.deps.KeyVerifier
	store.addUser("alice")
	_, _, token, err := v.Generate(context.Background(), &auth.Claims{Subject: "alice", PreferredUsername: "alice"}, 0, "alice", "")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	before := len(store.secrets)
	w := httptest.NewRecorder()
	s.handleCreateKey(w, keyRequest(t, v, token))
	if w.Code != http.StatusConflict {
		t.Fatalf("create = %d, want 409; body=%s", w.Code, w.Body.String())
	}
	if len(store.secrets) != before {
		t.Errorf("keys = %d, want %d", len(store.secrets), before)
	}
}

// Outside ldap mode, an ldap key makes no key, also when a User object of its
// name exists. An ldap key never makes a key of another kind.
func TestLDAPKeyCredentialOutsideLDAPMode(t *testing.T) {
	store := newFakeKeyStore()
	store.addUser("alex")
	v := apikey.NewVerifier(store, "ns")
	s := &Server{deps: &Dependencies{
		KeyVerifier:    v,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		IdentityConfig: IdentityConfig{Mode: string(auth.AuthModeLocal)},
	}}
	prefix, _, token, err := v.GenerateLDAPKey(context.Background(), &auth.Claims{Subject: "alex", PreferredUsername: "alex"}, 0, "")
	if err != nil {
		t.Fatalf("GenerateLDAPKey: %v", err)
	}
	before := len(store.secrets)
	w := httptest.NewRecorder()
	s.handleCreateKey(w, keyRequest(t, v, token))
	if w.Code != http.StatusConflict {
		t.Errorf("create = %d, want 409; body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	s.handleRotateOwnKey(w, keyRequest(t, v, token), prefix)
	if w.Code != http.StatusConflict {
		t.Errorf("rotate = %d, want 409; body=%s", w.Code, w.Body.String())
	}
	if len(store.secrets) != before {
		t.Errorf("keys = %d, want %d", len(store.secrets), before)
	}
}

// A local session token never makes an ldap key, so create answers 409 and
// stores nothing.
func TestCreateKeyLDAPModeLocalSessionToken(t *testing.T) {
	s, store, signer := ldapTestServer(t)
	alex := &auth.Claims{Subject: "alex", PreferredUsername: "alex", UserUID: "uid-alex"}

	r := reqWithClaims(http.MethodPost, "/api/v1/me/apikeys", `{"name":"ci"}`, alex)
	r.Header.Set("Authorization", "Bearer "+localProviderToken(t, signer))
	w := httptest.NewRecorder()
	s.handleCreateKey(w, r)
	if w.Code != http.StatusConflict {
		t.Fatalf("create = %d, want 409; body=%s", w.Code, w.Body.String())
	}
	if len(store.secrets) != 0 {
		t.Errorf("stored %d keys, want none", len(store.secrets))
	}
}

// TestLDAPModeRefusesLocalSessionToken sends each credential through the auth
// middleware of the production router in ldap mode.
func TestLDAPModeRefusesLocalSessionToken(t *testing.T) {
	s, store, signer := ldapTestServer(t)
	srv := httptest.NewServer(auth.AuthMiddleware(s.deps.LDAP, s.deps.KeyVerifier, nil, nil, nil, NewRouter(s.deps), s.deps.Logger))
	t.Cleanup(srv.Close)

	send := func(method, path, token, body string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, bytes.NewBufferString(body))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, out
	}

	_, _, key, err := s.deps.KeyVerifier.GenerateLDAPKey(context.Background(), &auth.Claims{Subject: "alex", PreferredUsername: "alex"}, 0, "")
	if err != nil {
		t.Fatalf("GenerateLDAPKey: %v", err)
	}
	localToken := localProviderToken(t, signer)
	ldapSession := ldapSessionToken(t, signer, ldapTestClientID, "alex")

	if code, body := send(http.MethodGet, "/api/v1/me", localToken, ""); code != http.StatusUnauthorized {
		t.Errorf("local token GET /me = %d, want 401; body=%s", code, body)
	}
	before := len(store.secrets)
	if code, body := send(http.MethodPost, "/api/v1/me/apikeys", localToken, `{"name":"ci"}`); code != http.StatusUnauthorized {
		t.Errorf("local token create key = %d, want 401; body=%s", code, body)
	}
	if len(store.secrets) != before {
		t.Errorf("keys = %d, want %d", len(store.secrets), before)
	}

	if code, body := send(http.MethodGet, "/api/v1/me", ldapSession, ""); code != http.StatusOK {
		t.Errorf("ldap token GET /me = %d, want 200; body=%s", code, body)
	}
	if code, body := send(http.MethodPost, "/api/v1/me/apikeys", ldapSession, `{"name":"ci"}`); code != http.StatusCreated {
		t.Errorf("ldap token create key = %d, want 201; body=%s", code, body)
	} else {
		var resp map[string]string
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		prefix, _, _ := apikey.Parse(resp["token"])
		if got := string(store.secrets["apikey-"+prefix]["ownerKind"]); got != "ldap" {
			t.Errorf("ownerKind = %q, want ldap", got)
		}
	}
	if code, body := send(http.MethodPost, "/api/v1/me/apikeys", key, `{"name":"ci2"}`); code != http.StatusCreated {
		t.Errorf("ldap key create = %d, want 201; body=%s", code, body)
	}
}
