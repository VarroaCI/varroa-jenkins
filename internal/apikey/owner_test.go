package apikey

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

func TestGenerate_StoresOwnerUID(t *testing.T) {
	store := newMockStore()
	store.addUser("alex")
	v := NewVerifier(store, "ns")
	claims := &auth.Claims{Subject: "alex", PreferredUsername: "alex"}
	prefix, _, _, err := v.Generate(context.Background(), claims, 0, "alex", "")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	data := store.secrets["apikey-"+prefix]
	if got := string(data["userRef"]); got != "alex" {
		t.Errorf("userRef = %q, want alex", got)
	}
	if got := string(data["userUID"]); got != "uid-alex" {
		t.Errorf("userUID = %q, want uid-alex", got)
	}
}

func TestGenerate_RefusesMissingOwner(t *testing.T) {
	store := newMockStore()
	v := NewVerifier(store, "ns")
	claims := &auth.Claims{Subject: "alex", PreferredUsername: "alex"}
	for _, ref := range []string{"alex", ""} {
		if _, _, _, err := v.Generate(context.Background(), claims, 0, ref, ""); !errors.Is(err, ErrNoOwner) {
			t.Errorf("Generate(userRef=%q) error = %v, want ErrNoOwner", ref, err)
		}
	}
	if len(store.secrets) != 0 {
		t.Errorf("Generate stored %d keys, want none", len(store.secrets))
	}
}

// A local session of an earlier account with the same name gets no key.
func TestGenerate_RefusesSessionOfEarlierAccount(t *testing.T) {
	store := newMockStore()
	store.addUser("alex")
	v := NewVerifier(store, "ns")
	claims := &auth.Claims{Subject: "alex", PreferredUsername: "alex", UserUID: "uid-earlier"}
	if _, _, _, err := v.Generate(context.Background(), claims, 0, "alex", ""); !errors.Is(err, ErrNoOwner) {
		t.Fatalf("Generate error = %v, want ErrNoOwner", err)
	}
	claims.UserUID = "uid-alex"
	if _, _, _, err := v.Generate(context.Background(), claims, 0, "alex", ""); err != nil {
		t.Fatalf("Generate with the present UID: %v", err)
	}
}

// The issue sequence: a key of a deleted user is refused, and a new account
// with the same name and admin groups does not revive it.
func TestVerify_DeletedOwnerAndReusedNameRefused(t *testing.T) {
	store := newMockStore()
	alex := store.addUser("alex")
	alex.Labels = map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByLocal}
	v := NewVerifier(store, "ns")
	claims := &auth.Claims{Subject: "alex", PreferredUsername: "alex"}
	_, _, token, err := v.Generate(context.Background(), claims, 0, "alex", "")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if _, err := v.VerifyFresh(context.Background(), token); err != nil {
		t.Fatalf("VerifyFresh before the delete: %v", err)
	}

	delete(store.users, "alex")
	if _, err := v.VerifyFresh(context.Background(), token); !errors.Is(err, ErrNoOwner) {
		t.Fatalf("VerifyFresh after the delete error = %v, want ErrNoOwner", err)
	}

	store.users["alex"] = &v1alpha1.User{ObjectMeta: metav1.ObjectMeta{
		Name:              "alex",
		UID:               "uid-alex-2",
		CreationTimestamp: metav1.Now(),
		Labels:            map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByLocal},
	}}
	store.groups = []*v1alpha1.Group{
		{ObjectMeta: metav1.ObjectMeta{Name: "varroa-admins"}, Spec: v1alpha1.GroupSpec{Members: []string{"alex"}}},
	}
	if _, err := v.VerifyFresh(context.Background(), token); !errors.Is(err, ErrNoOwner) {
		t.Fatalf("VerifyFresh after the name reuse error = %v, want ErrNoOwner", err)
	}
	if _, err := v.Verify(context.Background(), token); !errors.Is(err, ErrNoOwner) {
		t.Fatalf("Verify after the name reuse error = %v, want ErrNoOwner", err)
	}
}

// legacyKey stores a key in the shape of an earlier version: no userUID.
func legacyKey(t *testing.T, store *mockStore, created time.Time) string {
	t.Helper()
	prefix, secret, token, err := Generate()
	if err != nil {
		t.Fatalf("Generate token: %v", err)
	}
	store.secrets["apikey-"+prefix] = map[string][]byte{
		"hash":              []byte(Hash(secret)),
		"subject":           []byte("alex"),
		"preferredUsername": []byte("alex"),
		"userRef":           []byte("alex"),
		"created":           []byte(created.Format(time.RFC3339)),
	}
	store.labels["apikey-"+prefix] = map[string]string{"varroa.dev/apikey": "true", "varroa.dev/apikey-user": "alex"}
	return token
}

