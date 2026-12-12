package queue

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// ═══════════════════════════════════════════════════════════════
// 1. QUEUE NAMES & BROKER STATE (Topology constants & struct definition)
// ═══════════════════════════════════════════════════════════════

const (
	ReviewTaskQueue        = "scandrix.reviews.v1"
	FastCommandQueue       = "scandrix.fast.commands.v1"
	BillingEventQueue      = "scandrix.billing.v1"
	LifecycleEventQueue    = "scandrix.lifecycle.v1"
	SandboxInvalidateQueue = "scandrix.sandbox.invalidate.v1"
	ReviewDLX              = "scandrix.dlx"
	DelayedExchange        = "scandrix.delayed"

	RetryQueue30s  = "scandrix.retry.30s"
	RetryQueue120s = "scandrix.retry.120s"
	RetryQueue300s = "scandrix.retry.300s"
)

type retryTier struct {
	suffix string
	queue  string
	ttlMs  int64
}

var reviewRetryTiers = []retryTier{
	{suffix: "30s", queue: RetryQueue30s, ttlMs: 30_000},
	{suffix: "120s", queue: RetryQueue120s, ttlMs: 120_000},
	{suffix: "300s", queue: RetryQueue300s, ttlMs: 300_000},
}

// SelectRetryQueue maps a delayed routing key and delay duration (ms) onto a durable
// fixed-TTL retry queue and its queue-level TTL in milliseconds when the RabbitMQ
// x-delayed-message plugin is unavailable.
func SelectRetryQueue(targetQueue string, delayMs int64) (retryQueueName string, bucketTTLMs int64) {
	selected := reviewRetryTiers[0]
	for _, tier := range reviewRetryTiers {
		selected = tier
		if delayMs <= tier.ttlMs {
			break
		}
	}
	if targetQueue == "" || targetQueue == ReviewTaskQueue {
		return selected.queue, selected.ttlMs
	}
	return fmt.Sprintf("%s.retry.%s", targetQueue, selected.suffix), selected.ttlMs
}

// Broker manages an AMQP 0-9-1 connection to RabbitMQ with quorum queue, DLQ,
// publisher confirm/return telemetry, and delayed exchange/TTL retry support.
type Broker struct {
	url                 string
	conn                *amqp.Connection
	channel             *amqp.Channel
	confirmCh           <-chan amqp.Confirmation
	returnCh            <-chan amqp.Return
	delayedPluginActive bool
	mu                  sync.Mutex
	isClosing           bool
}

// ═══════════════════════════════════════════════════════════════
// 2. BROKER CONNECTION & QUEUE TOPOLOGY (DLX, delayed exchange & quorum queue probe)
// ═══════════════════════════════════════════════════════════════

// NewBroker establishes a resilient connection to the RabbitMQ broker.
func NewBroker(url string) (*Broker, error) {
	b := &Broker{url: url}
	if err := b.connect(); err != nil {
		return nil, err
	}
	return b, nil
}

// NewDeferredBroker constructs a Broker bound to url that connects lazily on first
// Publish or Consume without aborting startup when RabbitMQ is temporarily unreachable.
func NewDeferredBroker(url string) *Broker {
	return &Broker{url: url}
}

func (b *Broker) connect() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.connectLocked()
}

func (b *Broker) setupPublishChannelLocked(ch *amqp.Channel) error {
	if ch == nil {
		return fmt.Errorf("nil amqp channel")
	}
	if err := ch.Confirm(false); err != nil {
		b.confirmCh = nil
		b.returnCh = nil
		slog.Warn("Failed enabling RabbitMQ publisher confirms", "error", err)
		return nil
	}
	b.confirmCh = ch.NotifyPublish(make(chan amqp.Confirmation, 64))
	b.returnCh = ch.NotifyReturn(make(chan amqp.Return, 32))
	return nil
}

func (b *Broker) ensurePublishChannelLocked() error {
	if b.conn == nil || b.conn.IsClosed() {
		if b.isClosing {
			return fmt.Errorf("broker is closing")
		}
		if err := b.connectLocked(); err != nil {
			return fmt.Errorf("failed to reconnect broker: %w", err)
		}
		return nil
	}
	if b.channel == nil || b.channel.IsClosed() {
		ch, err := b.conn.Channel()
		if err != nil {
			return fmt.Errorf("failed to reopen channel: %w", err)
		}
		_ = b.setupPublishChannelLocked(ch)
		b.channel = ch
	}
	return nil
}

