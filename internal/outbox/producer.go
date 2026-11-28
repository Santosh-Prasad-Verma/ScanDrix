// internal/outbox/producer.go
package outbox

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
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
	pool           *pgxpool.Pool
	rdb            redis.UniversalClient
	lastWakeupNano atomic.Int64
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

// notifyWorkersNonBlocking coalesces wake-up signals so a 5,000 req/s webhook burst
// emits at most one Redis PUBLISH every 25ms per webhook node.
func (p *Producer) notifyWorkersNonBlocking() {
	if p.rdb == nil {
		return
	}
	now := time.Now().UnixNano()
	last := p.lastWakeupNano.Load()
	if now-last < int64(25*time.Millisecond) {
		return
	}
	if !p.lastWakeupNano.CompareAndSwap(last, now) {
		return
	}

	go func() {
		pubCtx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		_ = p.rdb.Publish(pubCtx, WakeupChannel, "1").Err()
	}()
}
