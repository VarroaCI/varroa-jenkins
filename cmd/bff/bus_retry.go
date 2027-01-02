package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// The bounds of a wait for new bff grants at BFF start. The NATS servers load
// the grants some seconds after a chart upgrade. Until then each create of a
// stream or a bucket times out, because the server reports a denied publish only
// on the connection. The startup probe of the chart allows 240 seconds, and the
// wait must stay far below that limit.
const (
	// grantWait is the longest time from the first try to the start of the
	// last try.
	grantWait = 90 * time.Second
	// grantPause is the pause between two tries.
	grantPause = 5 * time.Second
)

// retryNoReply calls try until it succeeds. what names the object in the log. A
// timeout of a NATS request tries again after pause, and each such try logs one
// line at Warn. No try starts later than wait after the first one. Another
// error, the last timeout, or the end of ctx returns the error of the last try.
func retryNoReply(ctx context.Context, what string, try func() error, wait, pause time.Duration, logger *slog.Logger) error {
	deadline := time.Now().Add(wait)
	for n := 1; ; n++ {
		err := try()
		if err == nil {
			return nil
		}
		if !gotNoReply(err) || !time.Now().Add(pause).Before(deadline) {
			return err
		}
		logger.Warn(what+" is not ready; trying again", "try", n, "error", err)
		t := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			t.Stop()
			return err
		case <-t.C:
		}
	}
}

// gotNoReply reports whether the NATS request of err got no answer: it timed
// out, or no responder took it. A publish that the bff grants do not cover times
// out.
func gotNoReply(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || bus.IsNoReply(err)
}
