package recordstore

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// RecorderConsumerName is the durable pull consumer name every recorder
// replica binds to, sharing one queue over the varroa_builds stream.
const RecorderConsumerName = "recorder"

// ackWait bounds how long the recorder has to decide one message's
// disposition before JetStream redelivers it.
const ackWait = 30 * time.Second

// dropDeleteAttempts bounds the deliveries of a drop whose object delete fails.
// With backoffDelay, the last one comes about 55 minutes after the first.
const dropDeleteAttempts = 60

// backoffFloor and backoffCeiling bound the NakWithDelay backoff a retryable
// failure uses, doubling from the minimum toward the maximum.
const (
	backoffFloor   = time.Second
	backoffCeiling = 60 * time.Second
)

// EnsureIngestConsumer creates or updates the durable "recorder" pull
// consumer on stream, with explicit acknowledgement, AckWait 30s, and
// MaxDeliver -1. Every replica calls this with the same durable name,
// which is JetStream's queue-group equivalent for pull consumers.
//
// It sets no MaxAckPending, so the server default of 1000 applies. A
// message that waits after NakWithDelay holds one of these slots. At the
// bound the server delivers no new message to any replica, so the events
// of every tenant wait in the stream until a slot frees.
func EnsureIngestConsumer(conn *bus.Conn, stream string) error {
	return conn.EnsureConsumer(stream, RecorderConsumerName, &nats.ConsumerConfig{
		Durable:    RecorderConsumerName,
		AckPolicy:  nats.AckExplicitPolicy,
		AckWait:    ackWait,
		MaxDeliver: -1,
	})
}

// RunIngestConsumer drains the varroa_builds stream through the durable
// "recorder" consumer until ctx is cancelled, applying the D4
// disposition table to every message. retentionRuns is the store's
// configured run retention: an event whose intent is gone and whose
// occurred_at predates it is terminally acknowledged rather than
// retried forever.
func RunIngestConsumer(ctx context.Context, conn *bus.Conn, ingester *Ingester, metrics *IngestMetrics, retentionRuns time.Duration, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	if err := EnsureIngestConsumer(conn, bus.BuildsStreamName); err != nil {
		return err
	}
	sub, err := conn.PullSubscribe(bus.BuildsWildcard, bus.BuildsStreamName, RecorderConsumerName)
	if err != nil {
		return err
	}
	defer func() { _ = sub.Unsubscribe() }()

	for {
		if ctx.Err() != nil {
			return nil
		}
		msgs, err := conn.DrainConsumer(sub, 32)
		if err != nil {
			if errors.Is(err, nats.ErrTimeout) {
				continue
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(time.Second):
				continue
			}
		}
		for _, msg := range msgs {
			handleIngestMessage(ctx, ingester, metrics, retentionRuns, logger, msg)
		}
	}
}

