package bus

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go"
)

// The command stream carries only imperative one-shot commands. The
// desired-state command and the token grant do not use JetStream: they
// travel as core NATS requests on MiteDesiredSubject, so no stream stores
// their credential values.

// replicaArg resolves the effective replica count from an optional variadic
// argument. When omitted it defaults to 1; any value < 1 is clamped to 1.
// The variadic form (rather than a mandatory positional param) lets callers
// that don't care about replication — chiefly tests — keep their existing
// call sites, while production callers pass Conn.Replicas().
func replicaArg(replicas []int) int {
	if len(replicas) == 0 {
		return 1
	}
	return clampReplicas(replicas[0])
}

// StreamConfig returns a default JetStream stream configuration for the
// varroa command/result stream. The stream captures all mite.*.*.*.out subjects
// (operator→mite commands) for reliable, ordered delivery. The optional
// replicas argument sets the JetStream replica count (default 1); pass the NATS
// cluster size (Conn.Replicas()) so the stream survives a single NATS pod loss.
func StreamConfig(name string, replicas ...int) *nats.StreamConfig {
	return &nats.StreamConfig{
		Name:      name,
		Subjects:  []string{"mite.*.*.*.out"},
		Retention: nats.WorkQueuePolicy,
		MaxAge:    24 * time.Hour,
		Storage:   nats.FileStorage,
		Replicas:  replicaArg(replicas),
	}
}

// BuildsStreamConfig returns a JetStream stream config for the build-event
// work queue. It captures builds.> with WorkQueuePolicy, so an
// acknowledged message leaves the stream and only one non-overlapping
// consumer may read it. Discard is DiscardNew and MaxAge is zero: a build
// event is the only durable copy of that build's record, so a full
// stream rejects a publish instead of evicting an unconsumed one.
// MaxBytes is fixed at 1 GiB. The optional replicas argument sets the
// JetStream replica count (default 1).
func BuildsStreamConfig(name string, replicas ...int) *nats.StreamConfig {
	return &nats.StreamConfig{
		Name:      name,
		Subjects:  []string{BuildsWildcard},
		Retention: nats.WorkQueuePolicy,
		Discard:   nats.DiscardNew,
		MaxAge:    0,
		MaxBytes:  1 << 30, // 1 GiB
		Storage:   nats.FileStorage,
		Replicas:  replicaArg(replicas),
	}
}

// EnsureStream creates the stream if it does not already exist, or updates
// an existing stream's subjects if they differ. When the update finds no
// stream, the create is the call that failed, so the error is the one of the
// create.
func (c *Conn) EnsureStream(cfg *nats.StreamConfig) error {
	_, createErr := c.js.AddStream(cfg)
	if createErr == nil {
		return nil
	}
	// If the stream already exists, try updating it.
	_, err := c.js.UpdateStream(cfg)
	if errors.Is(err, nats.ErrStreamNotFound) {
		err = createErr
	}
	if err != nil {
		return fmt.Errorf("ensure stream %s: %w", cfg.Name, err)
	}
	return nil
}

// EnsureConsumer creates or updates a durable consumer on the given stream.
func (c *Conn) EnsureConsumer(stream, name string, cfg *nats.ConsumerConfig) error {
	// UpdateConsumer is idempotent — it creates or updates.
	_, err := c.js.UpdateConsumer(stream, cfg)
	if err != nil {
		// Fall back to AddConsumer if the stream was just created.
		_, err = c.js.AddConsumer(stream, cfg)
		if err != nil {
			return fmt.Errorf("ensure consumer %s/%s: %w", stream, name, err)
		}
	}
	return nil
}

// PullSubscribe creates a pull subscription on the given stream+consumer.
// subject should match the consumer's FilterSubject (or ">" for all).
func (c *Conn) PullSubscribe(subject, stream, consumer string) (*nats.Subscription, error) {
	sub, err := c.js.PullSubscribe(subject, consumer, nats.Bind(stream, consumer))
	if err != nil {
		return nil, fmt.Errorf("pull subscribe %s/%s: %w", stream, consumer, err)
	}
	return sub, nil
}

// PublishJetStream publishes data to a JetStream subject and waits for the
// server ack.
func (c *Conn) PublishJetStream(subject string, data []byte) (*nats.PubAck, error) {
	return c.js.Publish(subject, data)
}

// PublishJetStreamAsync publishes data to a JetStream subject without waiting
// for the server ack. Returns the PubAckFuture.
func (c *Conn) PublishJetStreamAsync(subject string, data []byte) (nats.PubAckFuture, error) {
	return c.js.PublishAsync(subject, data)
}