func TestVerify_LegacyKeyOfOlderOwnerAccepted(t *testing.T) {
	store := newMockStore()
	alex := store.addUser("alex")
	alex.Status.ObservedGroups = []string{"eng"}
	v := NewVerifier(store, "ns")
	token := legacyKey(t, store, time.Now())
	got, err := v.VerifyFresh(context.Background(), token)
	if err != nil {
		t.Fatalf("VerifyFresh: %v", err)
	}
	if len(got.Groups) != 1 || got.Groups[0] != "eng" {
		t.Errorf("groups = %v, want [eng]", got.Groups)
	}
}

// A key without a UID that is older than the User object of its name belongs
// to an earlier account. It stays refused for each later account too.
func TestVerify_LegacyKeyOfNewerOwnerRefused(t *testing.T) {
	store := newMockStore()
	store.addUser("alex")
	v := NewVerifier(store, "ns")
	token := legacyKey(t, store, time.Now().Add(-2*time.Hour))
	if _, err := v.VerifyFresh(context.Background(), token); !errors.Is(err, ErrNoOwner) {
		t.Fatalf("VerifyFresh error = %v, want ErrNoOwner", err)
	}
}

func TestVerify_LegacyKeyWithoutCreationTimeRefused(t *testing.T) {
	store := newMockStore()
	store.addUser("alex")
	v := NewVerifier(store, "ns")
	token := legacyKey(t, store, time.Now())
	prefix, _, _ := Parse(token)
	delete(store.secrets["apikey-"+prefix], "created")
	if _, err := v.VerifyFresh(context.Background(), token); !errors.Is(err, ErrNoOwner) {
		t.Fatalf("VerifyFresh error = %v, want ErrNoOwner", err)
	}
}

func TestRevokeUserKeys(t *testing.T) {
	store := newMockStore()
	alex := store.addUser("alex")
	store.addUser("blair")
	v := NewVerifier(store, "ns")
	alexClaims := &auth.Claims{Subject: "alex", PreferredUsername: "alex"}
	_, _, alexToken, err := v.Generate(context.Background(), alexClaims, 0, "alex", "")
	if err != nil {
		t.Fatalf("Generate alex: %v", err)
	}
	if _, err := v.Verify(context.Background(), alexToken); err != nil {
		t.Fatalf("Verify alex: %v", err)
	}
	legacyToken := legacyKey(t, store, time.Now())
	blairPrefix, _, _, err := v.Generate(context.Background(), &auth.Claims{Subject: "blair", PreferredUsername: "blair"}, 0, "blair", "")
	if err != nil {
		t.Fatalf("Generate blair: %v", err)
	}

	n, err := v.RevokeUserKeys(context.Background(), alex)
	if err != nil {
		t.Fatalf("RevokeUserKeys: %v", err)
	}
	if n != 2 {
		t.Errorf("revoked %d keys, want 2", n)
	}
	for _, token := range []string{alexToken, legacyToken} {
		prefix, _, _ := Parse(token)
		if _, ok := store.secrets["apikey-"+prefix]; ok {
			t.Errorf("key %s of alex survived", prefix)
		}
	}
	// The cached claims of the bound key are gone too.
	if _, err := v.Verify(context.Background(), alexToken); err == nil {
		t.Error("Verify of a revoked key served the cache")
	}
	if _, ok := store.secrets["apikey-"+blairPrefix]; !ok {
		t.Error("the key of blair was revoked")
	}
}

// A key bound to an earlier object with the same name is not a key of the
// present object.
func TestRevokeUserKeys_MatchesUIDNotName(t *testing.T) {
	store := newMockStore()
	store.addUser("alex")
	v := NewVerifier(store, "ns")
	prefix, _, _, err := v.Generate(context.Background(), &auth.Claims{Subject: "alex", PreferredUsername: "alex"}, 0, "alex", "")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	later := &v1alpha1.User{ObjectMeta: metav1.ObjectMeta{Name: "alex", UID: "uid-alex-2"}}
	if n, err := v.RevokeUserKeys(context.Background(), later); err != nil || n != 0 {
		t.Fatalf("RevokeUserKeys(later) = %d, %v; want 0, nil", n, err)
	}
	if _, ok := store.secrets["apikey-"+prefix]; !ok {
		t.Error("the key of the earlier object was revoked")
	}
}