// handleIngestMessage applies the D4 disposition table to one delivered
// message. It replaces each NUL escape before the decode
// (replaceNULEscapes), so every kind and every field of an envelope stores
// U+FFFD in place of a NUL character.
func handleIngestMessage(ctx context.Context, ingester *Ingester, metrics *IngestMetrics, retentionRuns time.Duration, logger *slog.Logger, msg *nats.Msg) {
	var env IngestEnvelope
	if err := json.Unmarshal(replaceNULEscapes(msg.Data), &env); err != nil {
		metrics.addUnknown(ctx, UnknownCauseDecode)
		logger.Warn("undecodable build event acknowledged", "error", err)
		_ = msg.Ack()
		return
	}

	if !IsKnownKind(env.Kind) {
		metrics.addUnknown(ctx, UnknownCauseKind)
		logger.Warn("unknown build event kind acknowledged", "kind", env.Kind, "runID", env.RunID)
		_ = msg.Ack()
		return
	}

	switch {
	case env.SchemaVersion < minSchemaVersion:
		metrics.addUnknown(ctx, UnknownCauseVersionBelow)
		logger.Warn("build event schema version below minimum acknowledged",
			"schemaVersion", env.SchemaVersion, "runID", env.RunID)
		_ = msg.Ack()
		return
	case env.SchemaVersion > maxSchemaVersion:
		metrics.addUnknown(ctx, UnknownCauseVersionAbove)
		logger.Warn("build event schema version above maximum retried",
			"schemaVersion", env.SchemaVersion, "runID", env.RunID)
		_ = msg.NakWithDelay(backoffCeiling)
		return
	}

	result, err := ingester.ApplyDelivery(ctx, env, announceWaitOpen(msg))
	switch {
	case err == nil:
		if result.Conflict {
			metrics.addConflict(ctx)
			logger.Warn("run.started build number conflict acknowledged",
				"runID", env.RunID, "kind", env.Kind, "buildNumber", result.ConflictNumber,
				"holderRunID", result.ConflictRunID)
		}
		if result.NumberMismatch {
			metrics.addNumberMismatch(ctx)
			logger.Warn("run.started build number differs from its grant",
				"runID", env.RunID, "granted", result.MismatchGranted, "reported", result.MismatchReported)
		}
		if result.SupersededStart {
			metrics.addSupersededStart(ctx)
			logger.Warn("run.started for a superseded grant acknowledged without a write",
				"runID", env.RunID, "reported", result.SupersededReported, "stored", result.SupersededStored,
				"instance", env.CellInstance, "owner", result.SupersededOwner)
		}
		if result.ForeignSender {
			// A stale cell can replay thousands of buffered events, so
			// this line stays at debug level, like a dropped heartbeat.
			logger.Debug("build event from a cell instance that does not own the run acknowledged without a write",
				"runID", env.RunID, "kind", env.Kind, "instance", env.CellInstance)
		}
		if result.Truncated {
			metrics.addScheduleTruncated(ctx)
			logger.Warn("job schedule envelope truncated; stored every carried row and deleted none",
				"cluster", env.Cluster, "namespace", env.Namespace, "cell", env.Cell)
		}
		if result.TriggerFailedReason != "" {
			metrics.addTriggerFailed(ctx, result.TriggerFailedReason)
			if result.TriggerFailedStored {
				logger.Info("failed build trigger recorded",
					"runID", env.RunID, "reasonCode", result.TriggerFailedReason)
			} else {
				logger.Info("failed build trigger skipped; a run already holds that run id",
					"runID", env.RunID, "reasonCode", result.TriggerFailedReason)
			}
		}
		if env.Kind == KindRunResumeFailed {
			// The command's own target, never the envelope's
			// CellInstance: an INSTANCE_MISMATCH failure proves the cell
			// registers a different pod than the command named.
			if result.ResumeFailedCleared {
				logger.Info("failed resume re-armed the run",
					"runID", env.RunID, "instance", result.ResumeFailedInstance,
					"reasonCode", result.ResumeFailedReason)
			} else {
				logger.Info("failed resume left the run on its deadline",
					"runID", env.RunID, "instance", result.ResumeFailedInstance,
					"reasonCode", result.ResumeFailedReason)
			}
		}
		if env.Kind == KindRunCommandRefused {
			metrics.addCommandRefused(ctx, result.CommandRefused, result.CommandRefusedStored)
			if result.CommandRefusedStored {
				logger.Info("refused run command recorded",
					"runID", env.RunID, "command", result.CommandRefused)
			} else {
				logger.Info("refused run command skipped; no run row or a newer notice",
					"runID", env.RunID, "command", result.CommandRefused)
			}
		}
		if env.Kind == KindRunCancelled {
			if result.RunCancelledStored {
				logger.Info("cancelled queued run ended", "runID", env.RunID)
			} else {
				logger.Info("queued cancel skipped; the run is not a queued run of that cell",
					"runID", env.RunID, "cell", env.Cell)
			}
		}
		if result.ScheduleStale {
			metrics.addScheduleStale(ctx)
			logger.Info("stale job schedule envelope acknowledged with no change",
				"cluster", env.Cluster, "namespace", env.Namespace, "cell", env.Cell)
		}
		if result.InventoryAhead {
			metrics.addInventoryAhead(ctx, env.Kind)
			logger.Warn("job inventory set taken ahead of the recorder clock refused; watermark kept",
				"kind", env.Kind, "cluster", env.Cluster, "namespace", env.Namespace, "cell", env.Cell,
				"cellInstance", env.CellInstance, "takenAt", env.OccurredAt, "aheadBy", result.InventoryAheadBy)
		}
		// The export bound of the plugin limits the refused rows, and so
		// these lines, to a few hundred for each envelope.
		for _, row := range result.RefusedRows {
			logger.Error("job inventory row refused by the database; the other rows are stored",
				"kind", env.Kind, "cluster", env.Cluster, "namespace", env.Namespace, "cell", env.Cell,
				"tenant", row.Tenant, "jobPath", cutLogValue(row.JobPath), "jobPathBytes", len(row.JobPath),
				"triggerType", row.TriggerType, "sqlstate", sqlState(row.Err), "error", row.Err)
		}
		if env.Kind == KindRunTriggerAccepted {
			metrics.addTriggerAccepted(ctx, result.TriggerAcceptedStored)
			if result.TriggerAcceptedStored {
				logger.Info("accepted build trigger recorded", "runID", env.RunID)
			} else {
				logger.Info("accepted build trigger skipped; a run already holds that run id",
					"runID", env.RunID)
			}
		}
		_ = msg.Ack()
	case errors.Is(err, ErrIntentMissing):
		if time.Since(env.OccurredAt) > retentionRuns {
			metrics.addOrphan(ctx)
			logger.Warn("build event orphaned by expired intent acknowledged",
				"runID", env.RunID, "kind", env.Kind, "occurredAt", env.OccurredAt)
			_ = msg.Ack()
			return
		}
		_ = msg.NakWithDelay(backoffDelay(msg))
	case errors.Is(err, ErrAwaitingAnnounce):
		logger.Debug("build event of a pod that the operator has not announced waits for the announce",
			"runID", env.RunID, "kind", env.Kind, "instance", env.CellInstance)
		_ = msg.NakWithDelay(announceRetryDelay)
	case errors.Is(err, errDropObjectsLeft):
		if !dropRetryOpen(msg) {
			logger.Error("the stored state of a dropped run is not deleted; no more tries",
				"runID", env.RunID, "error", err)
			_ = msg.Ack()
			return
		}
		logger.Warn("the stored state of a dropped run is not deleted; the drop is retried",
			"runID", env.RunID, "error", err)
		_ = msg.NakWithDelay(backoffDelay(msg))
	case errors.Is(err, ErrUnknownKind):
		metrics.addUnknown(ctx, UnknownCauseKind)
		logger.Warn("unknown ingest kind acknowledged", "runID", env.RunID, "kind", env.Kind, "error", err)
		_ = msg.Ack()
	case errors.Is(err, ErrMalformedEnvelope):
		metrics.addUnknown(ctx, UnknownCauseDecode)
		logger.Warn("malformed ingest envelope acknowledged", "runID", env.RunID, "kind", env.Kind, "error", err)
		_ = msg.Ack()
	case isPermanentDataError(err):
		// A redelivery fails the same way. The stream has no age limit,
		// so a retried message holds one ack-pending slot of the consumer
		// with no end.
		logger.Error("build event refused by the database; message terminated",
			"runID", env.RunID, "kind", env.Kind, "cluster", env.Cluster, "namespace", env.Namespace,
			"cell", env.Cell, "tenant", env.Tenant, "jobPath", env.JobPath,
			"sqlstate", sqlState(err), "error", err)
		_ = msg.Term()
	default:
		logger.Warn("retryable ingest failure", "runID", env.RunID, "kind", env.Kind, "error", err)
		_ = msg.NakWithDelay(backoffDelay(msg))
	}
}

