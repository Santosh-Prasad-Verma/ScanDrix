package failover

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/scandrix/backend/internal/queue"
)

// ErrAllProvidersFailed indicates every remote tier failed (or none were configured)
// so callers should fall back to PostgreSQL in-process execution instead of losing work.
var ErrAllProvidersFailed = errors.New("all queue providers failed or unavailable")

// Provider represents a single ordered queue transport tier.
type Provider interface {
	Name() string
	Publish(ctx context.Context, env Envelope) error
}

// EnvelopeHandler processes a decoded Envelope on any fallback consumer/receiver.
type EnvelopeHandler func(ctx context.Context, env Envelope) error

// TierStatus snapshots the runtime health of a queue provider tier.
type TierStatus struct {
	Name          string    `json:"name"`
	Healthy       bool      `json:"healthy"`
	CooldownUntil time.Time `json:"cooldown_until,omitempty"`
	LastError     string    `json:"last_error,omitempty"`
}

// RouterConfig configures the ordered multi-provider queue failover chain.
type RouterConfig struct {
	PrimaryAMQPURL       string
	PrimaryBroker        *queue.Broker
	FallbackAMQPURL      string
	FallbackBroker       *queue.Broker
	SQS                  SQSConfig
	Cloudflare           CloudflareConfig
	QStash               QStashConfig
	FailureCooldown      time.Duration
	Logger               *slog.Logger
	ExtraProviders       []Provider // Optional custom test/extension providers appended after built-ins
	OverrideProviders    []Provider // Optional explicit ordered slice (primarily for deterministic unit tests)
}

type providerSlot struct {
	provider      Provider
	cooldownUntil time.Time
	lastError     string
}

// Router publishes envelopes across configured queue transports in strict priority order:
//  1. rabbitmq_primary   (CloudAMQP / primary AMQP)
//  2. rabbitmq_fallback  (Self-hosted RabbitMQ in Docker)
//  3. aws_sqs_fifo       (AWS SQS FIFO)
//  4. cloudflare_queues  (Cloudflare Queues REST API)
//  5. upstash_qstash     (Upstash QStash HTTP push)
type Router struct {
	mu       sync.Mutex
	slots    []*providerSlot
	cooldown time.Duration
	nowFn    func() time.Time
	logger   *slog.Logger

	primaryAMQP  *AMQPProvider
	fallbackAMQP *AMQPProvider
	sqsProv      *SQSProvider
	cfProv       *CloudflareProvider
	qstashProv   *QStashProvider
}

