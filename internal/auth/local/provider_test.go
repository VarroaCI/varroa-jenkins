package local

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/signing"
)

// mockStore implements userStore and Directory for tests. Both read the
// same maps, so a test changes the cache view by changing a map.
type mockStore struct {
	users  map[string]*v1alpha1.User
	groups map[string]*v1alpha1.Group
	// notFoundErr models the real client, which returns a k8s NotFound
	// error (rather than nil, nil) for a missing user.
	notFoundErr bool
	// mutateCalls counts MutateUserCRD calls.
	mutateCalls int
}

func newMockStore() *mockStore {
	return &mockStore{
		users:  map[string]*v1alpha1.User{},
		groups: map[string]*v1alpha1.Group{},
	}
}

func (m *mockStore) GetUserCRD(_ context.Context, name, _ string) (*v1alpha1.User, error) {
	u, ok := m.users[name]
	if !ok {
		if m.notFoundErr {
			return nil, apierrors.NewNotFound(schema.GroupResource{Group: "varroa.dev", Resource: "users"}, name)
		}
		return nil, nil
	}
	return u, nil
}

func (m *mockStore) ListGroupCRDs(_ context.Context) ([]*v1alpha1.Group, error) {
	out := make([]*v1alpha1.Group, 0, len(m.groups))
	for _, g := range m.groups {
		out = append(out, g)
	}
	return out, nil
}

// PatchUserStatus stores a credentials write as the API server does: the
// lastChanged time keeps whole seconds. The directory view sees the write at
// once, as a watch cache that is up to date.
func (m *mockStore) PatchUserStatus(_ context.Context, name, _ string, st *v1alpha1.UserStatus) error {
	u, ok := m.users[name]
	if !ok || st.Credentials == nil {
		return nil
	}
	creds := *st.Credentials
	if creds.LastChanged != nil {
		lc := metav1.NewTime(time.Unix(creds.LastChanged.Unix(), 0))
		creds.LastChanged = &lc
	}
	u.Status.Credentials = &creds
	return nil
}

// setLastChanged sets status.credentials.lastChanged of u in whole seconds.
func setLastChanged(u *v1alpha1.User, at time.Time) {
	lc := metav1.NewTime(time.Unix(at.Unix(), 0))
	u.Status.Credentials.LastChanged = &lc
}

func (m *mockStore) MutateUserCRD(_ context.Context, name, _ string, mutate func(*v1alpha1.User) (bool, error)) (bool, error) {
	m.mutateCalls++
	u, ok := m.users[name]
	if !ok {
		return false, apierrors.NewNotFound(schema.GroupResource{Group: "varroa.dev", Resource: "users"}, name)
	}
	live := u.DeepCopy()
	changed, err := mutate(live)
	if err != nil || !changed {
		return false, err
	}
	m.users[name] = live
	return true, nil
}

// User implements Directory.
func (m *mockStore) User(name string) (*v1alpha1.User, error) {
	return m.users[name], nil
}

// GroupsOf implements Directory.
func (m *mockStore) GroupsOf(member string) ([]string, error) {
	var out []string
	for _, g := range m.groups {
		for _, mem := range g.Spec.Members {
			if mem == member {
				out = append(out, g.Name)
				break
			}
		}
	}
	return out, nil
}

func (m *mockStore) addUser(name, password, email, displayName string) {
	hash, _ := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost) // fast for tests
	m.users[name] = &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name)},
		Spec:       v1alpha1.UserSpec{Email: email, DisplayName: displayName},
		Status:     v1alpha1.UserStatus{Credentials: &v1alpha1.UserCredentials{PasswordHash: string(hash)}},
	}
}

func (m *mockStore) addGroup(name string, members []string) {
	m.groups[name] = &v1alpha1.Group{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1alpha1.GroupSpec{DisplayName: name, Members: members},
	}
}

func newTestProvider(t *testing.T) (*Provider, *signing.Signer) {
	t.Helper()
	signer, err := signing.New()
	if err != nil {
		t.Fatalf("signing.New: %v", err)
	}
	store := newMockStore()
	p := &Provider{
		signer:    signer,
		store:     store,
		dir:       store,
		ns:        "default",
		issuerURL: "http://localhost:8080",
		clientID:  "varroa",
		ttl:       time.Hour,
		limiter:   newLoginLimiter(),
	}
	return p, signer
}

func TestProvider_Mode(t *testing.T) {
	p, _ := newTestProvider(t)
	if p.Mode() != "local" {
		t.Errorf("expected mode=local, got %s", p.Mode())
	}
}

func TestProvider_CookieDomain(t *testing.T) {
	p, _ := newTestProvider(t)
	if p.CookieDomain() != "" {
		t.Errorf("expected empty cookie domain, got %s", p.CookieDomain())
	}
	p.cookieDomain = "example.com"
	if p.CookieDomain() != "example.com" {
		t.Errorf("expected cookie domain example.com, got %s", p.CookieDomain())
	}
}

func TestProvider_Login_UnknownUser(t *testing.T) {
	p, _ := newTestProvider(t)
	_, err := p.Login(context.Background(), "nobody", "password")
	if err != ErrInvalidCredentials {
		t.Errorf("expected ErrInvalidCredentials for unknown user, got %v", err)
	}
}

