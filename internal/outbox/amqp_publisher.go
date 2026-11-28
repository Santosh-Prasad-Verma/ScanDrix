// internal/outbox/amqp_publisher.go
package outbox

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

type AMQPBatchPublisher struct {
	mu   sync.Mutex
	conn *amqp.Connection
	ch   *amqp.Channel
}

func NewAMQPBatchPublisher(conn *amqp.Connection) (*AMQPBatchPublisher, error) {
	p := &AMQPBatchPublisher{conn: conn}
	if err := p.initConfirmChannel(); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *AMQPBatchPublisher) initConfirmChannel() error {
	ch, err := p.conn.Channel()
	if err != nil {
		return fmt.Errorf("amqp: open channel: %w", err)
	}
	if err := ch.Confirm(false); err != nil {
		_ = ch.Close()
		return fmt.Errorf("amqp: enable publisher confirms: %w", err)
	}
	p.ch = ch
	return nil
}

// PublishBatchWithConfirm pipelines all events over AMQP 0-9-1 and awaits Quorum Queue ACKs.
func (p *AMQPBatchPublisher) PublishBatchWithConfirm(
	ctx context.Context,
	exchange string,
	events []OutboxRecord,
) ([]bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.ch == nil || p.ch.IsClosed() {
		if err := p.initConfirmChannel(); err != nil {
			return nil, err
		}
	}

	confirmations := make([]*amqp.DeferredConfirmation, len(events))
	acked := make([]bool, len(events))

	// Phase 1: Pipeline all publishes onto the TCP socket without blocking on individual ACKs
	for i, ev := range events {
		hdrs := amqp.Table{
			"x-tenant-id":   ev.TenantID.String(),
			"x-provider":    ev.Provider,
			"x-delivery-id": ev.DeliveryID,
		}
		for k, v := range ev.Headers {
			hdrs[k] = v
		}

		dc, err := p.ch.PublishWithDeferredConfirmWithContext(
			ctx,
			exchange,
			ev.RoutingKey,
			false, // mandatory
			false, // immediate
			amqp.Publishing{
				Headers:      hdrs,
				ContentType:  "application/json",
				DeliveryMode: amqp.Persistent, // Required for Quorum Queue disk persistence
				MessageId:    ev.ID.String(),
				Timestamp:    time.Now().UTC(),
				Body:         ev.Payload,
			},
		)
		if err != nil {
			return acked, fmt.Errorf("amqp: publish message %d: %w", i, err)
		}
		confirmations[i] = dc
	}

	// Phase 2: Collect all DeferredConfirmations
	var firstErr error
	for i, dc := range confirmations {
		if dc == nil {
			continue
		}
		ok, err := dc.WaitContext(ctx)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		acked[i] = ok
		if !ok && firstErr == nil {
			firstErr = errors.New("amqp: broker nacked message")
		}
	}

	return acked, firstErr
}