func TestRevokeUserKeys_NilVerifier(t *testing.T) {
	var v *Verifier
	if n, err := v.RevokeUserKeys(context.Background(), &v1alpha1.User{}); n != 0 || err != nil {
		t.Errorf("nil RevokeUserKeys = %d, %v; want 0, nil", n, err)
	}
}

func TestUserDeleteHandler(t *testing.T) {
	store := newMockStore()
	alex := store.addUser("alex")
	v := NewVerifier(store, "ns")
	h := v.UserDeleteHandler(slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, obj := range []any{alex, cache.DeletedFinalStateUnknown{Key: "ns/alex", Obj: alex}} {
		prefix, _, _, err := v.Generate(context.Background(), &auth.Claims{Subject: "alex", PreferredUsername: "alex"}, 0, "alex", "")
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		h.OnDelete(obj)
		if _, ok := store.secrets["apikey-"+prefix]; ok {
			t.Errorf("delete event %T left the key", obj)
		}
	}
	h.OnDelete("not a user")
}

// Two BFF replicas share the key Secrets. Replica A deletes them first. The
// delete event on replica B still evicts the cached key of the owner.
func TestUserDeleteHandler_EvictsCacheAfterAnotherReplicaRevoked(t *testing.T) {
	store := newMockStore()
	alex := store.addUser("alex")
	a := NewVerifier(store, "ns")
	b := NewVerifier(store, "ns")
	_, _, token, err := a.Generate(context.Background(), &auth.Claims{Subject: "alex", PreferredUsername: "alex"}, 0, "alex", "")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if _, err := b.Verify(context.Background(), token); err != nil {
		t.Fatalf("Verify on replica B: %v", err)
	}
	if n, err := a.RevokeUserKeys(context.Background(), alex); err != nil || n != 1 {
		t.Fatalf("RevokeUserKeys on replica A = %d, %v; want 1, nil", n, err)
	}
	delete(store.users, "alex")
	b.UserDeleteHandler(slog.New(slog.NewTextHandler(io.Discard, nil))).OnDelete(alex)
	if _, err := b.Verify(context.Background(), token); err == nil {
		t.Error("replica B served the key of a deleted user from its cache")
	}
}

func TestGenerateLDAPKey_StoresMarker(t *testing.T) {
	store := newMockStore()
	v := NewVerifier(store, "ns")
	claims := &auth.Claims{Subject: "alex", PreferredUsername: "alex", Groups: []string{"directory-admins"}}
	prefix, _, _, err := v.GenerateLDAPKey(context.Background(), claims, 0, "ci")
	if err != nil {
		t.Fatalf("GenerateLDAPKey: %v", err)
	}
	data := store.secrets["apikey-"+prefix]
	if got := string(data["ownerKind"]); got != "ldap" {
		t.Errorf("ownerKind = %q, want ldap", got)
	}
	for _, k := range []string{"userRef", "userUID"} {
		if _, ok := data[k]; ok {
			t.Errorf("an ldap key stores %s", k)
		}
	}
	if got := string(data["keyName"]); got != "ci" {
		t.Errorf("keyName = %q, want ci", got)
	}
}

// An ldap key answers its stored identity with no group. It reads no User
// object, also when objects with its names exist and hold admin groups.
func TestVerify_LDAPKeyHasNoGroups(t *testing.T) {
	store := newMockStore()
	alex := store.addUser("alex")
	alex.Labels = map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByLocal}
	h := sha256.Sum256([]byte("alex"))
	oidc := store.addUser("oidc-" + hex.EncodeToString(h[:])[:32])
	oidc.Status.ObservedGroups = []string{"varroa-admins"}
	store.groups = []*v1alpha1.Group{
		{ObjectMeta: metav1.ObjectMeta{Name: "varroa-admins"}, Spec: v1alpha1.GroupSpec{Members: []string{"alex"}}},
	}
	v := NewVerifier(store, "ns")
	_, _, token, err := v.GenerateLDAPKey(context.Background(), &auth.Claims{Subject: "alex", PreferredUsername: "alex"}, 0, "")
	if err != nil {
		t.Fatalf("GenerateLDAPKey: %v", err)
	}
	for name, verify := range map[string]func(context.Context, string) (*auth.Claims, error){
		"VerifyFresh": v.VerifyFresh,
		"Verify":      v.Verify,
	} {
		got, err := verify(context.Background(), token)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got.Subject != "alex" || got.PreferredUsername != "alex" {
			t.Errorf("%s identity = %q/%q, want alex", name, got.Subject, got.PreferredUsername)
		}
		if got.Groups == nil || len(got.Groups) != 0 {
			t.Errorf("%s groups = %#v, want an empty list", name, got.Groups)
		}
	}
}