func TestProvider_Login_NotFoundError(t *testing.T) {
	// The real client returns a k8s NotFound error (not nil, nil) for a
	// missing user. Login must map that to ErrInvalidCredentials, not a
	// generic wrapped error, so the handler returns 401 and there is no
	// user enumeration.
	p, _ := newTestProvider(t)
	p.store.(*mockStore).notFoundErr = true
	_, err := p.Login(context.Background(), "ghost", "password")
	if err != ErrInvalidCredentials {
		t.Errorf("expected ErrInvalidCredentials for NotFound user, got %v", err)
	}
}

func TestProvider_Login_WrongPassword(t *testing.T) {
	p, _ := newTestProvider(t)
	// Add a user with a known password.
	p.store.(*mockStore).addUser("alice", "correct", "alice@example.com", "Alice")
	_, err := p.Login(context.Background(), "alice", "wrong")
	if err != ErrInvalidCredentials {
		t.Errorf("expected ErrInvalidCredentials for wrong password, got %v", err)
	}
	// Same error as unknown user (no user enumeration).
	_, err = p.Login(context.Background(), "nobody", "password")
	if err != ErrInvalidCredentials {
		t.Errorf("expected ErrInvalidCredentials for unknown user, got %v", err)
	}
}

func TestProvider_Login_Success(t *testing.T) {
	p, signer := newTestProvider(t)
	p.store.(*mockStore).addUser("alice", "correct", "alice@example.com", "Alice")
	res, err := p.Login(context.Background(), "alice", "correct")
	tok, expiresIn := res.IDToken, res.ExpiresIn
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if tok == "" {
		t.Fatal("expected non-empty token")
	}
	if expiresIn <= 0 {
		t.Errorf("expected positive expires_in, got %d", expiresIn)
	}

	// Verify the token can be validated back.
	claims, err := p.Verify(context.Background(), tok)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if claims.Subject != "alice" {
		t.Errorf("expected sub=alice, got %s", claims.Subject)
	}
	if claims.Email != "alice@example.com" {
		t.Errorf("expected email=alice@example.com, got %s", claims.Email)
	}
	if claims.IssuedAt.IsZero() {
		t.Fatal("expected IssuedAt from the iat claim")
	}
	if d := time.Since(claims.IssuedAt); d < -time.Minute || d > time.Minute {
		t.Errorf("IssuedAt = %v, want within a minute of now", claims.IssuedAt)
	}
	if signer.KID() == "" {
		t.Error("expected non-empty kid in signer")
	}
}

// TestProvider_Verify_CarriesExpiresAt pins that a local session carries the
// exp time of its token, so an open event stream closes at that time. The
// token expires one ttl after its iat.
func TestProvider_Verify_CarriesExpiresAt(t *testing.T) {
	p, _ := newTestProvider(t)
	p.store.(*mockStore).addUser("alice", "correct", "alice@example.com", "Alice")
	res, err := p.Login(context.Background(), "alice", "correct")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	claims, err := p.Verify(context.Background(), res.IDToken)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if want := claims.IssuedAt.Add(p.ttl); !claims.ExpiresAt.Equal(want) {
		t.Errorf("ExpiresAt = %v, want iat + ttl = %v", claims.ExpiresAt, want)
	}
}

func TestProvider_Login_WithGroups(t *testing.T) {
	p, _ := newTestProvider(t)
	p.store.(*mockStore).addUser("alice", "correct", "alice@example.com", "Alice")
	p.store.(*mockStore).addGroup("admins", []string{"alice"})
	p.store.(*mockStore).addGroup("developers", []string{"alice", "bob"})

	res, err := p.Login(context.Background(), "alice", "correct")
	tok := res.IDToken
	if err != nil {
		t.Fatalf("Login: %v", err)
	}

	claims, err := p.Verify(context.Background(), tok)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}

	groups := claims.Groups
	if len(groups) != 2 {
		t.Errorf("expected 2 groups, got %d: %v", len(groups), groups)
	}
	found := map[string]bool{}
	for _, g := range groups {
		found[g] = true
	}
	if !found["admins"] || !found["developers"] {
		t.Errorf("expected groups [admins developers], got %v", groups)
	}
}

func TestProvider_Login_RateLimit(t *testing.T) {
	p, _ := newTestProvider(t)
	for i := 0; i < 5; i++ {
		_, err := p.Login(context.Background(), "alice", "x")
		if err != ErrInvalidCredentials {
			t.Fatalf("call %d: expected ErrInvalidCredentials, got %v", i+1, err)
		}
	}
	_, err := p.Login(context.Background(), "alice", "x")
	if err != ErrRateLimited {
		t.Errorf("6th call: expected ErrRateLimited, got %v", err)
	}
}

func TestProvider_Verify_InvalidToken(t *testing.T) {
	p, _ := newTestProvider(t)
	_, err := p.Verify(context.Background(), "not.a.jwt")
	if err == nil {
		t.Error("expected error for invalid token format")
	}
}

func TestProvider_Verify_TamperedSignature(t *testing.T) {
	p, signer := newTestProvider(t)
	claims := map[string]any{
		"iss": "http://localhost:8080",
		"sub": "alice",
		"aud": "varroa",
		"exp": time.Now().Add(time.Hour).Unix(),
		"iat": time.Now().Unix(),
	}
	tok, err := signer.SignJWT(claims)
	if err != nil {
		t.Fatalf("SignJWT: %v", err)
	}
	parts := strings.Split(tok, ".")
	tamperedTok := parts[0] + "." + parts[1] + "." + fmt.Sprintf("%064x", 0)
	_, err = p.Verify(context.Background(), tamperedTok)
	if err == nil {
		t.Error("expected error for tampered signature")
	}
}

