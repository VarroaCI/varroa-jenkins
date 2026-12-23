package loop

import (
	"context"
	"log/slog"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
)

// Sweep expires the approvals that are due, and it ends the sessions whose
// lease has lapsed. A lapsed run is recorded as lost. A session of a kind in skip
// keeps its lapsed lease.
func Sweep(ctx context.Context, st store.Store, skip []agent.SessionKind) error {
	_, _, err := st.Sweep(ctx, skip)
	return err
}

// StartSweeper runs Sweep every interval until ctx is done.
func StartSweeper(ctx context.Context, st store.Store, every time.Duration, skip []agent.SessionKind, logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := Sweep(ctx, st, skip); err != nil && ctx.Err() == nil {
				logger.Warn("assistant sweep failed", "error", err.Error())
			}
		}
	}
}
