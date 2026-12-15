package bus

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

func TestEnsureKVWithLimits(t *testing.T) {
	s := startTestServer(t)
	c := connectTest(t, s)

	if _, err := c.EnsureKVWithLimits("limits", 10*time.Minute, 1<<20, 1024); err != nil {
		t.Fatalf("create: %v", err)
	}
	si, err := c.JetStream().StreamInfo("KV_limits")
	if err != nil {
		t.Fatalf("stream info: %v", err)
	}
	cfg := si.Config
	if cfg.MaxAge != 10*time.Minute || cfg.MaxBytes != 1<<20 || cfg.MaxMsgSize != 1024 {
		t.Fatalf("limits = %v, %d, %d; want 10m, 1MiB, 1024", cfg.MaxAge, cfg.MaxBytes, cfg.MaxMsgSize)
	}
	if cfg.MaxMsgsPerSubject != 1 || cfg.Storage != nats.FileStorage {
		t.Fatalf("history %d, storage %v; want 1 and file storage", cfg.MaxMsgsPerSubject, cfg.Storage)
	}

	if _, err := c.EnsureKVWithLimits("limits", 20*time.Minute, 2<<20, 1024); err != nil {
		t.Fatalf("second call with other limits: %v", err)
	}
	si, err = c.JetStream().StreamInfo("KV_limits")
	if err != nil {
		t.Fatalf("stream info: %v", err)
	}
	if si.Config.MaxAge != 20*time.Minute || si.Config.MaxBytes != 2<<20 {
		t.Fatalf("after update: %v, %d; want 20m, 2MiB", si.Config.MaxAge, si.Config.MaxBytes)
	}

	if _, err := c.EnsureKVWithLimits("limits", 20*time.Minute, 2<<20, 1024); err != nil {
		t.Fatalf("third call with the same limits: %v", err)
	}
}