func TestProvider_Verify_WrongIssuer(t *testing.T) {
	p, signer := newTestProvider(t)
	claims := map[string]any{
		"iss": "varroa-operator", // mite token — must be rejected
		"sub": "system:varroa-mite",
		"aud": "varroa",
		"exp": time.Now().Add(time.Hour).Unix(),
		"iat": time.Now().Unix(),
	}
	tok, err := signer.SignJWT(claims)
	if err != nil {
		t.Fatalf("SignJWT: %v", err)
	}
	_, err = p.Verify(context.Background(), tok)
	if err == nil {
		t.Error("expected rejection for wrong issuer (mite token)")
	}
}

func TestProvider_Verify_WrongAudience(t *testing.T) {
	p, signer := newTestProvider(t)
	claims := map[string]any{
		"iss": "http://localhost:8080",
		"sub": "alice",
		"aud": "wrong-client",
		"exp": time.Now().Add(time.Hour).Unix(),
		"iat": time.Now().Unix(),
	}
	tok, err := signer.SignJWT(claims)
	if err != nil {
		t.Fatalf("SignJWT: %v", err)
	}
	_, err = p.Verify(context.Background(), tok)
	if err == nil {
		t.Error("expected rejection for wrong audience")
	}
}

func TestProvider_Verify_ExpiredToken(t *testing.T) {
	p, signer := newTestProvider(t)
	claims := map[string]any{
		"iss": "http://localhost:8080",
		"sub": "alice",
		"aud": "varroa",
		"exp": time.Now().Add(-time.Hour).Unix(),
		"iat": time.Now().Add(-2 * time.Hour).Unix(),
	}
	tok, err := signer.SignJWT(claims)
	if err != nil {
		t.Fatalf("SignJWT: %v", err)
	}
	_, err = p.Verify(context.Background(), tok)
	if err == nil {
		t.Error("expected error for expired token")
	}
}

func TestProvider_Discovery(t *testing.T) {
	p, signer := newTestProvider(t)
	openidConfig, jwks, ok := p.Discovery()
	if !ok {
		t.Fatal("expected discovery ok=true")
	}

	var oidcCfg map[string]any
	if err := json.Unmarshal(openidConfig, &oidcCfg); err != nil {
		t.Fatalf("openid-config JSON parse: %v", err)
	}
	if oidcCfg["issuer"] != "http://localhost:8080" {
		t.Errorf("expected issuer, got %v", oidcCfg["issuer"])
	}
	if oidcCfg["jwks_uri"] != "http://localhost:8080/.well-known/jwks.json" {
		t.Errorf("expected jwks_uri, got %v", oidcCfg["jwks_uri"])
	}

	// JWKS has the signer's single key.
	var jwksObj map[string]any
	if err := json.Unmarshal(jwks, &jwksObj); err != nil {
		t.Fatalf("jwks JSON parse: %v", err)
	}
	keys := jwksObj["keys"].([]any)
	if len(keys) != 1 {
		t.Fatalf("expected 1 key, got %d", len(keys))
	}
	key := keys[0].(map[string]any)
	if key["kid"] != signer.KID() {
		t.Errorf("expected kid=%s, got %v", signer.KID(), key["kid"])
	}
}

func TestLogin_BesideOIDC_PrefixesSubject(t *testing.T) {
	p, _ := newTestProvider(t)
	p.SetBesideOIDC(true)
	st := p.store.(*mockStore)
	st.addUser("rescue", "correct", "", "Rescue")
	st.users["rescue"].Spec.Purpose = v1alpha1.UserPurposeBreakGlass
	st.addGroup("platform-admins", []string{"rescue"})

	res, err := p.Login(context.Background(), "rescue", "correct")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if res.Purpose != v1alpha1.UserPurposeBreakGlass {
		t.Errorf("Purpose = %q, want break-glass", res.Purpose)
	}
	claims, err := p.Verify(context.Background(), res.IDToken)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if claims.Subject != "local:rescue" || claims.PreferredUsername != "local:rescue" {
		t.Errorf("sub/preferred_username = %q/%q, want local:rescue", claims.Subject, claims.PreferredUsername)
	}
	if len(claims.Groups) != 1 || claims.Groups[0] != "platform-admins" {
		t.Errorf("groups = %v, want [platform-admins]", claims.Groups)
	}
}

func TestLogin_BesideOIDC_RefusesMissingPurpose(t *testing.T) {
	p, _ := newTestProvider(t)
	p.SetBesideOIDC(true)
	p.store.(*mockStore).addUser("alice", "correct", "", "")
	res, err := p.Login(context.Background(), "alice", "correct")
	if err != ErrInvalidCredentials {
		t.Fatalf("err = %v, want ErrInvalidCredentials", err)
	}
	if res.Purpose != "" {
		t.Errorf("Purpose = %q, want empty", res.Purpose)
	}
}

