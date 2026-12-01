// internal/outbox/relay.go
package outbox

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

// BrokerPublisher abstracts RabbitMQ pipelined publishing with Publisher Confirms
// so the relay can be tested deterministically with or without a live AMQP broker.
type BrokerPublisher interface {
	PublishBatchWithConfirm(ctx context.Context, exchange string, events []OutboxRecord) ([]bool, error)
}

type OutboxRecord struct {
	ID          uuid.UUID
	TenantID    uuid.UUID
	Provider    string
	DeliveryID  string
	RoutingKey  string
	Headers     map[string]string
	Payload     []byte
	Attempts    int16
	MaxAttempts int16
}

type RelayConfig struct {
	ExchangeName   string
	BatchSize      int
	MinIdleBackoff time.Duration // Default: 500ms
	MaxIdleBackoff time.Duration // Default: 30s (only 2 queries/min when completely idle!)
	BatchTimeout   time.Duration // Default: 5s hard cap per DB + AMQP batch transaction
}

func DefaultRelayConfig() RelayConfig {
	return RelayConfig{
		ExchangeName:   "scandrix.events.quorum",
		BatchSize:      100,
		MinIdleBackoff: 500 * time.Millisecond,
		MaxIdleBackoff: 30 * time.Second,
		BatchTimeout:   5 * time.Second,
	}
}

type Relay struct {
	pool      *pgxpool.Pool
	rdb       redis.UniversalClient
	publisher BrokerPublisher
	cfg       RelayConfig
	log       *slog.Logger
	wakeCh    chan struct{}
}

func NewRelay(
	pool *pgxpool.Pool,
	rdb redis.UniversalClient,
	publisher BrokerPublisher,
	cfg RelayConfig,
	log *slog.Logger,
) *Relay {
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 100
	}
	if cfg.MinIdleBackoff <= 0 {
		cfg.MinIdleBackoff = 500 * time.Millisecond
	}
	if cfg.MaxIdleBackoff <= 0 {
		cfg.MaxIdleBackoff = 30 * time.Second
	}
	if cfg.BatchTimeout <= 0 {
		cfg.BatchTimeout = 5 * time.Second
	}
	if log == nil {
		log = slog.Default()
	}
	return &Relay{
		pool:      pool,
		rdb:       rdb,
		publisher: publisher,
		cfg:       cfg,
		log:       log,
		wakeCh:    make(chan struct{}, 1), // Buffered size 1 coalesces concurrent signals
	}
}

// TriggerWakeup manually nudges the relay loop (useful in tests or local hooks).
func (r *Relay) TriggerWakeup() {
	select {
	case r.wakeCh <- struct{}{}:
	default:
	}
}

// Run starts the Redis Pub/Sub subscriber and the adaptive outbox drain loop.
func (r *Relay) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	if r.rdb != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.subscribeRedisWakeup(ctx)
		}()
	}

	currentBackoff := r.cfg.MinIdleBackoff
	timer := time.NewTimer(10 * time.Millisecond) // Immediate initial check on boot
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			return ctx.Err()

		case <-r.wakeCh:
			// Instant wake-up via Redis Pub/Sub: reset backoff to minimum immediately
			currentBackoff = r.cfg.MinIdleBackoff
			r.drainUntilEmpty(ctx, &currentBackoff)
			resetTimerWithJitter(timer, currentBackoff)

		case <-timer.C:
			r.drainUntilEmpty(ctx, &currentBackoff)
			resetTimerWithJitter(timer, currentBackoff)
		}
	}
}

// drainUntilEmpty keeps draining back-to-back batches with 0ms sleep while there is work,
// and increases currentBackoff exponentially only when the outbox table is empty.
func (r *Relay) drainUntilEmpty(ctx context.Context, currentBackoff *time.Duration) {
	for ctx.Err() == nil {
		processedCount, err := r.ProcessNextBatch(ctx)
		if err != nil {
			r.log.Error("outbox relay batch error", "err", err)
			*currentBackoff = minDuration(*currentBackoff*2, r.cfg.MaxIdleBackoff)
			return
		}

		// Full batch returned -> more rows likely waiting; loop immediately with 0ms sleep!
		if processedCount >= r.cfg.BatchSize {
			*currentBackoff = r.cfg.MinIdleBackoff
			continue
		}

		// Partial batch returned -> backlog is now drained; reset backoff to MinIdleBackoff
		if processedCount > 0 {
			*currentBackoff = r.cfg.MinIdleBackoff
			return
		}

		// 0 rows returned -> table is completely empty; step up exponential backoff toward 30s
		*currentBackoff = minDuration(*currentBackoff*2, r.cfg.MaxIdleBackoff)
		return
	}
}