func TestVerify_UnknownOwnerKindRefused(t *testing.T) {
	store := newMockStore()
	store.addUser("alex")
	v := NewVerifier(store, "ns")
	prefix, _, token, err := v.Generate(context.Background(), &auth.Claims{Subject: "alex", PreferredUsername: "alex"}, 0, "alex", "")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	store.secrets["apikey-"+prefix]["ownerKind"] = []byte("other")
	if _, err := v.VerifyFresh(context.Background(), token); !errors.Is(err, ErrNoOwner) {
		t.Fatalf("VerifyFresh error = %v, want ErrNoOwner", err)
	}
}

// A User delete never revokes an ldap key: the key has no User object.
func TestRevokeUserKeys_SkipsLDAPKey(t *testing.T) {
	store := newMockStore()
	alex := store.addUser("alex")
	v := NewVerifier(store, "ns")
	prefix, _, _, err := v.GenerateLDAPKey(context.Background(), &auth.Claims{Subject: "alex", PreferredUsername: "alex"}, 0, "")
	if err != nil {
		t.Fatalf("GenerateLDAPKey: %v", err)
	}
	v.UserDeleteHandler(slog.New(slog.NewTextHandler(io.Discard, nil))).OnDelete(alex)
	if _, ok := store.secrets["apikey-"+prefix]; !ok {
		t.Error("a User delete revoked an ldap key")
	}
}

func TestRotateLDAPKey(t *testing.T) {
	store := newMockStore()
	v := NewVerifier(store, "ns")
	claims := &auth.Claims{Subject: "alex", PreferredUsername: "alex"}
	oldPrefix, _, _, err := v.GenerateLDAPKey(context.Background(), claims, 0, "ci")
	if err != nil {
		t.Fatalf("GenerateLDAPKey: %v", err)
	}
	newPrefix, _, newToken, err := v.RotateLDAPKey(context.Background(), claims, oldPrefix, 0, "")
	if err != nil {
		t.Fatalf("RotateLDAPKey: %v", err)
	}
	if _, ok := store.secrets["apikey-"+oldPrefix]; ok {
		t.Error("the old key survived the rotate")
	}
	data := store.secrets["apikey-"+newPrefix]
	if string(data["ownerKind"]) != "ldap" || string(data["keyName"]) != "ci" {
		t.Errorf("new key ownerKind/keyName = %q/%q, want ldap/ci", data["ownerKind"], data["keyName"])
	}
	if _, err := v.VerifyFresh(context.Background(), newToken); err != nil {
		t.Errorf("VerifyFresh of the new key: %v", err)
	}
}