func TestLogin_BesideOIDC_RefusesIDPManagedUser(t *testing.T) {
	p, _ := newTestProvider(t)
	p.SetBesideOIDC(true)
	st := p.store.(*mockStore)
	st.addUser("bob", "correct", "", "")
	st.users["bob"].Spec.Purpose = v1alpha1.UserPurposeService
	st.users["bob"].Labels = map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByIDP}
	if _, err := p.Login(context.Background(), "bob", "correct"); err != ErrInvalidCredentials {
		t.Fatalf("err = %v, want ErrInvalidCredentials", err)
	}
	if _, err := p.Login(context.Background(), "oidc-0123", "correct"); err != ErrInvalidCredentials {
		t.Fatalf("oidc- name: err = %v, want ErrInvalidCredentials", err)
	}
}

func TestLogin_BesideOIDC_WrongPasswordReportsPurpose(t *testing.T) {
	p, _ := newTestProvider(t)
	p.SetBesideOIDC(true)
	st := p.store.(*mockStore)
	st.addUser("ci", "ci-secret", "", "")
	st.users["ci"].Spec.Purpose = v1alpha1.UserPurposeService
	res, err := p.Login(context.Background(), "ci", "wrong")
	if err != ErrInvalidCredentials {
		t.Fatalf("err = %v, want ErrInvalidCredentials", err)
	}
	if res.Purpose != v1alpha1.UserPurposeService {
		t.Errorf("Purpose = %q, want service", res.Purpose)
	}
	res, _ = p.Login(context.Background(), "nobody", "wrong")
	if res.Purpose != "" {
		t.Errorf("unknown user Purpose = %q, want empty", res.Purpose)
	}
}

func TestLogin_LocalOnly_Unchanged(t *testing.T) {
	p, _ := newTestProvider(t)
	p.store.(*mockStore).addUser("alice", "correct", "", "")
	res, err := p.Login(context.Background(), "alice", "correct")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if res.Purpose != "" {
		t.Errorf("Purpose = %q, want empty", res.Purpose)
	}
	claims, err := p.Verify(context.Background(), res.IDToken)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if claims.Subject != "alice" {
		t.Errorf("sub = %q, want alice", claims.Subject)
	}
}

// crdUserStore is a userStore over the in-memory crdstore.Fake. It runs the
// real crdstore compare-and-swap, so a stale read conflicts as it does live.
type crdUserStore struct {
	f *crdstore.Fake
}

func (s crdUserStore) GetUserCRD(ctx context.Context, name, ns string) (*v1alpha1.User, error) {
	return crdstore.Get[v1alpha1.User](ctx, s.f, name, ns)
}

func (s crdUserStore) ListGroupCRDs(ctx context.Context) ([]*v1alpha1.Group, error) {
	return crdstore.List[v1alpha1.Group](ctx, s.f, "", "")
}

func (s crdUserStore) PatchUserStatus(ctx context.Context, name, ns string, st *v1alpha1.UserStatus) error {
	return crdstore.PatchStatus[v1alpha1.User](ctx, s.f, name, ns, st)
}

func (s crdUserStore) MutateUserCRD(ctx context.Context, name, ns string, mutate func(*v1alpha1.User) (bool, error)) (bool, error) {
	return crdstore.Mutate[v1alpha1.User](ctx, s.f, name, ns, mutate)
}

// TestLogin_LabelHealKeepsConcurrentWrite pins that the managed-by:local
// heal writes from a fresh read. A write made after Login's own read must
// survive the heal.
func TestLogin_LabelHealKeepsConcurrentWrite(t *testing.T) {
	ctx := context.Background()
	p, _ := newTestProvider(t)
	f := crdstore.NewFake()
	p.store = crdUserStore{f: f}
	hash, _ := bcrypt.GenerateFromPassword([]byte("correct"), bcrypt.MinCost)
	crdstore.MustSeed(f, &v1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "default", ResourceVersion: "1", UID: "uid-alice"},
		Spec:       v1alpha1.UserSpec{Email: "alice@example.com"},
		Status:     v1alpha1.UserStatus{Credentials: &v1alpha1.UserCredentials{PasswordHash: string(hash)}},
	})
	gvr, _ := crdstore.GVRFor[v1alpha1.User]()
	fired := false
	f.SetAfterGet(gvr, func(ns, name string) {
		if fired {
			return
		}
		fired = true
		if _, err := f.PatchObjectMetaAt(ctx, gvr, ns, name, "1", map[string]any{
			"annotations": map[string]any{v1alpha1.AnnotationOIDCFormerIdentifiers: `["bob"]`},
		}); err != nil {
			t.Errorf("concurrent patch: %v", err)
		}
	})

	if _, err := p.Login(ctx, "alice", "correct"); err != nil {
		t.Fatalf("Login: %v", err)
	}
	got, err := crdstore.Get[v1alpha1.User](ctx, f, "alice", "default")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Labels[v1alpha1.LabelManagedBy] != v1alpha1.ManagedByLocal {
		t.Errorf("managed-by = %q, want local", got.Labels[v1alpha1.LabelManagedBy])
	}
	if got.Annotations[v1alpha1.AnnotationOIDCFormerIdentifiers] != `["bob"]` {
		t.Errorf("former identifiers annotation = %q, want the concurrent value", got.Annotations[v1alpha1.AnnotationOIDCFormerIdentifiers])
	}
}