// ProcessNextBatch executes a single bounded Supavisor transaction using FOR UPDATE SKIP LOCKED,
// pipelines AMQP Publisher Confirms, deletes confirmed rows, and schedules retries for any NACKs.
func (r *Relay) ProcessNextBatch(parentCtx context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(parentCtx, r.cfg.BatchTimeout)
	defer cancel()

	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return 0, fmt.Errorf("outbox: begin tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	// Activate cross-tenant outbox relay RLS policy strictly for this transaction
	if _, err := tx.Exec(ctx, `SELECT set_config('app.outbox_relay_mode', 'true', true)`); err != nil {
		return 0, fmt.Errorf("outbox: set relay mode config: %w", err)
	}

	rows, err := tx.Query(ctx, `
		SELECT id,
		       COALESCE(tenant_id, '00000000-0000-0000-0000-000000000000'::uuid),
		       COALESCE(provider, ''),
		       COALESCE(delivery_id, ''),
		       COALESCE(routing_key, ''),
		       COALESCE(headers_json, '{}'::jsonb),
		       COALESCE(payload, ''::bytea),
		       COALESCE(attempts, 0),
		       COALESCE(max_attempts, 10)
		FROM public.outbox_events
		WHERE dead_lettered_at IS NULL
		  AND next_attempt_at <= NOW()
		  AND provider IS NOT NULL
		  AND routing_key IS NOT NULL
		ORDER BY next_attempt_at ASC, id ASC
		LIMIT $1
		FOR UPDATE SKIP LOCKED
	`, r.cfg.BatchSize)
	if err != nil {
		return 0, fmt.Errorf("outbox: select skip locked: %w", err)
	}

	events := make([]OutboxRecord, 0, r.cfg.BatchSize)
	for rows.Next() {
		var rec OutboxRecord
		var rawHeaders []byte
		if err := rows.Scan(
			&rec.ID, &rec.TenantID, &rec.Provider, &rec.DeliveryID,
			&rec.RoutingKey, &rawHeaders, &rec.Payload, &rec.Attempts, &rec.MaxAttempts,
		); err != nil {
			rows.Close()
			return 0, fmt.Errorf("outbox: scan row: %w", err)
		}
		if len(rawHeaders) > 0 {
			_ = json.Unmarshal(rawHeaders, &rec.Headers)
		}
		events = append(events, rec)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("outbox: rows err: %w", err)
	}
	rows.Close()

	// Fast exit when empty: Rollback/Release connection immediately (0 writes, 0 dead tuples)
	if len(events) == 0 {
		return 0, nil
	}

	// Pipeline publish to RabbitMQ and wait for Publisher Confirms
	ackedFlags, pubErr := r.publisher.PublishBatchWithConfirm(ctx, r.cfg.ExchangeName, events)
	if pubErr != nil && len(ackedFlags) == 0 {
		// Entire broker connection failed; record attempt backoff on all fetched rows
		ackedFlags = make([]bool, len(events))
	}

	var confirmedIDs []string
	var failedEvents []OutboxRecord

	for i, ev := range events {
		if i < len(ackedFlags) && ackedFlags[i] {
			confirmedIDs = append(confirmedIDs, ev.ID.String())
		} else {
			failedEvents = append(failedEvents, ev)
		}
	}

	// 1. Delete confirmed events in a single array operation so outbox_events stays near 0 rows
	if len(confirmedIDs) > 0 {
		if _, err := tx.Exec(ctx, `
			DELETE FROM public.outbox_events
			WHERE id = ANY($1::uuid[])
		`, confirmedIDs); err != nil {
			return 0, fmt.Errorf("outbox: delete confirmed ids: %w", err)
		}
	}

	// 2. Update retry backoff or dead-letter any NACKed/failed messages
	if len(failedEvents) > 0 {
		errMsg := "broker nack or confirm timeout"
		if pubErr != nil {
			errMsg = pubErr.Error()
		}
		for _, fev := range failedEvents {
			nextAttempt := fev.Attempts + 1
			if nextAttempt >= fev.MaxAttempts {
				_, err = tx.Exec(ctx, `
					UPDATE public.outbox_events
					SET attempts = $2,
					    dead_lettered_at = NOW(),
					    last_error = $3
					WHERE id = $1
				`, fev.ID, nextAttempt, errMsg)
			} else {
				// Exponential retry backoff: 2^attempts seconds (2s, 4s, 8s, 16s...)
				backoffSecs := 1 << min(int(nextAttempt), 10)
				_, err = tx.Exec(ctx, `
					UPDATE public.outbox_events
					SET attempts = $2,
					    next_attempt_at = NOW() + ($3 * INTERVAL '1 second'),
					    last_error = $4
					WHERE id = $1
				`, fev.ID, nextAttempt, backoffSecs, errMsg)
			}
			if err != nil {
				return 0, fmt.Errorf("outbox: update failed event %s: %w", fev.ID, err)
			}
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("outbox: commit batch: %w", err)
	}

	return len(events), nil
}

// subscribeRedisWakeup listens to Redis Pub/Sub with automatic reconnect backoff.
func (r *Relay) subscribeRedisWakeup(ctx context.Context) {
	for ctx.Err() == nil {
		pubsub := r.rdb.Subscribe(ctx, WakeupChannel)
		ch := pubsub.Channel()

	receiveLoop:
		for {
			select {
			case <-ctx.Done():
				_ = pubsub.Close()
				return
			case msg, ok := <-ch:
				if !ok || msg == nil {
					break receiveLoop
				}
				r.TriggerWakeup()
			}
		}
		_ = pubsub.Close()

		// Wait briefly before reconnecting if Redis restarts
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// resetTimerWithJitter adds ±20% random jitter so multiple worker containers
// never poll Supabase at the exact same millisecond.
func resetTimerWithJitter(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	jitterFactor := 0.8 + rand.Float64()*0.4 // [0.8, 1.2)
	jittered := time.Duration(float64(d) * jitterFactor)
	t.Reset(jittered)
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
