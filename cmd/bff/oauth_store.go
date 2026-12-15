package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	oauthstore "github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// The bounds of the OAuth store open at BFF start. The NATS servers load new
// bff grants some seconds after a chart upgrade. Until then each bucket create
// times out, because the server reports a denied publish only on the
// connection. The startup probe of the chart allows 240 seconds, and the wait
// must stay far below that limit.
const (
	// oauthStoreWait is the longest time from the first try to the start of
	// the last try.
	oauthStoreWait = 90 * time.Second
	// oauthStorePause is the pause between two tries.
	oauthStorePause = 5 * time.Second
)

// openOAuthStore calls open until it succeeds. A timeout of a NATS request
// tries again after pause, and each such try logs one line at Warn. No try
// starts later than wait after the first one. Another error, the last
// timeout, or the end of ctx returns the error of the last try.
func openOAuthStore(ctx context.Context, open func() (*oauthstore.Store, error), wait, pause time.Duration, logger *slog.Logger) (*oauthstore.Store, error) {
	deadline := time.Now().Add(wait)
	for try := 1; ; try++ {
		st, err := open()
		if err == nil {
			return st, nil
		}
		if !oauthStoreRetryable(err) || !time.Now().Add(pause).Before(deadline) {
			return nil, err
		}
		logger.Warn("the MCP OAuth store is not ready; trying again", "try", try, "error", err)
		t := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, err
		case <-t.C:
		}
	}
}

// oauthStoreRetryable reports whether the NATS request of err got no answer:
// it timed out, or no responder took it. A publish that the bff grants do not
// cover times out.
func oauthStoreRetryable(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || bus.IsNoReply(err)
}