// A key made before userRef existed reads only the names that it stores: the
// preferred username, then the oidc- name of its subject. It accepts the
// first object that is not newer than the key.
func TestVerify_LegacyKeyWithoutUserRef(t *testing.T) {
	h := sha256.Sum256([]byte("sub-1"))
	oidcName := "oidc-" + hex.EncodeToString(h[:])[:32]
	keyCreated := time.Now().Add(-time.Hour).Truncate(time.Second)
	older := metav1.NewTime(keyCreated.Add(-time.Hour))
	newer := metav1.NewTime(keyCreated.Add(time.Hour))
	cases := []struct {
		name       string
		users      map[string]metav1.Time
		wantGroups string
		wantErr    bool
	}{
		{"oidc name older", map[string]metav1.Time{oidcName: older}, oidcName, false},
		{"preferred username older", map[string]metav1.Time{"alex": older, oidcName: older}, "alex", false},
		{"preferred username newer, oidc name older", map[string]metav1.Time{"alex": newer, oidcName: older}, oidcName, false},
		{"both newer", map[string]metav1.Time{"alex": newer, oidcName: newer}, "", true},
		{"only a name the key does not store", map[string]metav1.Time{"alex-other": older}, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newMockStore()
			for name, created := range tc.users {
				store.users[name] = &v1alpha1.User{
					ObjectMeta: metav1.ObjectMeta{Name: name, UID: "uid-" + types.UID(name), CreationTimestamp: created},
					Status:     v1alpha1.UserStatus{ObservedGroups: []string{name}},
				}
			}
			prefix, secret, token, err := Generate()
			if err != nil {
				t.Fatalf("Generate token: %v", err)
			}
			store.secrets["apikey-"+prefix] = map[string][]byte{
				"hash":              []byte(Hash(secret)),
				"subject":           []byte("sub-1"),
				"preferredUsername": []byte("alex"),
				"created":           []byte(keyCreated.Format(time.RFC3339)),
			}
			v := NewVerifier(store, "ns")
			got, err := v.VerifyFresh(context.Background(), token)
			if tc.wantErr {
				if !errors.Is(err, ErrNoOwner) {
					t.Fatalf("VerifyFresh error = %v, want ErrNoOwner", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("VerifyFresh: %v", err)
			}
			if len(got.Groups) != 1 || got.Groups[0] != tc.wantGroups {
				t.Errorf("groups = %v, want [%s]", got.Groups, tc.wantGroups)
			}
		})
	}
}

// A key with a UID and no userRef reads its names in the present order, and
// the UID decides the object.
func TestKeyOwner_UIDWithoutUserRef(t *testing.T) {
	store := newMockStore()
	store.addUser("jdoe")
	data := map[string][]byte{
		"userUID":           []byte("uid-jdoe"),
		"preferredUsername": []byte("jdoe"),
		"subject":           []byte("jdoe"),
	}
	u, err := keyOwner(context.Background(), store, "ns", data)
	if err != nil || u.Name != "jdoe" {
		t.Fatalf("keyOwner = %v, %v; want jdoe", u, err)
	}
	data["userUID"] = []byte("uid-other")
	if _, err := keyOwner(context.Background(), store, "ns", data); !errors.Is(err, ErrNoOwner) {
		t.Fatalf("keyOwner with another UID: %v, want ErrNoOwner", err)
	}
}

// A store error answers the same value through both names.
func TestKeyOwner_StoreErrorIsUnavailable(t *testing.T) {
	store := &errorStore{mockStore: newMockStore()}
	store.users["jdoe"] = &v1alpha1.User{ObjectMeta: metav1.ObjectMeta{Name: "jdoe", UID: types.UID("uid-jdoe")}}
	data := map[string][]byte{
		"userUID":           []byte("uid-jdoe"),
		"preferredUsername": []byte("jdoe"),
		"subject":           []byte("jdoe"),
	}
	_, err := keyOwner(context.Background(), store, "ns", data)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("error %v does not match apikey.ErrUnavailable", err)
	}
	if !errors.Is(err, auth.ErrUnavailable) {
		t.Fatalf("error %v does not match auth.ErrUnavailable", err)
	}
}

func TestLDAPKeyClaims(t *testing.T) {
	store := newMockStore()
	store.addUser("alex")
	v := NewVerifier(store, "ns")
	identity := &auth.Claims{Subject: "alex", PreferredUsername: "alex", Email: "alex@example.com", Groups: []string{"directory-admins"}}
	ldapPrefix, _, ldapToken, err := v.GenerateLDAPKey(context.Background(), identity, 0, "")
	if err != nil {
		t.Fatalf("GenerateLDAPKey: %v", err)
	}
	got, isLDAP, err := v.LDAPKeyClaims(context.Background(), ldapToken)
	if err != nil || !isLDAP {
		t.Fatalf("LDAPKeyClaims(ldap key) = %v, %v; want true, nil", isLDAP, err)
	}
	if got.Subject != "alex" || got.Email != "alex@example.com" || got.Groups == nil || len(got.Groups) != 0 {
		t.Errorf("identity = %+v, want alex with no groups", got)
	}

	_, _, ownedToken, err := v.Generate(context.Background(), identity, 0, "alex", "")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if _, isLDAP, err := v.LDAPKeyClaims(context.Background(), ownedToken); err != nil || isLDAP {
		t.Errorf("LDAPKeyClaims(owned key) = %v, %v; want false, nil", isLDAP, err)
	}

	if err := v.Revoke(context.Background(), ldapPrefix); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, _, err := v.LDAPKeyClaims(context.Background(), ldapToken); err == nil {
		t.Error("LDAPKeyClaims accepted a revoked key")
	}
}