// TestLogin_LabeledUserSkipsMutate pins that a User that already carries
// managed-by:local causes no write on login.
func TestLogin_LabeledUserSkipsMutate(t *testing.T) {
	p, _ := newTestProvider(t)
	m := p.store.(*mockStore)
	m.addUser("alice", "correct", "", "")
	m.users["alice"].Labels = map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByLocal}
	if _, err := p.Login(context.Background(), "alice", "correct"); err != nil {
		t.Fatalf("Login: %v", err)
	}
	if m.mutateCalls != 0 {
		t.Errorf("MutateUserCRD calls = %d, want 0", m.mutateCalls)
	}
}

// sessionToken signs a local session token with the given claims over the
// provider's issuer, audience, and a one-hour expiry.
func sessionToken(t *testing.T, p *Provider, extra map[string]any) string {
	t.Helper()
	claims := map[string]any{
		"iss": p.issuerURL,
		"aud": p.clientID,
		"exp": time.Now().Add(time.Hour).Unix(),
		"iat": time.Now().Unix(),
	}
	for k, v := range extra {
		claims[k] = v
	}
	tok, err := p.signer.SignJWT(claims)
	if err != nil {
		t.Fatalf("SignJWT: %v", err)
	}
	return tok
}

func TestLogin_TokenCarriesUserUID(t *testing.T) {
	p, _ := newTestProvider(t)
	p.store.(*mockStore).addUser("alice", "correct", "", "")
	res, err := p.Login(context.Background(), "alice", "correct")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.Split(res.IDToken, ".")[1])
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		t.Fatal(err)
	}
	if raw["varroa_uid"] != "uid-alice" {
		t.Errorf("varroa_uid = %v, want uid-alice", raw["varroa_uid"])
	}
	claims, err := p.Verify(context.Background(), res.IDToken)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if claims.UserUID != "uid-alice" {
		t.Errorf("UserUID = %q, want uid-alice", claims.UserUID)
	}
}

func TestLogin_RefusesUserWithoutUID(t *testing.T) {
	p, _ := newTestProvider(t)
	st := p.store.(*mockStore)
	st.addUser("alice", "correct", "", "")
	st.users["alice"].UID = ""
	res, err := p.Login(context.Background(), "alice", "correct")
	if err == nil || res.IDToken != "" {
		t.Fatalf("Login = %+v, %v; want an error and no token", res, err)
	}
}

func TestVerify_DeletedUserRefused(t *testing.T) {
	p, _ := newTestProvider(t)
	st := p.store.(*mockStore)
	st.addUser("alice", "correct", "", "")
	st.addGroup("varroa-admins", []string{"alice"})
	res, err := p.Login(context.Background(), "alice", "correct")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	delete(st.users, "alice")
	if _, err := p.Verify(context.Background(), res.IDToken); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("Verify after delete: err = %v, want ErrSessionRevoked", err)
	}
}

func TestVerify_RecreatedUserRefused(t *testing.T) {
	p, _ := newTestProvider(t)
	st := p.store.(*mockStore)
	st.addUser("alice", "correct", "", "")
	res, err := p.Login(context.Background(), "alice", "correct")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	st.addUser("alice", "other", "", "")
	st.users["alice"].UID = "uid-alice-2"
	if _, err := p.Verify(context.Background(), res.IDToken); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("Verify after re-create: err = %v, want ErrSessionRevoked", err)
	}
}

func TestVerify_TokenWithoutUIDRefused(t *testing.T) {
	p, _ := newTestProvider(t)
	p.store.(*mockStore).addUser("alice", "correct", "", "")
	tok := sessionToken(t, p, map[string]any{"sub": "alice", "groups": []string{"varroa-admins"}})
	if _, err := p.Verify(context.Background(), tok); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("Verify without varroa_uid: err = %v, want ErrSessionRevoked", err)
	}
}

func TestVerify_ReadsPresentGroups(t *testing.T) {
	p, _ := newTestProvider(t)
	st := p.store.(*mockStore)
	st.addUser("alice", "correct", "", "")
	st.addGroup("varroa-admins", []string{"alice"})
	st.addGroup("viewers", []string{"bob"})
	res, err := p.Login(context.Background(), "alice", "correct")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	st.groups["varroa-admins"].Spec.Members = nil
	st.groups["viewers"].Spec.Members = []string{"bob", "alice"}
	claims, err := p.Verify(context.Background(), res.IDToken)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if len(claims.Groups) != 1 || claims.Groups[0] != "viewers" {
		t.Errorf("groups = %v, want [viewers]", claims.Groups)
	}
}

func TestVerify_BesideOIDC_RefusesAccountThatNoLongerSignsIn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(u *v1alpha1.User)
	}{
		{"purpose removed", func(u *v1alpha1.User) { u.Spec.Purpose = "" }},
		{"idp managed", func(u *v1alpha1.User) {
			u.Labels = map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByIDP}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := newTestProvider(t)
			p.SetBesideOIDC(true)
			st := p.store.(*mockStore)
			st.addUser("rescue", "correct", "", "")
			st.users["rescue"].Spec.Purpose = v1alpha1.UserPurposeBreakGlass
			res, err := p.Login(context.Background(), "rescue", "correct")
			if err != nil {
				t.Fatalf("Login: %v", err)
			}
			if _, err := p.Verify(context.Background(), res.IDToken); err != nil {
				t.Fatalf("Verify before change: %v", err)
			}
			tc.change(st.users["rescue"])
			if _, err := p.Verify(context.Background(), res.IDToken); !errors.Is(err, ErrSessionRevoked) {
				t.Fatalf("Verify after change: err = %v, want ErrSessionRevoked", err)
			}
		})
	}
}

