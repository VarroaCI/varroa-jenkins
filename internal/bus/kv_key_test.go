package bus

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestValidKey checks the key rule of the key-value API.
func TestValidKey(t *testing.T) {
	valid := []string{"req.abc", "grant.0123abcd.ffff", "dcr_abc-DEF", "a/b=c"}
	for _, k := range valid {
		if !validKey(k) {
			t.Errorf("validKey(%q) = false, want true", k)
		}
	}
	invalid := []string{"", "*", ">", "a.*", "a.>", ".a", "a.", "a..b", "a b", "a*b"}
	for _, k := range invalid {
		if validKey(k) {
			t.Errorf("validKey(%q) = true, want false", k)
		}
	}
}

// TestKVRefusesWildcardKey checks that a key with a wildcard token names no
// entry on a read, and that each write refuses it before any request.
func TestKVRefusesWildcardKey(t *testing.T) {
	s := startTestServer(t)
	c := connectTest(t, s)
	kv, err := c.EnsureKVWithLimits("invalidkeys", time.Hour, 1<<20, 1024)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	ctx := context.Background()
	rev, err := kv.CreateContext(ctx, "a", []byte("x"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	for _, k := range []string{"*", ">", "a.*", "a.>", "", ".a", "a.", "a..b", "a b"} {
		v, got, err := kv.EntryFromLeader(ctx, k)
		if v != nil || got != 0 || err != nil {
			t.Errorf("EntryFromLeader(%q) = %q, %d, %v; want nil, 0, nil", k, v, got, err)
		}
	}

	if _, err := kv.CreateContext(ctx, "a.*", []byte("y")); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("CreateContext(a.*) = %v, want ErrInvalidKey", err)
	}
	if _, err := kv.UpdateContext(ctx, "a.*", []byte("y"), 0); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("UpdateContext(a.*) = %v, want ErrInvalidKey", err)
	}
	if err := kv.DeleteContext(ctx, "a.*", rev); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("DeleteContext(a.*) = %v, want ErrInvalidKey", err)
	}

	v, got, err := kv.EntryFromLeader(ctx, "a")
	if err != nil || string(v) != "x" || got != rev {
		t.Fatalf("valid key after the refusals = %q, %d, %v; want x, %d, nil", v, got, err, rev)
	}
}
