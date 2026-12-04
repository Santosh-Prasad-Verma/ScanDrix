package relay

import (
	"context"
	"time"

	"github.com/scandrix/backend/internal/telemetry"
)

// MessagePublisher publishes messages to the physical message broker (RabbitMQ/Kafka).
type MessagePublisher interface {
	Publish(ctx context.Context, topic string, payload []byte) error
}

// RelayDispatcher continuously polls the outbox and publishes pending messages.
type RelayDispatcher struct {
	store     *OutboxStore
	publisher MessagePublisher
	config    RelayConfig
	stopChan  chan struct{}
}

// NewRelayDispatcher initializes the outbox relay runner.
func NewRelayDispatcher(store *OutboxStore, pub MessagePublisher, cfg RelayConfig) *RelayDispatcher {
	return &RelayDispatcher{
		store:     store,
		publisher: pub,
		config:    cfg,
		stopChan:  make(chan struct{}),
	}
}

// ProcessBatch performs a single poll-and-dispatch pass. Returns the number of messages successfully sent.
func (d *RelayDispatcher) ProcessBatch(ctx context.Context) (int, error) {
	claimed, err := d.store.ClaimPending(ctx, d.config.WorkerID, d.config.BatchSize, d.config.ClaimDuration)
	if err != nil {
		return 0, err
	}

	publishedCount := 0
	failedCount := 0

	for _, msg := range claimed {
		err := d.publisher.Publish(ctx, msg.Topic, msg.Payload)
		if err != nil {
			// Record failure (increments retry count or sets DEAD_LETTER)
			_ = d.store.RecordFailure(ctx, msg.ID, err.Error())
			failedCount++
		} else {
			// Mark message as PUBLISHED
			_ = d.store.MarkPublished(ctx, msg.ID)
			publishedCount++
		}
	}

	if lagStats, lagErr := d.store.GetLag(ctx); lagErr == nil && lagStats != nil {
		telemetry.GetMetrics().RecordOutboxRelayStats(lagStats.PendingCount, lagStats.OldestPending, publishedCount, failedCount)
	} else {
		telemetry.GetMetrics().RecordOutboxRelayStats(0, 0, publishedCount, failedCount)
	}

	return publishedCount, nil
}

// Start begins background polling until context cancellation or Stop() call.
// Uses adaptive backoff up to 2s when idle so outbox polling does not spin on empty tables.
func (d *RelayDispatcher) Start(ctx context.Context) {
	base := d.config.PollInterval
	if base <= 0 {
		base = 100 * time.Millisecond
	}
	maxIdle := 2 * time.Second
	if maxIdle < base {
		maxIdle = base
	}
	current := base
	timer := time.NewTimer(current)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-d.stopChan:
			return
		case <-timer.C:
			processed, _ := d.ProcessBatch(ctx)
			if processed > 0 {
				current = base
			} else if current < maxIdle {
				current *= 2
				if current > maxIdle {
					current = maxIdle
				}
			}
			timer.Reset(current)
		}
	}
}

// Stop terminates the background polling loop.
func (d *RelayDispatcher) Stop() {
	close(d.stopChan)
}