func TestVerify_BesideOIDC_RefusesSubjectWithoutPrefix(t *testing.T) {
	p, _ := newTestProvider(t)
	p.SetBesideOIDC(true)
	st := p.store.(*mockStore)
	st.addUser("rescue", "correct", "", "")
	st.users["rescue"].Spec.Purpose = v1alpha1.UserPurposeBreakGlass
	tok := sessionToken(t, p, map[string]any{"sub": "rescue", "varroa_uid": "uid-rescue"})
	if _, err := p.Verify(context.Background(), tok); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("Verify: err = %v, want ErrSessionRevoked", err)
	}
}

func TestVerify_NoDirectoryFailsClosed(t *testing.T) {
	p, _ := newTestProvider(t)
	p.store.(*mockStore).addUser("alice", "correct", "", "")
	res, err := p.Login(context.Background(), "alice", "correct")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	p.dir = nil
	if _, err := p.Verify(context.Background(), res.IDToken); err == nil {
		t.Fatal("Verify without a directory: want an error")
	}
}

func TestCheckSession_KeepsIdentityAndReplacesGroups(t *testing.T) {
	p, _ := newTestProvider(t)
	st := p.store.(*mockStore)
	st.addUser("alice", "correct", "", "")
	st.addGroup("viewers", []string{"alice"})
	in := &auth.Claims{Subject: "alice", Email: "a@example.com", Groups: []string{"varroa-admins"}, UserUID: "uid-alice"}
	out, err := p.CheckSession(in)
	if err != nil {
		t.Fatalf("CheckSession: %v", err)
	}
	if out == in {
		t.Fatal("CheckSession changed the input claims in place")
	}
	if out.Subject != "alice" || out.Email != "a@example.com" || out.UserUID != "uid-alice" {
		t.Errorf("identity = %+v, want the input identity", out)
	}
	if len(out.Groups) != 1 || out.Groups[0] != "viewers" {
		t.Errorf("groups = %v, want [viewers]", out.Groups)
	}
	if len(in.Groups) != 1 || in.Groups[0] != "varroa-admins" {
		t.Errorf("input groups = %v, want them unchanged", in.Groups)
	}
}

// claimsOf decodes the payload of a signed token.
func claimsOf(t *testing.T, tok string) map[string]any {
	t.Helper()
	payload, err := base64.RawURLEncoding.DecodeString(strings.Split(tok, ".")[1])
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		t.Fatal(err)
	}
	return raw
}

// replica answers a directory that holds a copy of the present users and
// groups of st. A later write to st does not reach it, as with the watch
// cache of a second BFF replica that has not seen the write yet.
func replica(st *mockStore) *mockStore {
	r := newMockStore()
	for name, u := range st.users {
		r.users[name] = u.DeepCopy()
	}
	for name, g := range st.groups {
		r.groups[name] = g.DeepCopy()
	}
	return r
}

func TestLogin_TokenCarriesPasswordTime(t *testing.T) {
	p, _ := newTestProvider(t)
	st := p.store.(*mockStore)
	st.addUser("alice", "correct", "", "")
	changed := time.Unix(1_765_000_000, 0)
	setLastChanged(st.users["alice"], changed)
	res, err := p.Login(context.Background(), "alice", "correct")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if got := claimsOf(t, res.IDToken)["varroa_pwd_at"]; got != float64(changed.Unix()) {
		t.Errorf("varroa_pwd_at = %v, want %d", got, changed.Unix())
	}
	claims, err := p.Verify(context.Background(), res.IDToken)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !claims.PasswordAt.Equal(changed) {
		t.Errorf("PasswordAt = %v, want %v", claims.PasswordAt, changed)
	}
}

// TestCheckSession_PasswordTimeBoundary pins the comparison: the session
// fails only when the stored lastChanged second is later than its own.
func TestCheckSession_PasswordTimeBoundary(t *testing.T) {
	stored := time.Unix(1_765_000_000, 0)
	for _, tc := range []struct {
		name    string
		stored  *time.Time
		session time.Time
		refused bool
	}{
		{"account without a time", nil, time.Time{}, false},
		{"session of the present password", &stored, stored, false},
		{"session later in the same second", &stored, stored.Add(900 * time.Millisecond), false},
		{"session of the password one second earlier", &stored, stored.Add(-time.Second), true},
		{"session without a time", &stored, time.Time{}, true},
		{"session of a password stamped at zero", &stored, time.Unix(0, 0), true},
		{"new session on a cache that holds the earlier time", &stored, stored.Add(time.Second), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := newTestProvider(t)
			st := p.store.(*mockStore)
			st.addUser("alice", "correct", "", "")
			if tc.stored != nil {
				setLastChanged(st.users["alice"], *tc.stored)
			}
			_, err := p.CheckSession(&auth.Claims{Subject: "alice", UserUID: "uid-alice", PasswordAt: tc.session})
			if tc.refused != errors.Is(err, ErrSessionRevoked) {
				t.Fatalf("CheckSession: err = %v, want refused = %v", err, tc.refused)
			}
			if !tc.refused && err != nil {
				t.Fatalf("CheckSession: %v", err)
			}
		})
	}
}