func (b *Broker) connectLocked() error {
	if b.channel != nil {
		_ = b.channel.Close()
		b.channel = nil
	}
	b.confirmCh = nil
	b.returnCh = nil
	b.delayedPluginActive = false
	if b.conn != nil {
		_ = b.conn.Close()
		b.conn = nil
	}

	conn, err := amqp.DialConfig(b.url, amqp.Config{
		Dial: amqp.DefaultDial(5 * time.Second),
	})
	if err != nil {
		return fmt.Errorf("failed to dial rabbitmq: %w", err)
	}

	ch, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("failed to open channel: %w", err)
	}

	// Declare Dead-Letter Exchange
	if err := ch.ExchangeDeclare(
		ReviewDLX,
		"direct",
		true,  // durable
		false, // auto-deleted
		false, // internal
		false, // no-wait
		nil,
	); err != nil {
		ch.Close()
		conn.Close()
		return fmt.Errorf("failed to declare dlx exchange: %w", err)
	}

	// Probe and declare Delayed Message Exchange safely on an isolated channel
	// to prevent channel closure on cloud brokers without x-delayed-message plugin
	delayedCh, err := conn.Channel()
	if err == nil {
		delayedArgs := amqp.Table{
			"x-delayed-type": "direct",
		}
		if err := delayedCh.ExchangeDeclare(
			DelayedExchange,
			"x-delayed-message",
			true,  // durable
			false, // auto-deleted
			false, // internal
			false, // no-wait
			delayedArgs,
		); err != nil {
			delayedCh.Close()
			b.delayedPluginActive = false
			// Declare fallback direct exchange safely for explicit retry bindings
			_ = ch.ExchangeDeclare(
				DelayedExchange,
				"direct",
				true,
				false,
				false,
				false,
				nil,
			)
		} else {
			b.delayedPluginActive = true
			delayedCh.Close()
		}
	}

	// Declare Task Queue with Dead-Letter routing and quorum replication
	queueArgs := amqp.Table{
		"x-queue-type":              "quorum",
		"x-dead-letter-exchange":    ReviewDLX,
		"x-dead-letter-routing-key": ReviewTaskQueue + ".dlq",
	}

	_, err = ch.QueueDeclare(
		ReviewTaskQueue,
		true,  // durable
		false, // delete when unused
		false, // exclusive
		false, // no-wait
		queueArgs,
	)
	if err != nil {
		// If queue already exists on the broker as classic (406 inequivalent arg),
		// reopen the channel and declare with classic fallback to support existing brokers
		_ = ch.Close()
		ch, err = conn.Channel()
		if err != nil {
			_ = conn.Close()
			return fmt.Errorf("failed to reopen channel after quorum probe: %w", err)
		}
		fallbackArgs := amqp.Table{
			"x-dead-letter-exchange":    ReviewDLX,
			"x-dead-letter-routing-key": ReviewTaskQueue + ".dlq",
		}
		_, err = ch.QueueDeclare(
			ReviewTaskQueue,
			true,  // durable
			false, // delete when unused
			false, // exclusive
			false, // no-wait
			fallbackArgs,
		)
		if err != nil {
			// If existing broker queue has differing arguments (406 inequivalent arg),
			// reopen channel and attach using passive declaration
			_ = ch.Close()
			ch, err = conn.Channel()
			if err != nil {
				_ = conn.Close()
				return fmt.Errorf("failed to reopen channel after classic probe: %w", err)
			}
			_, err = ch.QueueDeclarePassive(
				ReviewTaskQueue,
				true,  // durable
				false, // delete when unused
				false, // exclusive
				false, // no-wait
				nil,
			)
			if err != nil {
				_ = ch.Close()
				_ = conn.Close()
				return fmt.Errorf("failed to declare review task queue: %w", err)
			}
		}
	}

	// Ensure primary review queue has a durable bound .dlq queue
	declareDLQBinding(ch, ReviewTaskQueue)

	// Declare auxiliary durable queues with DLX + bound .dlq queues
	allWorkQueues := []string{
		ReviewTaskQueue,
		FastCommandQueue,
		BillingEventQueue,
		SandboxInvalidateQueue,
		LifecycleEventQueue,
	}
	for _, q := range allWorkQueues[1:] {
		declareDurableQueueWithDLX(ch, q)
	}

	if b.delayedPluginActive {
		// Bind x-delayed-message exchange explicitly to every durable target queue.
		for _, q := range allWorkQueues {
			if bindErr := ch.QueueBind(q, q, DelayedExchange, false, nil); bindErr != nil {
				slog.Warn("Failed binding queue to x-delayed-message exchange", "queue", q, "error", bindErr)
			}
		}
	} else {
		// Declare per-backoff TTL retry queues routing via default exchange back into the review queue.
		for _, tier := range reviewRetryTiers {
			if err := declareTTLRetryQueueLocked(ch, tier.queue, ReviewTaskQueue, tier.ttlMs); err != nil {
				slog.Warn("Failed declaring RabbitMQ TTL retry queue", "queue", tier.queue, "error", err)
			}
		}
	}

	_ = b.setupPublishChannelLocked(ch)
	b.conn = conn
	b.channel = ch
	return nil
}

