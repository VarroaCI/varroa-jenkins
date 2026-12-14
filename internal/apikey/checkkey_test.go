package apikey

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// countingStore counts the Secret reads of a mockStore.
type countingStore struct {
	*mockStore
	reads atomic.Int64
}

func (c *countingStore) GetSecret(ctx context.Context, name, ns string) (map[string][]byte, error) {
	c.reads.Add(1)
	return c.mockStore.GetSecret(ctx, name, ns)
}

// hookDeleteStore runs before of each Secret delete, before the delete.
type hookDeleteStore struct {
	*mockStore
	before func()
}

func (h *hookDeleteStore) DeleteSecret(ctx context.Context, name, ns string) error {
	if h.before != nil {
		h.before()
	}
	return h.mockStore.DeleteSecret(ctx, name, ns)
}

// failGetStore fails each Secret read with a plain error.
type failGetStore struct {
	*mockStore
}

func (f *failGetStore) GetSecret(context.Context, string, string) (map[string][]byte, error) {
	return nil, errors.New("api server down")
}

// newTestKey creates a key of the user "testuser" with v and answers its
// prefix and its token.
func newTestKey(t *testing.T, v *Verifier) (prefix, token string) {
	t.Helper()
	claims := &auth.Claims{Subject: "testuser", PreferredUsername: "testuser"}
	prefix, _, token, err := v.Generate(context.Background(), claims, 0, "testuser", "")
	if err != nil {
		t.Fatalf("Generate() error: %v", err)
	}
	return prefix, token
}

func TestVerify_ClaimsCarryKeyPrefix(t *testing.T) {
	store := newMockStore()
	store.addUser("testuser")
	v := NewVerifier(store, "default")
	prefix, token := newTestKey(t, v)

	got, err := v.Verify(context.Background(), token)
	if err != nil {
		t.Fatalf("Verify() error: %v", err)
	}
	if got.APIKeyPrefix != prefix {
		t.Errorf("APIKeyPrefix = %q, want %q", got.APIKeyPrefix, prefix)
	}
}

func TestCheckKey_AnswersFromCacheWithoutStoreRead(t *testing.T) {
	store := &countingStore{mockStore: newMockStore()}
	store.addUser("testuser")
	v := NewVerifier(store, "default")
	prefix, token := newTestKey(t, v)
	if _, err := v.Verify(context.Background(), token); err != nil {
		t.Fatal(err)
	}

	before := store.reads.Load()
	for range 5 {
		if _, err := v.CheckKey(context.Background(), prefix); err != nil {
			t.Fatalf("CheckKey() error: %v", err)
		}
	}
	if n := store.reads.Load() - before; n != 0 {
		t.Errorf("store reads = %d, want 0 for a live cache entry", n)
	}
}

func TestCheckKey_ColdCacheReadsStoreOnce(t *testing.T) {
	store := &countingStore{mockStore: newMockStore()}
	store.addUser("testuser")
	v := NewVerifier(store, "default")
	prefix, token := newTestKey(t, v)

	before := store.reads.Load()
	for range 2 {
		if _, err := v.CheckKey(context.Background(), prefix); err != nil {
			t.Fatalf("CheckKey() error: %v", err)
		}
	}
	if n := store.reads.Load() - before; n != 1 {
		t.Fatalf("store reads = %d, want 1 for a cold cache", n)
	}

	before = store.reads.Load()
	if _, err := v.Verify(context.Background(), token); err != nil {
		t.Fatalf("Verify() error: %v", err)
	}
	if n := store.reads.Load() - before; n != 0 {
		t.Errorf("store reads = %d after a verify, want 0", n)
	}
}

func TestCheckKey_RevokedKeyRefused(t *testing.T) {
	store := newMockStore()
	store.addUser("testuser")
	v := NewVerifier(store, "default")
	prefix, _ := newTestKey(t, v)
	if err := v.Revoke(context.Background(), prefix); err != nil {
		t.Fatal(err)
	}

	_, err := v.CheckKey(context.Background(), prefix)
	if err == nil {
		t.Fatal("CheckKey of a revoked key passed")
	}
	if errors.Is(err, auth.ErrCheckUnavailable) {
		t.Errorf("a revoked key answered ErrCheckUnavailable: %v", err)
	}
}

func TestCheckKey_RevokedOnAnotherReplica(t *testing.T) {
	store := newMockStore()
	store.addUser("testuser")
	a := NewVerifier(store, "default")
	b := NewVerifier(store, "default")
	prefix, token := newTestKey(t, a)
	if _, err := b.Verify(context.Background(), token); err != nil {
		t.Fatal(err)
	}

	if err := a.Revoke(context.Background(), prefix); err != nil {
		t.Fatal(err)
	}
	if _, err := b.CheckKey(context.Background(), prefix); err != nil {
		t.Errorf("replica B refused the key inside its cache life: %v", err)
	}

	b.cache = newVerifiedCache(time.Minute)
	if _, err := b.CheckKey(context.Background(), prefix); err == nil {
		t.Error("replica B passed a revoked key after its cache expired")
	}
}

func TestCheckKey_ExpiredKeyRefused(t *testing.T) {
	store := newMockStore()
	store.addUser("testuser")
	v := NewVerifier(store, "default")
	prefix, _ := newTestKey(t, v)

	data, _ := store.GetSecret(context.Background(), "apikey-"+prefix, "default")
	data["expires"] = []byte(time.Now().Add(-time.Hour).Format(time.RFC3339))

	if _, err := v.CheckKey(context.Background(), prefix); err == nil {
		t.Fatal("CheckKey of an expired key passed")
	}
}

func TestCheckKey_OwnerDeletedRefused(t *testing.T) {
	store := newMockStore()
	u := store.addUser("testuser")
	v := NewVerifier(store, "default")
	prefix, token := newTestKey(t, v)
	if _, err := v.Verify(context.Background(), token); err != nil {
		t.Fatal(err)
	}

	delete(store.users, "testuser")
	v.cache.evictOwner(string(u.UID))

	_, err := v.CheckKey(context.Background(), prefix)
	if !errors.Is(err, ErrNoOwner) {
		t.Fatalf("err = %v, want ErrNoOwner", err)
	}
}

func TestCheckKey_StoreErrorWrapsCheckUnavailable(t *testing.T) {
	store := newMockStore()
	store.addUser("testuser")
	prefix, _ := newTestKey(t, NewVerifier(store, "default"))
	v := NewVerifier(&failGetStore{mockStore: store}, "default")

	_, err := v.CheckKey(context.Background(), prefix)
	if !errors.Is(err, auth.ErrCheckUnavailable) {
		t.Errorf("err = %v, want it to wrap auth.ErrCheckUnavailable", err)
	}
	if !errors.Is(err, ErrUnavailable) {
		t.Errorf("err = %v, want it to wrap ErrUnavailable", err)
	}
}

func TestRevoke_VerifyDuringDeleteLeavesNoEntry(t *testing.T) {
	store := &hookDeleteStore{mockStore: newMockStore()}
	store.addUser("testuser")
	v := NewVerifier(store, "default")
	prefix, token := newTestKey(t, v)

	// The verify runs inside the delete, so it reads the key before the delete.
	store.before = func() {
		if _, err := v.Verify(context.Background(), token); err != nil {
			t.Errorf("verify during delete: %v", err)
		}
	}
	if err := v.Revoke(context.Background(), prefix); err != nil {
		t.Fatal(err)
	}
	store.before = nil

	if _, err := v.Verify(context.Background(), token); err == nil {
		t.Fatal("a verify after the revoke passed from a cache entry stored during the delete")
	}
}