// TestChangePassword_EndsOtherSessions pins the self-service change: every
// session of the replaced password fails, the renewed session of the caller
// passes, and a new sign-in passes.
func TestChangePassword_EndsOtherSessions(t *testing.T) {
	ctx := context.Background()
	p, _ := newTestProvider(t)
	st := p.store.(*mockStore)
	st.addUser("alice", "old-pass-1", "", "")
	setLastChanged(st.users["alice"], time.Now().Add(-time.Hour))

	caller, err := p.Login(ctx, "alice", "old-pass-1")
	if err != nil {
		t.Fatalf("Login caller: %v", err)
	}
	other, err := p.Login(ctx, "alice", "old-pass-1")
	if err != nil {
		t.Fatalf("Login other: %v", err)
	}
	callerClaims, err := p.Verify(ctx, caller.IDToken)
	if err != nil {
		t.Fatalf("Verify caller: %v", err)
	}

	changed, err := p.ChangePassword(ctx, "alice", "old-pass-1", "new-pass-1")
	if err != nil {
		t.Fatalf("ChangePassword: %v", err)
	}
	if changed.Unix() <= callerClaims.PasswordAt.Unix() {
		t.Fatalf("changed = %v, want later than the replaced time %v", changed, callerClaims.PasswordAt)
	}

	for name, tok := range map[string]string{"caller": caller.IDToken, "other": other.IDToken} {
		if _, err := p.Verify(ctx, tok); !errors.Is(err, ErrSessionRevoked) {
			t.Errorf("Verify old %s session: err = %v, want ErrSessionRevoked", name, err)
		}
	}

	renewed, _, err := p.RenewSession(callerClaims, changed)
	if err != nil {
		t.Fatalf("RenewSession: %v", err)
	}
	if _, err := p.Verify(ctx, renewed); err != nil {
		t.Errorf("Verify renewed session: %v", err)
	}
	fresh, err := p.Login(ctx, "alice", "new-pass-1")
	if err != nil {
		t.Fatalf("Login with the new password: %v", err)
	}
	if _, err := p.Verify(ctx, fresh.IDToken); err != nil {
		t.Errorf("Verify new sign-in: %v", err)
	}
}

// TestChangePassword_SameSecondAsEarlierChange pins that a session of a
// password set earlier in the same second fails after the next change.
func TestChangePassword_SameSecondAsEarlierChange(t *testing.T) {
	ctx := context.Background()
	p, _ := newTestProvider(t)
	st := p.store.(*mockStore)
	st.addUser("alice", "first-pass", "", "")
	setLastChanged(st.users["alice"], time.Now())
	old, err := p.Login(ctx, "alice", "first-pass")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if _, err := p.ChangePassword(ctx, "alice", "first-pass", "second-pass"); err != nil {
		t.Fatalf("ChangePassword: %v", err)
	}
	if _, err := p.Verify(ctx, old.IDToken); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("Verify old session: err = %v, want ErrSessionRevoked", err)
	}
}

// TestSetPassword_WriterClockBehind pins that an admin set ends the sessions
// of a password whose time came from a clock 30 seconds ahead.
func TestSetPassword_WriterClockBehind(t *testing.T) {
	ctx := context.Background()
	p, _ := newTestProvider(t)
	st := p.store.(*mockStore)
	st.addUser("alice", "old-pass-1", "", "")
	ahead := time.Now().Add(30 * time.Second)
	setLastChanged(st.users["alice"], ahead)
	old, err := p.Login(ctx, "alice", "old-pass-1")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	changed, err := p.SetPassword(ctx, "alice", "new-pass-1")
	if err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	if changed.Unix() != ahead.Unix()+1 {
		t.Errorf("changed = %d, want %d", changed.Unix(), ahead.Unix()+1)
	}
	if _, err := p.Verify(ctx, old.IDToken); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("Verify old session: err = %v, want ErrSessionRevoked", err)
	}
	fresh, err := p.Login(ctx, "alice", "new-pass-1")
	if err != nil {
		t.Fatalf("Login with the new password: %v", err)
	}
	if _, err := p.Verify(ctx, fresh.IDToken); err != nil {
		t.Errorf("Verify new sign-in: %v", err)
	}
}

// TestRenewSession_PassesOnReplicaWithStaleCache pins the renewed session
// on a second replica whose watch cache holds the replaced password. The
// renewed session passes there at once. The old session also passes there
// until the watch delivers the write, then fails.
func TestRenewSession_PassesOnReplicaWithStaleCache(t *testing.T) {
	ctx := context.Background()
	p, _ := newTestProvider(t)
	st := p.store.(*mockStore)
	st.addUser("alice", "old-pass-1", "", "")
	setLastChanged(st.users["alice"], time.Now().Add(-time.Hour))
	old, err := p.Login(ctx, "alice", "old-pass-1")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	oldClaims, err := p.Verify(ctx, old.IDToken)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	b := replica(st)
	changed, err := p.ChangePassword(ctx, "alice", "old-pass-1", "new-pass-1")
	if err != nil {
		t.Fatalf("ChangePassword: %v", err)
	}
	renewed, _, err := p.RenewSession(oldClaims, changed)
	if err != nil {
		t.Fatalf("RenewSession: %v", err)
	}

	onB := *p
	onB.dir = b
	if _, err := onB.Verify(ctx, renewed); err != nil {
		t.Errorf("renewed session on the stale replica: %v", err)
	}
	if _, err := onB.Verify(ctx, old.IDToken); err != nil {
		t.Errorf("old session on the stale replica before the watch: %v", err)
	}

	b.users["alice"].Status.Credentials.LastChanged = st.users["alice"].Status.Credentials.LastChanged.DeepCopy()
	if _, err := onB.Verify(ctx, renewed); err != nil {
		t.Errorf("renewed session after the watch: %v", err)
	}
	if _, err := onB.Verify(ctx, old.IDToken); !errors.Is(err, ErrSessionRevoked) {
		t.Errorf("old session after the watch: err = %v, want ErrSessionRevoked", err)
	}
}

