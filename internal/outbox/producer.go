// internal/outbox/producer.go
package outbox

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/db"
)

const WakeupChannel = "scx:outbox:wakeup"

type EventInput struct {
	TenantID   uuid.UUID
	Provider   string
	DeliveryID string
	RoutingKey string
	Headers    map[string]string
	Payload    []byte
}

type Producer struct {
	pool            *pgxpool.Pool
	rdb             redis.UniversalClient
	wakeupMu        sync.Mutex
	lastWakeup      time.Time
	trailingPending bool
}

func NewProducer(pool *pgxpool.Pool, rdb redis.UniversalClient) *Producer {
	return &Producer{
		pool: pool,
		rdb:  rdb,
	}
}

// Enqueue persists the webhook inside the tenant's RLS transaction (idempotent on delivery_id)
// and triggers a coalesced, non-blocking Redis Pub/Sub wake-up signal.
func (p *Producer) Enqueue(ctx context.Context, in EventInput) (inserted bool, err error) {
	headersBytes, err := json.Marshal(in.Headers)
	if err != nil {
		return false, fmt.Errorf("outbox: marshal headers: %w", err)
	}

	inserted, err = db.WithTenantTx(ctx, p.pool, in.TenantID, func(tx pgx.Tx) (bool, error) {
		tag, execErr := tx.Exec(ctx, `
			INSERT INTO public.outbox_events (
				tenant_id, provider, delivery_id, routing_key, headers_json, payload
			) VALUES ($1, $2, $3, $4, $5::jsonb, $6)
			ON CONFLICT (provider, delivery_id) DO NOTHING
		`, in.TenantID, in.Provider, in.DeliveryID, in.RoutingKey, string(headersBytes), in.Payload)
		if execErr != nil {
			return false, fmt.Errorf("outbox: insert event: %w", execErr)
		}
		return tag.RowsAffected() > 0, nil
	})
	if err != nil {
		return false, err
	}

	if inserted {
		p.notifyWorkersNonBlocking()
	}
	return inserted, nil
}

const wakeupThrottleWindow = 25 * time.Millisecond

// notifyWorkersNonBlocking coalesces wake-up signals so a 5,000 req/s webhook burst
// emits at most one Redis PUBLISH every 25ms per webhook node, while scheduling a
// trailing wakeup whenever events arrive inside the cooldown so tail events are never stranded.
func (p *Producer) notifyWorkersNonBlocking() {
	if p.rdb == nil {
		return
	}

	p.wakeupMu.Lock()
	elapsed := time.Since(p.lastWakeup)
	if elapsed >= wakeupThrottleWindow {
		p.lastWakeup = time.Now()
		p.trailingPending = false
		p.wakeupMu.Unlock()
		go p.publishWakeupSync()
		return
	}
	if !p.trailingPending {
		p.trailingPending = true
		delay := wakeupThrottleWindow - elapsed
		if delay < time.Millisecond {
			delay = time.Millisecond
		}
		p.wakeupMu.Unlock()
		time.AfterFunc(delay, func() {
			p.wakeupMu.Lock()
			p.lastWakeup = time.Now()
			p.trailingPending = false
			p.wakeupMu.Unlock()
			p.publishWakeupSync()
		})
		return
	}
	p.wakeupMu.Unlock()
}

func (p *Producer) publishWakeupSync() {
	pubCtx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	_ = p.rdb.Publish(pubCtx, WakeupChannel, "1").Err()
}