// announceWaitOpen reports whether msg may still wait for the operator's
// announce of its sender (ErrAwaitingAnnounce). The delivery count bounds
// the wait, so a clock difference between two hosts cannot extend it.
// Each waiting delivery comes announceRetryDelay after the one before, so
// the last waiting delivery comes about announceWait after the first. A
// message with no metadata does not wait.
func announceWaitOpen(msg *nats.Msg) bool {
	meta, err := msg.Metadata()
	if err != nil || meta == nil {
		return false
	}
	return meta.NumDelivered <= uint64(announceWait/announceRetryDelay)
}

// dropRetryOpen reports whether a drop whose object delete failed comes again.
// The bound keeps a store that refuses each delete from filling the pending
// slots of the consumer. A message with no metadata does not come again.
func dropRetryOpen(msg *nats.Msg) bool {
	meta, err := msg.Metadata()
	return err == nil && meta != nil && meta.NumDelivered < dropDeleteAttempts
}

// backoffDelay computes the NakWithDelay backoff for msg, doubling from
// backoffFloor toward backoffCeiling by delivery attempt.
func backoffDelay(msg *nats.Msg) time.Duration {
	meta, err := msg.Metadata()
	if err != nil || meta == nil || meta.NumDelivered == 0 {
		return backoffFloor
	}
	delay := backoffFloor
	for i := uint64(1); i < meta.NumDelivered && delay < backoffCeiling; i++ {
		delay *= 2
	}
	if delay > backoffCeiling {
		delay = backoffCeiling
	}
	return delay
}
