package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskbundle"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

type fakeBuckets struct {
	configs chan bus.ObjectStoreConfig
	err     error
}

func (f fakeBuckets) EnsureObjectStore(cfg bus.ObjectStoreConfig) (*bus.ObjectStore, error) {
	f.configs <- cfg
	return &bus.ObjectStore{}, f.err
}

func TestEnsureTaskBundles(t *testing.T) {
	f := fakeBuckets{configs: make(chan bus.ObjectStoreConfig, 1)}
	t.Setenv(taskbundle.EnvMaxBundleBytes, "10")
	t.Setenv(taskbundle.EnvBucketMaxBytes, "100")
	_, limit, err := ensureTaskBundles(f, approvalExpiry(nil))
	want := bus.ObjectStoreConfig{Bucket: "varroa_agent_bundles", TTL: 25 * time.Hour, MaxBytes: 100}
	if got := <-f.configs; err != nil || limit != 10 || got != want {
		t.Errorf("ensure = %+v, %d, %v; want %+v", got, limit, err, want)
	}
	f.err = errors.New("insufficient storage")
	if _, _, err := ensureTaskBundles(f, time.Hour); err == nil || !strings.Contains(err.Error(), taskbundle.EnvBucketMaxBytes) {
		t.Errorf("error = %v, want the name of the setting", err)
	}
}

func TestFollowApprovalExpiry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := fakeBuckets{configs: make(chan bus.ObjectStoreConfig, 10)}
	values := make(chan time.Duration, 3)
	for _, h := range []time.Duration{12, 72, 48} {
		values <- h * time.Hour
	}
	done := make(chan struct{})
	expiry := func() time.Duration {
		select {
		case d := <-values:
			return d
		default:
			cancel()
			return 0
		}
	}
	go func() {
		followApprovalExpiry(ctx, f, 24*time.Hour, expiry, time.Millisecond, slog.New(slog.DiscardHandler))
		close(done)
	}()
	<-done
	close(f.configs)
	var ttls []time.Duration
	for c := range f.configs {
		ttls = append(ttls, c.TTL)
	}
	if len(ttls) != 1 || ttls[0] != 73*time.Hour {
		t.Errorf("lifetimes = %v, want one of 73 hours", ttls)
	}
}