func declareDLQBinding(ch *amqp.Channel, queueName string) {
	dlqName := queueName + ".dlq"
	if _, err := ch.QueueDeclare(
		dlqName,
		true,  // durable
		false, // delete when unused
		false, // exclusive
		false, // no-wait
		nil,
	); err != nil {
		slog.Warn("Failed declaring dead-letter queue", "dlq", dlqName, "error", err)
		return
	}
	if err := ch.QueueBind(dlqName, dlqName, ReviewDLX, false, nil); err != nil {
		slog.Warn("Failed binding dead-letter queue to DLX", "dlq", dlqName, "exchange", ReviewDLX, "error", err)
	}
}

func declareTTLRetryQueueLocked(ch *amqp.Channel, retryQueueName, targetQueue string, ttlMs int64) error {
	args := amqp.Table{
		"x-message-ttl":             ttlMs,
		"x-dead-letter-exchange":    "",
		"x-dead-letter-routing-key": targetQueue,
	}
	_, err := ch.QueueDeclare(
		retryQueueName,
		true,  // durable
		false, // delete when unused
		false, // exclusive
		false, // no-wait
		args,
	)
	return err
}

func declareDurableQueueWithDLX(ch *amqp.Channel, queueName string) {
	args := amqp.Table{
		"x-dead-letter-exchange":    ReviewDLX,
		"x-dead-letter-routing-key": queueName + ".dlq",
	}
	if _, err := ch.QueueDeclare(
		queueName,
		true,  // durable
		false, // delete when unused
		false, // exclusive
		false, // no-wait
		args,
	); err != nil {
		_, _ = ch.QueueDeclare(
			queueName,
			true,
			false,
			false,
			false,
			nil,
		)
	}
	declareDLQBinding(ch, queueName)
}

func (b *Broker) publishAndConfirmLocked(ctx context.Context, exchange, routingKey string, mandatory bool, msg amqp.Publishing) error {
	// Drain any stale asynchronous notifications before issuing this synchronous confirm-scoped publish.
	for {
		select {
		case <-b.returnCh:
		default:
			goto drainedReturns
		}
	}
drainedReturns:
	for {
		select {
		case <-b.confirmCh:
		default:
			goto drainedConfirms
		}
	}
drainedConfirms:

	if err := b.channel.PublishWithContext(ctx, exchange, routingKey, mandatory, false, msg); err != nil {
		return err
	}
	if b.confirmCh == nil {
		return nil
	}

	waitCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}

	var returned *amqp.Return
	for {
		select {
		case ret, ok := <-b.returnCh:
			if ok {
				retCopy := ret
				returned = &retCopy
			}
		case conf, ok := <-b.confirmCh:
			if !ok {
				return fmt.Errorf("amqp confirm channel closed while publishing (exchange=%q routing_key=%q)", exchange, routingKey)
			}
			// Check non-blockingly for an in-flight return queued just ahead of ack.
			if returned == nil {
				select {
				case ret, ok := <-b.returnCh:
					if ok {
						retCopy := ret
						returned = &retCopy
					}
				default:
				}
			}
			if returned != nil {
				return fmt.Errorf("amqp message returned unroutable (code=%d text=%q exchange=%q routing_key=%q)",
					returned.ReplyCode, returned.ReplyText, returned.Exchange, returned.RoutingKey)
			}
			if !conf.Ack {
				return fmt.Errorf("amqp broker nacked publish (exchange=%q routing_key=%q)", exchange, routingKey)
			}
			return nil
		case <-waitCtx.Done():
			return fmt.Errorf("amqp publish confirmation timed out (exchange=%q routing_key=%q): %w", exchange, routingKey, waitCtx.Err())
		}
	}
}

// ═══════════════════════════════════════════════════════════════
// 3. PRODUCER WITH PRIORITY (SLA-based publishing & thread serialization)
// ═══════════════════════════════════════════════════════════════

// PublishWithPriority sends a task payload with a priority (0-10) for SLA-based tier routing.
func (b *Broker) PublishWithPriority(ctx context.Context, queueName string, payload []byte, priority uint8) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if err := b.ensurePublishChannelLocked(); err != nil {
		return err
	}

	return b.publishAndConfirmLocked(
		ctx,
		"",        // default exchange
		queueName, // routing key
		true,      // mandatory
		amqp.Publishing{
			DeliveryMode: amqp.Persistent,
			ContentType:  "application/json",
			Priority:     priority,
			Timestamp:    time.Now().UTC(),
			Body:         payload,
		},
	)
}

