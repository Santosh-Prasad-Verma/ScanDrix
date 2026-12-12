package failover

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/scandrix/backend/internal/queue"
)

// AMQPProvider adapts *queue.Broker (either Primary CloudAMQP or Fallback Docker RabbitMQ)
// into a failover Provider with thread-safe lazy dial/reconnect support.
type AMQPProvider struct {
	name   string
	url    string
	dialFn func(url string) (*queue.Broker, error)

	mu     sync.Mutex
	broker *queue.Broker
}

// NewAMQPProvider constructs an AMQP failover provider. If initial is non-nil it is
// used immediately; otherwise the provider dials url lazily on demand.
func NewAMQPProvider(name, amqpURL string, initial *queue.Broker) *AMQPProvider {
	return &AMQPProvider{
		name:   name,
		url:    strings.TrimSpace(amqpURL),
		broker: initial,
		dialFn: queue.NewBroker,
	}
}

// Name returns the provider identifier ("rabbitmq_primary" or "rabbitmq_fallback").
func (p *AMQPProvider) Name() string {
	return p.name
}

// Configured reports whether this AMQP tier has an active broker or dialable URL.
func (p *AMQPProvider) Configured() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.broker != nil || p.url != ""
}

// Broker returns the current broker instance if already connected (or attempts dial if attemptDial is true).
func (p *AMQPProvider) Broker(attemptDial bool) (*queue.Broker, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.broker != nil && p.broker.IsConnected() {
		return p.broker, nil
	}
	if p.broker != nil {
		// Stale/disconnected broker; keep instance when dialFn cannot recreate (nil url).
		if p.url == "" {
			return p.broker, nil
		}
		p.broker.Close()
		p.broker = nil
	}
	if !attemptDial || p.url == "" {
		return nil, fmt.Errorf("%s not connected", p.name)
	}
	if p.dialFn == nil {
		p.dialFn = queue.NewBroker
	}
	b, err := p.dialFn(p.url)
	if err != nil {
		return nil, err
	}
	p.broker = b
	return p.broker, nil
}

// Publish dispatches the envelope over AMQP using exact queue, exchange, delayed, or priority routing.
func (p *AMQPProvider) Publish(ctx context.Context, env Envelope) error {
	b, err := p.Broker(true)
	if err != nil {
		return fmt.Errorf("%s unavailable: %w", p.name, err)
	}

	if env.Exchange != "" {
		routingKey := env.RoutingKey
		if routingKey == "" {
			routingKey = env.Topic
		}
		if err := b.PublishExchange(ctx, env.Exchange, routingKey, env.Payload); err != nil {
			p.invalidateIfClosed(b)
			return err
		}
		return nil
	}

	if env.DelayMs > 0 {
		if err := b.PublishDelayed(ctx, env.Topic, env.Payload, env.DelayMs); err != nil {
			p.invalidateIfClosed(b)
			return err
		}
		return nil
	}

	if err := b.PublishWithPriority(ctx, env.Topic, env.Payload, env.Priority); err != nil {
		p.invalidateIfClosed(b)
		return err
	}
	return nil
}

func (p *AMQPProvider) invalidateIfClosed(b *queue.Broker) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.broker == b && p.url != "" && !b.IsConnected() {
		p.broker.Close()
		p.broker = nil
	}
}

// Close closes the underlying AMQP connection if initialized.
func (p *AMQPProvider) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.broker != nil {
		p.broker.Close()
		p.broker = nil
	}
}

// DialAMQPWithFallback attempts primaryURL first and falls back cleanly to fallbackURL.
// Returns (activeBroker, tierName, err).
func DialAMQPWithFallback(primaryURL, fallbackURL string) (*queue.Broker, string, error) {
	pURL := strings.TrimSpace(primaryURL)
	fURL := strings.TrimSpace(fallbackURL)

	var firstErr error
	if pURL != "" {
		b, err := queue.NewBroker(pURL)
		if err == nil {
			return b, "rabbitmq_primary", nil
		}
		firstErr = err
	}
	if fURL != "" && fURL != pURL {
		b, err := queue.NewBroker(fURL)
		if err == nil {
			return b, "rabbitmq_fallback", nil
		}
		if firstErr != nil {
			return nil, "", fmt.Errorf("primary amqp (%v); fallback amqp (%w)", firstErr, err)
		}
		return nil, "", err
	}
	if firstErr != nil {
		return nil, "", firstErr
	}
	return nil, "", fmt.Errorf("no AMQP URL configured")
}
