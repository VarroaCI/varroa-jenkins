package secretstest

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

// Keys holds the signing keys of the suite for an engine with static keys.
// KeyNext signs with the key that RotateKeys makes the current one, so C8 is a
// read after a rotation with no change in the engine.
type Keys struct {
	trusted []string
	sets    map[KeyName]*identity.KeySet
}

// NewKeys makes the keys of one run.
func NewKeys(t *testing.T) *Keys {
	t.Helper()
	before := mint(t)
	after, err := identity.RotateKeys(before, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	k := &Keys{sets: map[KeyName]*identity.KeySet{
		KeyCurrent: KeySet(t, before), KeyNext: KeySet(t, after), KeyUnknown: KeySet(t, mint(t)),
	}}
	for _, public := range k.sets[KeyCurrent].PublicKeys() {
		k.trusted = append(k.trusted, public.PEM)
	}
	return k
}

// Trusted returns the public keys that an administrator gives to the engine
// before the rotation.
func (k *Keys) Trusted() []string { return slices.Clone(k.trusted) }

// Sign returns an identity with claims, and signs it with the key of name.
func (k *Keys) Sign(t *testing.T, name KeyName, claims map[string]any) secrets.Token {
	t.Helper()
	exp, _ := claims["exp"].(int64)
	token, err := k.sets[name].Sign(claims, time.Unix(exp, 0))
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// KeySet loads key files as the recorder does. The files are in a directory that
// the test removes.
func KeySet(t *testing.T, files map[string][]byte) *identity.KeySet {
	t.Helper()
	dir := t.TempDir()
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := os.WriteFile(filepath.Join(dir, name), files[name], 0o600); err != nil {
			t.Fatal(err)
		}
	}
	set, err := identity.LoadKeySet(dir)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func mint(t *testing.T) map[string][]byte {
	t.Helper()
	files, err := identity.MintKeys(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return files
}