// Publish sends a task payload to the specified routing queue safely with thread serialization.
func (b *Broker) Publish(ctx context.Context, queueName string, payload []byte) error {
	return b.PublishWithPriority(ctx, queueName, payload, 0)
}

// ═══════════════════════════════════════════════════════════════
// 4. DELAYED MESSAGE EXCHANGE (Exponential backoff & delayed retry routing)
// ═══════════════════════════════════════════════════════════════

// PublishDelayed publishes a message with delayed delivery via x-delayed-message
// when available, or via bounded-TTL retry queues routing back to routingKey.
func (b *Broker) PublishDelayed(ctx context.Context, routingKey string, payload []byte, delayMs int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if err := b.ensurePublishChannelLocked(); err != nil {
		return err
	}

	if delayMs < 0 {
		delayMs = 0
	}

	if b.delayedPluginActive {
		return b.publishAndConfirmLocked(
			ctx,
			DelayedExchange,
			routingKey,
			true,
			amqp.Publishing{
				Headers:      amqp.Table{"x-delay": delayMs},
				DeliveryMode: amqp.Persistent,
				ContentType:  "application/json",
				Timestamp:    time.Now().UTC(),
				Body:         payload,
			},
		)
	}

	retryQueue, bucketTTL := SelectRetryQueue(routingKey, delayMs)
	if err := declareTTLRetryQueueLocked(b.channel, retryQueue, routingKey, bucketTTL); err != nil {
		return fmt.Errorf("declare ttl retry queue %s: %w", retryQueue, err)
	}
	pub := amqp.Publishing{
		DeliveryMode: amqp.Persistent,
		ContentType:  "application/json",
		Timestamp:    time.Now().UTC(),
		Body:         payload,
	}
	if delayMs > 0 && delayMs < bucketTTL {
		pub.Expiration = strconv.FormatInt(delayMs, 10)
	}
	return b.publishAndConfirmLocked(ctx, "", retryQueue, true, pub)
}

// ═══════════════════════════════════════════════════════════════
// 5. DEDICATED CONSUMER & TEARDOWN (Prefetch QoS, manual ack & graceful shutdown)
// ═══════════════════════════════════════════════════════════════

// Consume subscribes to the review task quorum queue with a dedicated AMQP channel to avoid channel contention.
func (b *Broker) Consume(queueName string, prefetchCount int) (<-chan amqp.Delivery, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.conn == nil || b.conn.IsClosed() {
		if b.isClosing {
			return nil, fmt.Errorf("broker is closing")
		}
		if err := b.connectLocked(); err != nil {
			return nil, fmt.Errorf("broker connection is closed: %w", err)
		}
	}

	// Open a dedicated channel for this consumer so it does not collide with concurrent publishes
	consumerCh, err := b.conn.Channel()
	if err != nil {
		return nil, fmt.Errorf("failed opening dedicated consumer channel: %w", err)
	}

	if err := consumerCh.Qos(prefetchCount, 0, false); err != nil {
		_ = consumerCh.Close()
		return nil, fmt.Errorf("failed setting qos prefetch: %w", err)
	}

	return consumerCh.Consume(
		queueName,
		"scandrix-worker",
		false, // auto-ack disabled for at-least-once reliability
		false, // exclusive
		false, // no-local
		false, // no-wait
		nil,
	)
}

// IsConnected reports whether the broker currently holds an open, active connection and channel.
func (b *Broker) IsConnected() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.conn != nil && !b.conn.IsClosed() && b.channel != nil && !b.channel.IsClosed() && !b.isClosing
}

// AMQPConnection returns the active underlying RabbitMQ connection (or nil if disconnected).
func (b *Broker) AMQPConnection() *amqp.Connection {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.conn == nil || b.conn.IsClosed() || b.isClosing {
		return nil
	}
	return b.conn
}

// PublishExchange declares a durable topic exchange if needed and publishes a message by routing key.
func (b *Broker) PublishExchange(ctx context.Context, exchange, routingKey string, payload []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if err := b.ensurePublishChannelLocked(); err != nil {
		return err
	}

	if err := b.channel.ExchangeDeclare(exchange, "topic", true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare exchange %s: %w", exchange, err)
	}

	return b.publishAndConfirmLocked(
		ctx,
		exchange,
		routingKey,
		false,
		amqp.Publishing{
			DeliveryMode: amqp.Persistent,
			ContentType:  "application/json",
			Timestamp:    time.Now().UTC(),
			Body:         payload,
		},
	)
}

// Close cleanly shuts down RabbitMQ connections.
func (b *Broker) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.isClosing = true

	if b.channel != nil {
		_ = b.channel.Close()
	}
	if b.conn != nil {
		_ = b.conn.Close()
	}
	slog.Info("RabbitMQ broker disconnected gracefully")
}
