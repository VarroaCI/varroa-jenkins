package bus

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/nats-io/nats.go"
)

// AgentBundlesBucket is the object store bucket of the git bundles of agent task
// runs. The BFF writes and deletes an object, and the operator reads it. An
// object is content of a tenant sandbox and never holds a credential.
const AgentBundlesBucket = "varroa_agent_bundles"

// ErrObjectNotFound is returned by a read of an object that does not exist.
var ErrObjectNotFound = errors.New("bus: object not found")

// ObjectStoreConfig configures one object store bucket.
type ObjectStoreConfig struct {
	Bucket string
	// TTL is the lifetime of an object.
	TTL time.Duration
	// MaxBytes bounds the bucket. A write above it fails and removes no object.
	MaxBytes int64
}

// ObjectStore reads and writes the objects of one bucket.
type ObjectStore struct {
	store nats.ObjectStore
}

// EnsureObjectStore creates a bucket, or updates the lifetime, the size limit,
// and the replica count of a bucket that exists.
func (c *Conn) EnsureObjectStore(cfg ObjectStoreConfig) (*ObjectStore, error) {
	store, err := c.js.CreateObjectStore(&nats.ObjectStoreConfig{
		Bucket: cfg.Bucket, TTL: cfg.TTL, MaxBytes: cfg.MaxBytes, Storage: nats.FileStorage, Replicas: c.Replicas(),
	})
	if err == nil {
		return &ObjectStore{store: store}, nil
	}
	if !errors.Is(err, nats.ErrStreamNameAlreadyInUse) {
		return nil, fmt.Errorf("ensure object store %s: %w", cfg.Bucket, err)
	}
	info, err := c.js.StreamInfo("OBJ_" + cfg.Bucket)
	if err != nil {
		return nil, fmt.Errorf("ensure object store %s: %w", cfg.Bucket, err)
	}
	stream := info.Config
	stream.MaxAge, stream.MaxBytes, stream.Replicas = cfg.TTL, cfg.MaxBytes, c.Replicas()
	if _, err := c.js.UpdateStream(&stream); err != nil {
		return nil, fmt.Errorf("update object store %s: %w", cfg.Bucket, err)
	}
	return c.ObjectStore(cfg.Bucket)
}

// ObjectStore binds to a bucket that exists. It creates nothing.
func (c *Conn) ObjectStore(bucket string) (*ObjectStore, error) {
	store, err := c.js.ObjectStore(bucket)
	if err != nil {
		return nil, fmt.Errorf("object store %s: %w", bucket, err)
	}
	return &ObjectStore{store: store}, nil
}

// Put streams r into the object name in chunks. An error of r leaves no object.
func (o *ObjectStore) Put(ctx context.Context, name string, r io.Reader) error {
	if _, err := o.store.Put(&nats.ObjectMeta{Name: name}, fullReader{r}, nats.Context(ctx)); err != nil {
		return fmt.Errorf("put object: %w", err)
	}
	return nil
}

// fullReader fills each read. The object store makes one message of each read, so
// a slow sender would otherwise make a message of each byte.
type fullReader struct{ r io.Reader }

func (f fullReader) Read(p []byte) (int, error) {
	n, err := io.ReadFull(f.r, p)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.EOF
	}
	return n, err
}

// Get opens the object name. The read compares the stored digest at the end of
// the object. The caller closes the reader.
func (o *ObjectStore) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	res, err := o.store.Get(name, nats.Context(ctx))
	if errors.Is(err, nats.ErrObjectNotFound) {
		return nil, ErrObjectNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get object: %w", err)
	}
	return res, nil
}

// Names returns the name of each object.
func (o *ObjectStore) Names(ctx context.Context) ([]string, error) {
	infos, err := o.store.List(nats.Context(ctx))
	if errors.Is(err, nats.ErrNoObjectsFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list objects: %w", err)
	}
	names := make([]string, 0, len(infos))
	for _, info := range infos {
		names = append(names, info.Name)
	}
	return names, nil
}

// Delete removes the object name. An object that does not exist is no error.
func (o *ObjectStore) Delete(name string) error {
	if err := o.store.Delete(name); err != nil && !errors.Is(err, nats.ErrObjectNotFound) {
		return fmt.Errorf("delete object: %w", err)
	}
	return nil
}