// TestRenewSession_KeepsIssueTimeAndExpiry pins that the renewed token does
// not make the session longer.
func TestRenewSession_KeepsIssueTimeAndExpiry(t *testing.T) {
	p, _ := newTestProvider(t)
	issued := time.Unix(time.Now().Add(-10*time.Minute).Unix(), 0)
	c := &auth.Claims{Subject: "alice", Email: "a@example.com", Groups: []string{"viewers"}, UserUID: "uid-alice", IssuedAt: issued}
	tok, expiresIn, err := p.RenewSession(c, time.Unix(1_765_000_000, 0))
	if err != nil {
		t.Fatalf("RenewSession: %v", err)
	}
	raw := claimsOf(t, tok)
	if raw["iat"] != float64(issued.Unix()) || raw["exp"] != float64(issued.Add(p.ttl).Unix()) {
		t.Errorf("iat, exp = %v, %v; want %d, %d", raw["iat"], raw["exp"], issued.Unix(), issued.Add(p.ttl).Unix())
	}
	if raw["varroa_pwd_at"] != float64(1_765_000_000) || raw["varroa_uid"] != "uid-alice" || raw["sub"] != "alice" {
		t.Errorf("claims = %v, want the identity and the new password time", raw)
	}
	if want := int(time.Until(issued.Add(p.ttl)).Seconds()); expiresIn < want-2 || expiresIn > want {
		t.Errorf("expiresIn = %d, want about %d", expiresIn, want)
	}

	expired := *c
	expired.IssuedAt = time.Now().Add(-2 * p.ttl)
	if _, _, err := p.RenewSession(&expired, time.Now()); !errors.Is(err, ErrExpiredToken) {
		t.Errorf("RenewSession of an expired session: err = %v, want ErrExpiredToken", err)
	}
	if _, _, err := p.RenewSession(&auth.Claims{Subject: "alice", IssuedAt: issued}, time.Now()); err == nil {
		t.Error("RenewSession of claims without a UID: want an error")
	}
}

// TestVerify_TokenWithoutPasswordTimeCountsFromIssueTime pins the session
// token that carries no varroa_pwd_at: its iat stands for the password time.
func TestVerify_TokenWithoutPasswordTimeCountsFromIssueTime(t *testing.T) {
	p, _ := newTestProvider(t)
	st := p.store.(*mockStore)
	st.addUser("alice", "correct", "", "")
	iat := time.Now()
	tok := sessionToken(t, p, map[string]any{"sub": "alice", "varroa_uid": "uid-alice", "iat": iat.Unix()})

	setLastChanged(st.users["alice"], iat.Add(-time.Hour))
	if _, err := p.Verify(context.Background(), tok); err != nil {
		t.Fatalf("Verify before a change: %v", err)
	}
	setLastChanged(st.users["alice"], iat.Add(time.Second))
	if _, err := p.Verify(context.Background(), tok); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("Verify after a change: err = %v, want ErrSessionRevoked", err)
	}
}

// TestStreamTicket_OfReplacedPasswordRefused pins that a stream ticket minted
// before a password change opens no stream, and a ticket of the renewed
// session opens one.
func TestStreamTicket_OfReplacedPasswordRefused(t *testing.T) {
	ctx := context.Background()
	p, signer := newTestProvider(t)
	st := p.store.(*mockStore)
	st.addUser("alice", "old-pass-1", "", "")
	setLastChanged(st.users["alice"], time.Now().Add(-time.Hour))
	res, err := p.Login(ctx, "alice", "old-pass-1")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	claims, err := p.Verify(ctx, res.IDToken)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	issuer := auth.NewTicketIssuer(signer, p.issuerURL, 30*time.Second)
	verifier := auth.NewTicketVerifier(signer.PublicKey(), p.issuerURL)
	oldTicket, _, err := issuer.Mint(claims, "activity")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}

	changed, err := p.ChangePassword(ctx, "alice", "old-pass-1", "new-pass-1")
	if err != nil {
		t.Fatalf("ChangePassword: %v", err)
	}
	renewed, _, err := p.RenewSession(claims, changed)
	if err != nil {
		t.Fatalf("RenewSession: %v", err)
	}
	renewedClaims, err := p.Verify(ctx, renewed)
	if err != nil {
		t.Fatalf("Verify renewed: %v", err)
	}
	newTicket, _, err := issuer.Mint(renewedClaims, "activity")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}

	h := auth.AuthMiddleware(p, nil, verifier, nil, nil, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), slog.New(slog.NewTextHandler(io.Discard, nil)))
	open := func(ticket string) int {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/activity/stream?ticket="+ticket, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if code := open(oldTicket); code != http.StatusUnauthorized {
		t.Errorf("old ticket: status %d, want 401", code)
	}
	if code := open(newTicket); code != http.StatusOK {
		t.Errorf("renewed ticket: status %d, want 200", code)
	}
}
