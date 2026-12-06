package kafka

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/appraisal-crm/notification-service/internal/domain"
	"github.com/google/uuid"
	"github.com/segmentio/kafka-go"
)

// Deduplicator records completed event handling.
type Deduplicator interface {
	Seen(ctx context.Context, eventID string) (bool, error)
	Mark(ctx context.Context, eventID string) error
}

// EventDispatcher processes consumed domain events.
type EventDispatcher interface {
	DispatchEvent(ctx context.Context, env domain.EventEnvelope) error
}

// Consumer consumes messages from a Kafka topic and routes them to the dispatcher.
type Consumer struct {
	degraded atomic.Bool
	reader   *kafka.Reader
	dedup    Deduplicator
	svc      EventDispatcher
	topic    string
}

func NewConsumer(brokers []string, groupID, topic string, dedup Deduplicator, svc EventDispatcher) *Consumer {
	return &Consumer{
		reader: kafka.NewReader(kafka.ReaderConfig{
			Brokers: brokers,
			GroupID: groupID,
			Topic:   topic,
		}),
		dedup: dedup,
		svc:   svc,
		topic: topic,
	}
}

// Run retries transient fetch, processing and commit errors in place. In
// particular, it does not fetch another message while a delivery is pending.
func (c *Consumer) Run(ctx context.Context) error {
	for ctx.Err() == nil {
		var m kafka.Message
		if !c.retry(ctx, "fetch", func() error {
			var err error
			m, err = c.reader.FetchMessage(ctx)
			return err
		}) {
			break
		}
		if !c.retry(ctx, "process", func() error { return c.process(ctx, m) }) {
			break
		}
		if !c.retry(ctx, "commit", func() error { return c.reader.CommitMessages(ctx, m) }) {
			break
		}
		c.degraded.Store(false)
	}
	return nil
}

func (c *Consumer) retry(ctx context.Context, operation string, fn func() error) bool {
	delay := time.Second
	for ctx.Err() == nil {
		if err := fn(); err == nil {
			return true
		} else if ctx.Err() == nil {
			c.degraded.Store(true)
			slog.WarnContext(ctx, "retrying Kafka operation", "operation", operation, "error", err, "delay", delay)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
		delay = min(2*delay, 30*time.Second)
	}
	return false
}

func (c *Consumer) process(ctx context.Context, m kafka.Message) error {
	var env domain.EventEnvelope
	if err := json.Unmarshal(m.Value, &env); err != nil {
		slog.WarnContext(ctx, "skipping malformed event", "error", err, "topic", c.topic, "offset", m.Offset)
		return nil
	}

	if env.EventID == uuid.Nil {
		slog.WarnContext(ctx, "skipping event without event_id", "topic", c.topic, "offset", m.Offset)
		return nil
	}

	dup, err := c.dedup.Seen(ctx, env.EventID.String())
	if err != nil {
		return fmt.Errorf("dedup check: %w", err)
	}
	if dup {
		slog.InfoContext(ctx, "duplicate event, skipping", "event_id", env.EventID, "event_type", env.EventType)
		return nil
	}

	if err := c.svc.DispatchEvent(ctx, env); err != nil {
		return fmt.Errorf("dispatch event %s: %w", env.EventType, err)
	}

	if err := c.dedup.Mark(ctx, env.EventID.String()); err != nil {
		return fmt.Errorf("mark event processed: %w", err)
	}

	slog.InfoContext(ctx, "processed Kafka domain event", "event_type", env.EventType, "event_id", env.EventID, "request_id", env.RequestID)
	return nil
}

// Degraded reports whether the last delivery is being retried.
func (c *Consumer) Degraded() bool {
	return c.degraded.Load()
}

func (c *Consumer) Close() error {
	return c.reader.Close()
}
