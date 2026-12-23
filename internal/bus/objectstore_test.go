package bus

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"testing/iotest"
	"time"
)

func readObject(t *testing.T, o *ObjectStore, name string) ([]byte, error) {
	t.Helper()
	r, err := o.Get(context.Background(), name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	return io.ReadAll(r)
}

func TestObjectStore(t *testing.T) {
	c := connectTest(t, startTestServer(t))
	store, err := c.EnsureObjectStore(ObjectStoreConfig{Bucket: "objects_test", TTL: time.Hour, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	body := bytes.Repeat([]byte("0123456789abcdef"), 40000)
	if err := store.Put(ctx, "a", iotest.HalfReader(bytes.NewReader(body))); err != nil {
		t.Fatal(err)
	}
	if got, err := readObject(t, store, "a"); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("read %d bytes, %v", len(got), err)
	}
	// 640000 bytes are 5 chunks of 128 KiB, and one message holds the object data.
	if info, err := c.StreamInfo("OBJ_objects_test"); err != nil || info.State.Msgs != 6 {
		t.Fatalf("the object has %d messages, %v; want 6", info.State.Msgs, err)
	}

	broken := errors.New("broken body")
	if err := store.Put(ctx, "b", io.MultiReader(bytes.NewReader(body[:200000]), iotest.ErrReader(broken))); !errors.Is(err, broken) {
		t.Fatalf("Put of a broken body = %v", err)
	}
	if _, err := store.Get(ctx, "b"); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("Get after a broken body = %v, want ErrObjectNotFound", err)
	}
	if names, err := store.Names(ctx); err != nil || len(names) != 1 || names[0] != "a" {
		t.Errorf("names = %v, %v; want a", names, err)
	}
	// The bucket has a limit of 1 MiB, and the first object holds 640000 bytes.
	if err := store.Put(ctx, "c", bytes.NewReader(body)); err == nil {
		t.Fatal("a write above the limit of the bucket passed")
	}
	// The refused write can leave its record, and its caller deletes it.
	if err := store.Delete("c"); err != nil {
		t.Fatal(err)
	}

	if err := store.Delete("a"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(ctx, "a"); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("Get after Delete = %v, want ErrObjectNotFound", err)
	}
	if names, err := store.Names(ctx); err != nil || len(names) != 0 {
		t.Errorf("names of an empty bucket = %v, %v", names, err)
	}
	if err := store.Delete("absent"); err != nil {
		t.Fatalf("Delete of an absent object = %v", err)
	}
}

// TestEnsureObjectStoreUpdates pins that a changed setting reaches a bucket that
// exists, and that the objects stay.
func TestEnsureObjectStoreUpdates(t *testing.T) {
	c := connectTest(t, startTestServer(t))
	cfg := ObjectStoreConfig{Bucket: "objects_update", TTL: time.Hour, MaxBytes: 1 << 20}
	store, err := c.EnsureObjectStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), "a", bytes.NewReader([]byte("x"))); err != nil {
		t.Fatal(err)
	}
	cfg.TTL, cfg.MaxBytes = 2*time.Hour, 2<<20
	if store, err = c.EnsureObjectStore(cfg); err != nil {
		t.Fatal(err)
	}
	info, err := c.StreamInfo("OBJ_objects_update")
	if err != nil || info.Config.MaxAge != 2*time.Hour || info.Config.MaxBytes != 2<<20 {
		t.Fatalf("config after the update = %+v, %v", info, err)
	}
	if got, err := readObject(t, store, "a"); err != nil || string(got) != "x" {
		t.Fatalf("object after the update = %q, %v", got, err)
	}
	if _, err := c.ObjectStore("absent"); err == nil {
		t.Fatal("ObjectStore bound to a bucket that does not exist")
	}
}