func TestEntryFromLeader(t *testing.T) {
	s := startTestServer(t)
	c := connectTest(t, s)
	kv, err := c.EnsureKVWithLimits("leader", time.Hour, 1<<20, 1024)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	ctx := context.Background()

	rev, err := kv.CreateContext(ctx, "a", []byte("x"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	v, got, err := kv.EntryFromLeader(ctx, "a")
	if err != nil || string(v) != "x" || got != rev {
		t.Fatalf("leader read = %q, %d, %v; want x, %d, nil", v, got, err, rev)
	}

	v, got, err = kv.EntryFromLeader(ctx, "missing")
	if v != nil || got != 0 || err != nil {
		t.Fatalf("missing key = %q, %d, %v; want nil, 0, nil", v, got, err)
	}

	if err := kv.DeleteContext(ctx, "a", rev); err != nil {
		t.Fatalf("delete: %v", err)
	}
	v, got, err = kv.EntryFromLeader(ctx, "a")
	if v != nil || got != 0 || err != nil {
		t.Fatalf("deleted key = %q, %d, %v; want nil, 0, nil", v, got, err)
	}

	s.Shutdown()
	dctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, err = kv.EntryFromLeader(dctx, "a")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stopped server: %v; want context.DeadlineExceeded", err)
	}
	// The read ends at the deadline of the caller, not at leaderReadWait.
	if elapsed := time.Since(start); elapsed >= leaderReadWait {
		t.Fatalf("stopped server: the read took %v; want the 50ms deadline", elapsed)
	}
}

func TestCount(t *testing.T) {
	s := startTestServer(t)
	c := connectTest(t, s)
	kv, err := c.EnsureKVWithLimits("count", time.Hour, 1<<20, 1024)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	ctx := context.Background()
	for _, k := range []string{"a", "b", "c"} {
		if _, err := kv.CreateContext(ctx, k, []byte("x")); err != nil {
			t.Fatalf("create %s: %v", k, err)
		}
	}
	n, err := kv.Count(ctx)
	if err != nil || n != 3 {
		t.Fatalf("Count = %d, %v; want 3, nil", n, err)
	}
}

// fakeWatchKV answers Watch with a fixed watcher. The other methods of
// nats.KeyValue are not called.
type fakeWatchKV struct {
	nats.KeyValue
	w nats.KeyWatcher
}

func (f fakeWatchKV) Watch(string, ...nats.WatchOpt) (nats.KeyWatcher, error) { return f.w, nil }

type fakeWatcher struct {
	upd  chan nats.KeyValueEntry
	errc chan error
}

func (f *fakeWatcher) Context() context.Context           { return nil }
func (f *fakeWatcher) Updates() <-chan nats.KeyValueEntry { return f.upd }
func (f *fakeWatcher) Stop() error                        { return nil }
func (f *fakeWatcher) Error() <-chan error                { return f.errc }

func TestEntriesMatching(t *testing.T) {
	s := startTestServer(t)
	c := connectTest(t, s)
	kv, err := c.EnsureKVWithLimits("scan", time.Hour, 1<<20, 1024)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	ctx := context.Background()
	revs := map[string]uint64{}
	for _, k := range []string{"grant.aa.x", "grant.aa.y", "grant.ab.x"} {
		rev, err := kv.CreateContext(ctx, k, []byte(k))
		if err != nil {
			t.Fatalf("create %s: %v", k, err)
		}
		revs[k] = rev
	}

	t.Run("filter", func(t *testing.T) {
		got, err := kv.EntriesMatching(ctx, "grant.aa.*")
		if err != nil {
			t.Fatalf("scan: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("scan = %+v; want grant.aa.x and grant.aa.y", got)
		}
		for _, e := range got {
			if e.Key != "grant.aa.x" && e.Key != "grant.aa.y" {
				t.Fatalf("scan answered %s", e.Key)
			}
			if string(e.Value) != e.Key || e.Revision != revs[e.Key] {
				t.Fatalf("entry %+v; want value %s and revision %d", e, e.Key, revs[e.Key])
			}
		}
	})

	t.Run("no match", func(t *testing.T) {
		got, err := kv.EntriesMatching(ctx, "grant.zz.*")
		if err != nil || len(got) != 0 {
			t.Fatalf("scan = %+v, %v; want an empty list and no error", got, err)
		}
	})

	t.Run("deleted key", func(t *testing.T) {
		if err := kv.DeleteContext(ctx, "grant.ab.x", revs["grant.ab.x"]); err != nil {
			t.Fatalf("delete: %v", err)
		}
		got, err := kv.EntriesMatching(ctx, "grant.ab.*")
		if err != nil || len(got) != 0 {
			t.Fatalf("scan = %+v, %v; want no deleted key", got, err)
		}
	})

	t.Run("ended context", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := kv.EntriesMatching(cctx, "grant.aa.*"); !errors.Is(err, context.Canceled) {
			t.Fatalf("scan with an ended context: %v; want context.Canceled", err)
		}
	})

	entry, err := kv.KeyValue().Get("grant.aa.x")
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	t.Run("watcher closed before its marker", func(t *testing.T) {
		w := &fakeWatcher{upd: make(chan nats.KeyValueEntry, 2), errc: make(chan error, 1)}
		w.upd <- entry
		close(w.upd)
		close(w.errc)
		got, err := (&KV{bucket: fakeWatchKV{w: w}}).EntriesMatching(ctx, "grant.aa.*")
		if !errors.Is(err, errScanIncomplete) || got != nil {
			t.Fatalf("scan = %+v, %v; want no list and errScanIncomplete", got, err)
		}
	})

	t.Run("watcher timeout", func(t *testing.T) {
		w := &fakeWatcher{upd: make(chan nats.KeyValueEntry, 2), errc: make(chan error, 1)}
		w.upd <- entry
		w.errc <- nats.ErrKeyWatcherTimeout
		w.upd <- nil
		got, err := (&KV{bucket: fakeWatchKV{w: w}}).EntriesMatching(ctx, "grant.aa.*")
		if !errors.Is(err, nats.ErrKeyWatcherTimeout) || got != nil {
			t.Fatalf("scan = %+v, %v; want no list and the watcher timeout", got, err)
		}
	})
}
