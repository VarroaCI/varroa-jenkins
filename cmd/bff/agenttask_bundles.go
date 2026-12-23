package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskbundle"
	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

const (
	// bundleGrace is the time that a bundle outlives its approval.
	bundleGrace = time.Hour
	// bundleExpiryCheck is the interval of the read of the approval expiry.
	bundleExpiryCheck = time.Minute
	// defaultApprovalExpiry applies to an install with no assistant.
	defaultApprovalExpiry = 24 * time.Hour
	// bundleSweepEvery is the interval of the delete of the bundles of ended runs.
	bundleSweepEvery = time.Minute
)

// bundleBuckets creates and updates a bucket.
type bundleBuckets interface {
	EnsureObjectStore(cfg bus.ObjectStoreConfig) (*bus.ObjectStore, error)
}

// ensureTaskBundles creates the bucket of the task bundles and returns the size
// limit of one bundle.
func ensureTaskBundles(conn bundleBuckets, expiry time.Duration) (*bus.ObjectStore, int64, error) {
	limit, err := taskbundle.MaxBytesFromEnv()
	if err != nil {
		return nil, 0, err
	}
	total, err := taskbundle.BucketMaxBytesFromEnv()
	if err != nil {
		return nil, 0, err
	}
	store, err := conn.EnsureObjectStore(bus.ObjectStoreConfig{Bucket: bus.AgentBundlesBucket, TTL: expiry + bundleGrace, MaxBytes: total})
	if err != nil {
		return nil, 0, fmt.Errorf("the bucket of the agent task bundles needs %d bytes of NATS storage (%s): %w", total, taskbundle.EnvBucketMaxBytes, err)
	}
	return store, limit, nil
}

// approvalExpiry returns the present approval expiry of the assistant.
func approvalExpiry(rt *api.AssistantRuntime) time.Duration {
	if rt == nil || rt.Live == nil {
		return defaultApprovalExpiry
	}
	if d := rt.Live.Load().Config.ApprovalExpiry; d > 0 {
		return d
	}
	return defaultApprovalExpiry
}

// followApprovalExpiry makes the lifetime of the bucket longer when the approval
// expiry grows. It never makes it shorter, because an approval that exists keeps
// its expiry.
func followApprovalExpiry(ctx context.Context, conn bundleBuckets, have time.Duration, expiry func() time.Duration, every time.Duration, logger *slog.Logger) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		want := expiry()
		if want <= have {
			continue
		}
		if _, _, err := ensureTaskBundles(conn, want); err != nil {
			logger.Warn("the lifetime of the agent task bundles stays shorter than the approval expiry", "error", err)
			continue
		}
		have = want
	}
}

// sweepBundles removes the bundles of the ended runs until ctx ends. Each replica
// does it, because a second delete changes nothing.
func sweepBundles(ctx context.Context, bundles api.AgentTaskBundles, st store.Store, every time.Duration, logger *slog.Logger) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		sweepCtx, cancel := context.WithTimeout(ctx, every)
		if err := api.SweepTaskBundles(sweepCtx, bundles, st); err != nil && ctx.Err() == nil {
			logger.Warn("sweep the agent task bundles", "error", err)
		}
		cancel()
	}
}
