package starts

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

const (
	// ConsumerName is the durable consumer of the start stream.
	ConsumerName = "agent-task-starts"
	// retryDelay is the wait before a redelivery after an error.
	retryDelay = 60 * time.Second
	// ensureDelay is the wait before a new attempt to bind the consumer.
	ensureDelay = 30 * time.Second
)

// ConsumerConfig returns the config of the durable consumer. Each agent runner
// replica pulls from the one consumer.
func ConsumerConfig() *nats.ConsumerConfig {
	return &nats.ConsumerConfig{
		Durable:       ConsumerName,
		FilterSubject: startreq.SubjectWildcard,
		DeliverPolicy: nats.DeliverAllPolicy,
		AckPolicy:     nats.AckExplicitPolicy,
		AckWait:       60 * time.Second,
		MaxDeliver:    -1,
		MaxAckPending: 256,
	}
}

// Message is the acknowledgement surface of one start request.
type Message interface {
	Ack() error
	NakWithDelay(delay time.Duration) error
	Term() error
}

// RowCreator runs the start check of one request.
type RowCreator interface {
	Create(ctx context.Context, r startreq.StartRequest, f Facts) (agent.Session, Outcome, error)
}

// Handler takes a start request from the stream to a row.
type Handler struct {
	Creator RowCreator
	// FollowUps serves the reads of a comment event and of a request for a pull request.
	FollowUps FollowUps
	Logger    *slog.Logger
}

// Handle processes one message. The log holds no input of the request.
func (h Handler) Handle(ctx context.Context, msg Message, data []byte) {
	r, err := startreq.Decode(data)
	var unknown *startreq.UnknownPartError
	switch {
	case errors.As(err, &unknown):
		// A newer replica can know the part. The stream drops the request after its age limit.
		h.Logger.Warn("agent task start: the request has a part of a newer version", "task", r.Namespace+"/"+r.Name, "part", unknown.Part)
		_ = msg.NakWithDelay(retryDelay)
		return
	case err != nil:
		h.Logger.Warn("agent task start: the request does not decode")
		_ = msg.Term()
		return
	}
	r, facts, err := h.facts(ctx, r)
	var outcome Outcome
	if err == nil {
		_, outcome, err = h.Creator.Create(ctx, r, facts)
	}
	if errors.Is(err, errDrop) {
		outcome, err = Dropped, nil
	}
	if err != nil {
		h.Logger.Warn("agent task start", "task", r.Namespace+"/"+r.Name, "trigger", r.TriggerType, "error", err.Error())
		_ = msg.NakWithDelay(retryDelay)
		return
	}
	h.Logger.Info("agent task start", "task", r.Namespace+"/"+r.Name, "trigger", r.TriggerType, "outcome", string(outcome))
	_ = msg.Ack()
}

// Run pulls the start requests until ctx ends.
func Run(ctx context.Context, conn *bus.Conn, h Handler) {
	pull(ctx, conn, ConsumerConfig(), h.Handle, h.Logger)
}

// pull gives the messages of one durable consumer to handle until ctx ends. The BFF owns
// the stream, so pull tries again while the stream is absent.
func pull(ctx context.Context, conn *bus.Conn, cfg *nats.ConsumerConfig, handle func(context.Context, Message, []byte), logger *slog.Logger) {
	logger = logger.With("consumer", cfg.Durable)
	var sub *nats.Subscription
	for ctx.Err() == nil {
		if sub == nil {
			s, err := bind(conn, cfg)
			if err != nil {
				logger.Warn("agent task consumer: waiting for the stream", "error", err.Error())
				select {
				case <-ctx.Done():
				case <-time.After(ensureDelay):
				}
				continue
			}
			sub = s
		}
		msgs, err := sub.Fetch(1, nats.MaxWait(5*time.Second))
		if err != nil {
			if errors.Is(err, nats.ErrTimeout) {
				continue
			}
			logger.Warn("agent task consumer: fetch", "error", err.Error())
			_ = sub.Unsubscribe()
			sub = nil
			// A lost connection can fail each fetch at once.
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
			continue
		}
		for _, m := range msgs {
			handle(ctx, natsMsg{m}, m.Data)
		}
	}
}

func bind(conn *bus.Conn, cfg *nats.ConsumerConfig) (*nats.Subscription, error) {
	if _, err := conn.StreamInfo(startreq.StreamName); err != nil {
		return nil, err
	}
	if err := conn.EnsureConsumer(startreq.StreamName, cfg.Durable, cfg); err != nil {
		return nil, err
	}
	return conn.PullSubscribe(cfg.FilterSubject, startreq.StreamName, cfg.Durable)
}

type natsMsg struct{ m *nats.Msg }

func (n natsMsg) Ack() error                         { return n.m.Ack() }
func (n natsMsg) NakWithDelay(d time.Duration) error { return n.m.NakWithDelay(d) }
func (n natsMsg) Term() error                        { return n.m.Term() }