// NewRouter builds an ordered failover Router from configuration.
func NewRouter(cfg RouterConfig) *Router {
	cooldown := cfg.FailureCooldown
	if cooldown <= 0 {
		cooldown = 30 * time.Second
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	r := &Router{
		cooldown: cooldown,
		nowFn:    time.Now,
		logger:   logger,
	}

	if len(cfg.OverrideProviders) > 0 {
		for _, p := range cfg.OverrideProviders {
			if p != nil {
				r.slots = append(r.slots, &providerSlot{provider: p})
			}
		}
		return r
	}

	primaryURL := strings.TrimSpace(cfg.PrimaryAMQPURL)
	if primaryURL != "" || cfg.PrimaryBroker != nil {
		r.primaryAMQP = NewAMQPProvider("rabbitmq_primary", primaryURL, cfg.PrimaryBroker)
		r.slots = append(r.slots, &providerSlot{provider: r.primaryAMQP})
	}

	fallbackURL := strings.TrimSpace(cfg.FallbackAMQPURL)
	if (fallbackURL != "" && fallbackURL != primaryURL) || cfg.FallbackBroker != nil {
		r.fallbackAMQP = NewAMQPProvider("rabbitmq_fallback", fallbackURL, cfg.FallbackBroker)
		r.slots = append(r.slots, &providerSlot{provider: r.fallbackAMQP})
	}

	if sqs := NewSQSProvider(cfg.SQS); sqs != nil {
		r.sqsProv = sqs
		r.slots = append(r.slots, &providerSlot{provider: sqs})
	}

	if cf := NewCloudflareProvider(cfg.Cloudflare); cf != nil {
		r.cfProv = cf
		r.slots = append(r.slots, &providerSlot{provider: cf})
	}

	if qs := NewQStashProvider(cfg.QStash); qs != nil {
		r.qstashProv = qs
		r.slots = append(r.slots, &providerSlot{provider: qs})
	}

	for _, extra := range cfg.ExtraProviders {
		if extra != nil {
			r.slots = append(r.slots, &providerSlot{provider: extra})
		}
	}
	return r
}

// PrimaryAMQP returns the primary AMQP provider if configured.
func (r *Router) PrimaryAMQP() *AMQPProvider {
	if r == nil {
		return nil
	}
	return r.primaryAMQP
}

// FallbackAMQP returns the self-hosted RabbitMQ AMQP fallback provider if configured.
func (r *Router) FallbackAMQP() *AMQPProvider {
	if r == nil {
		return nil
	}
	return r.fallbackAMQP
}

// SQSProvider returns the AWS SQS FIFO provider if configured.
func (r *Router) SQSProvider() *SQSProvider {
	if r == nil {
		return nil
	}
	return r.sqsProv
}

// CloudflareProvider returns the Cloudflare Queues provider if configured.
func (r *CloudflareProvider) ClientNonNil() bool {
	return r != nil && r.client != nil
}

// Cloudflare returns the Cloudflare Queues provider if configured.
func (r *Router) Cloudflare() *CloudflareProvider {
	if r == nil {
		return nil
	}
	return r.cfProv
}

// QStash returns the Upstash QStash provider if configured.
func (r *Router) QStash() *QStashProvider {
	if r == nil {
		return nil
	}
	return r.qstashProv
}

// HasAnyAMQPConnected reports whether either Primary or Fallback AMQP currently holds an active connection.
func (r *Router) HasAnyAMQPConnected() bool {
	if r == nil {
		return false
	}
	for _, p := range []*AMQPProvider{r.primaryAMQP, r.fallbackAMQP} {
		if p != nil {
			if b, err := p.Broker(false); err == nil && b != nil && b.IsConnected() {
				return true
			}
		}
	}
	return false
}

// HasAnyRemoteTier reports whether at least one remote queue transport is configured.
func (r *Router) HasAnyRemoteTier() bool {
	return r != nil && len(r.slots) > 0
}

// ActiveAMQPBroker returns the first currently connected AMQP broker (primary before fallback).
func (r *Router) ActiveAMQPBroker() *queue.Broker {
	if r == nil {
		return nil
	}
	for _, p := range []*AMQPProvider{r.primaryAMQP, r.fallbackAMQP} {
		if p != nil {
			if b, err := p.Broker(false); err == nil && b != nil && b.IsConnected() {
				return b
			}
		}
	}
	return nil
}

// TierStatuses snapshots every configured queue tier's current circuit/cooldown status.
func (r *Router) TierStatuses() []TierStatus {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.nowFn()
	out := make([]TierStatus, 0, len(r.slots))
	for _, s := range r.slots {
		healthy := s.cooldownUntil.IsZero() || !now.Before(s.cooldownUntil)
		out = append(out, TierStatus{
			Name:          s.provider.Name(),
			Healthy:       healthy,
			CooldownUntil: s.cooldownUntil,
			LastError:     s.lastError,
		})
	}
	return out
}

// Publish dispatches env across configured providers in strict priority order,
// skipping providers currently inside their failure cooldown window unless all are in cooldown.
// Returns the winning provider name on success, or ErrAllProvidersFailed when every remote tier fails.
func (r *Router) Publish(ctx context.Context, env Envelope, excludeTiers ...string) (string, error) {
	if r == nil || len(r.slots) == 0 {
		return "", ErrAllProvidersFailed
	}

	excluded := make(map[string]bool, len(excludeTiers))
	for _, name := range excludeTiers {
		excluded[name] = true
	}

	candidates := r.orderedCandidates(excluded)
	if len(candidates) == 0 {
		return "", ErrAllProvidersFailed
	}

	var errs []string
	for idx, slot := range candidates {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		err := slot.provider.Publish(ctx, env)
		if err == nil {
			r.markSuccess(slot)
			if idx > 0 {
				r.logger.Info("Queue failover succeeded via fallback tier",
					"tier", slot.provider.Name(),
					"topic", env.Topic,
					"envelope_id", env.ID,
				)
			}
			return slot.provider.Name(), nil
		}

		r.markFailure(slot, err)
		r.logger.Warn("Queue tier publish failed; advancing to next fallback tier",
			"failed_tier", slot.provider.Name(),
			"topic", env.Topic,
			"envelope_id", env.ID,
			"error", err,
		)
		errs = append(errs, fmt.Sprintf("%s: %v", slot.provider.Name(), err))
	}

	return "", fmt.Errorf("%w (%s)", ErrAllProvidersFailed, strings.Join(errs, "; "))
}

// PublishWithPriority publishes to a named queue (review/billing/lifecycle) with priority routing across all tiers.
func (r *Router) PublishWithPriority(ctx context.Context, queueName string, payload []byte, priority uint8, workspaceID string) (string, error) {
	env := Wrap(queueName, "", queueName, priority, workspaceID, 0, payload)
	return r.Publish(ctx, env)
}

// PublishDelayed publishes a delayed retry message across tiers (AMQP delayed exchange -> fallback AMQP -> SQS -> CF -> QStash).
func (r *Router) PublishDelayed(ctx context.Context, routingKey string, payload []byte, delayMs int64, workspaceID string) (string, error) {
	env := Wrap(routingKey, "", routingKey, 0, workspaceID, delayMs, payload)
	return r.Publish(ctx, env)
}

// PublishExchange publishes a topic-exchange notification/event across all tiers.
func (r *Router) PublishExchange(ctx context.Context, exchange, routingKey string, payload []byte, workspaceID string) (string, error) {
	topic := routingKey
	if topic == "" {
		topic = exchange
	}
	env := Wrap(topic, exchange, routingKey, 0, workspaceID, 0, payload)
	return r.Publish(ctx, env)
}

func (r *Router) orderedCandidates(excluded map[string]bool) []*providerSlot {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.nowFn()
	ready := make([]*providerSlot, 0, len(r.slots))
	cooldown := make([]*providerSlot, 0, len(r.slots))

	for _, slot := range r.slots {
		if excluded[slot.provider.Name()] {
			continue
		}
		if slot.cooldownUntil.IsZero() || !now.Before(slot.cooldownUntil) {
			ready = append(ready, slot)
		} else {
			cooldown = append(cooldown, slot)
		}
	}

	if len(ready) == 0 {
		// All tiers recently failed: probe again in original strict order rather than giving up prematurely.
		return cooldown
	}
	return ready
}

func (r *Router) markSuccess(slot *providerSlot) {
	r.mu.Lock()
	defer r.mu.Unlock()
	slot.cooldownUntil = time.Time{}
	slot.lastError = ""
}

func (r *Router) markFailure(slot *providerSlot, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	slot.cooldownUntil = r.nowFn().Add(r.cooldown)
	if err != nil {
		slot.lastError = err.Error()
	}
}

// Close closes any active AMQP brokers managed by the Router.
func (r *Router) Close() {
	if r == nil {
		return
	}
	if r.primaryAMQP != nil {
		r.primaryAMQP.Close()
	}
	if r.fallbackAMQP != nil {
		r.fallbackAMQP.Close()
	}
}