// PublishJetStreamMsgID publishes data to a JetStream subject with msgID in the
// Nats-Msg-Id header and waits for the stream ack until ctx ends. The stream
// stores one copy of an ID inside its duplicate window, so a caller can send
// the same ID again after a lost ack.
func (c *Conn) PublishJetStreamMsgID(ctx context.Context, subject string, data []byte, msgID string) (*nats.PubAck, error) {
	return c.js.Publish(subject, data, nats.MsgId(msgID), nats.Context(ctx))
}

// DrainConsumer fetches up to batchSize messages from a pull consumer. It
// waits at most 100 ms for them and returns the messages that arrive in that
// time. When no message arrives, it returns an error that wraps nats.ErrTimeout.
func (c *Conn) DrainConsumer(sub *nats.Subscription, batchSize int) ([]*nats.Msg, error) {
	msgs, err := sub.Fetch(batchSize, nats.MaxWait(100*time.Millisecond))
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}
	return msgs, nil
}

// DeleteConsumer deletes a durable consumer from a stream.
func (c *Conn) DeleteConsumer(stream, name string) error {
	return c.js.DeleteConsumer(stream, name)
}

// activityStreamMaxAge, activityStreamMaxMsgs, and activityStreamMaxBytes
// are the varroa_activity stream's fixed limits. The stream is a
// transport buffer between a publisher and the recorder, not a retention
// tier, so these values are fixed in code and do not come from chart
// values. The Postgres "activity" table is the durable copy.
const (
	activityStreamMaxAge   = 72 * time.Hour
	activityStreamMaxMsgs  = 1000000
	activityStreamMaxBytes = 1 << 30 // 1 GiB
)

// ActivityStreamConfig returns a JetStream stream config for the
// varroa_activity transport buffer. It captures activity.> with
// LimitsPolicy and DiscardOld, at the fixed limits above. The optional
// replicas argument sets the JetStream replica count (default 1); pass
// the NATS cluster size (Conn.Replicas()) so the buffer survives a
// single NATS pod loss.
func ActivityStreamConfig(name string, replicas ...int) *nats.StreamConfig {
	return &nats.StreamConfig{
		Name:      name,
		Subjects:  []string{ActivityWildcard},
		Retention: nats.LimitsPolicy,
		MaxAge:    activityStreamMaxAge,
		MaxMsgs:   activityStreamMaxMsgs,
		MaxBytes:  activityStreamMaxBytes,
		Discard:   nats.DiscardOld,
		Storage:   nats.FileStorage,
		Replicas:  replicaArg(replicas),
	}
}

// StreamInfo reads the current state of a JetStream stream. It returns
// the same error nats.go returns when the stream is absent
// (nats.ErrStreamNotFound), so a caller can branch on that case.
func (c *Conn) StreamInfo(name string) (*nats.StreamInfo, error) {
	info, err := c.js.StreamInfo(name)
	if err != nil {
		return nil, fmt.Errorf("stream info %s: %w", name, err)
	}
	return info, nil
}

// ConsumerInfo reads the current state of a durable or ephemeral
// JetStream consumer.
func (c *Conn) ConsumerInfo(stream, name string) (*nats.ConsumerInfo, error) {
	info, err := c.js.ConsumerInfo(stream, name)
	if err != nil {
		return nil, fmt.Errorf("consumer info %s/%s: %w", stream, name, err)
	}
	return info, nil
}

// ConsumerInfoContext is ConsumerInfo bounded by ctx. A caller with a
// deadline uses it, because the plain read waits for the default
// JetStream API timeout.
func (c *Conn) ConsumerInfoContext(ctx context.Context, stream, name string) (*nats.ConsumerInfo, error) {
	info, err := c.js.ConsumerInfo(stream, name, nats.Context(ctx))
	if err != nil {
		return nil, fmt.Errorf("consumer info %s/%s: %w", stream, name, err)
	}
	return info, nil
}

// WebhookStreamMaxAge is the age at which the webhook stream deletes a queued
// delivery. The stream deletes it without a record, so a consumer must act on a
// delivery before this age.
const WebhookStreamMaxAge = time.Hour

// WebhookStreamConfig returns a JetStream stream config for the bounded
// webhook replay stream. It captures webhook.> with LimitsPolicy so that
// multiple independent consumers can each read independently.
// MaxAge=WebhookStreamMaxAge, MaxMsgsPerSubject=1000, MaxBytes=64MiB, Discard=Old.
// replicas matches the caller-supplied value (same as activity stream).
func WebhookStreamConfig(name string, replicas int) *nats.StreamConfig {
	return &nats.StreamConfig{
		Name:              name,
		Subjects:          []string{WebhookWildcard},
		Retention:         nats.LimitsPolicy,
		MaxAge:            WebhookStreamMaxAge,
		MaxMsgsPerSubject: 1000,
		MaxBytes:          64 * 1024 * 1024, // 64 MiB
		Discard:           nats.DiscardOld,
		Storage:           nats.FileStorage,
		Replicas:          clampReplicas(replicas),
	}
}
