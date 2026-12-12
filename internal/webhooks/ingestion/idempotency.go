package ingestion

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/telemetry"
	"github.com/scandrix/backend/pkg/models"
)

const (
	defaultReplayRedisTTL = 48 * time.Hour
	defaultReplayDBTTL    = 7 * 24 * time.Hour
	replayKeyPrefix       = "scx:webhook:dedup:"
)

// ReplayStore abstracts durable webhook idempotency key persistence (PostgreSQL RLS backend).
type ReplayStore interface {
	ClaimDeliveryKey(ctx context.Context, rec ReplayKeyRecord) (claimed bool, err error)
	PurgeExpiredDeliveryKeys(ctx context.Context, batchSize int) (int64, error)
}

// ReplayKeyRecord captures metadata for one deduplicated inbound webhook delivery.
type ReplayKeyRecord struct {
	Provider      string
	DeliveryID    string
	WorkspaceID   uuid.UUID
	EventType     string
	PayloadSHA256 string
	ExpiresAt     time.Time
}

// ReplayGuard provides two-tier high-throughput webhook deduplication:
// 1. Sub-millisecond Redis SET NX PX across ingress pods (48h TTL).
// 2. Durable PostgreSQL ON CONFLICT DO NOTHING in public.webhook_idempotency_keys (7d TTL).
type ReplayGuard struct {
	rdb      redis.UniversalClient
	store    ReplayStore
	redisTTL time.Duration
	dbTTL    time.Duration
}

// NewReplayGuard constructs a hybrid Redis + Postgres webhook replay guard.
func NewReplayGuard(rdb redis.UniversalClient, store ReplayStore) *ReplayGuard {
	return &ReplayGuard{
		rdb:      rdb,
		store:    store,
		redisTTL: defaultReplayRedisTTL,
		dbTTL:    defaultReplayDBTTL,
	}
}

// Claim checks whether (provider, deliveryID) is unseen and claims it atomically.
// Returns (claimed=true, nil) when first seen; (claimed=false, nil) on replay/duplicate.
func (g *ReplayGuard) Claim(
	ctx context.Context,
	provider models.SCMProvider,
	deliveryID string,
	eventType string,
	wsID uuid.UUID,
	body []byte,
) (bool, error) {
	if g == nil {
		return true, nil
	}
	if g.CheckRedisFastPath(ctx, provider, deliveryID) {
		return false, nil
	}
	claimed, err := g.ClaimDurable(ctx, provider, deliveryID, eventType, wsID, body)
	if err != nil {
		g.ReleaseRedisFastPath(ctx, provider, deliveryID)
		return false, err
	}
	return claimed, nil
}

// CheckRedisFastPath performs the sub-millisecond cross-pod Redis SET NX deduplication check
// before any database lookup runs, absorbing replay storms with zero Postgres load.
// Returns true ONLY when the delivery was definitely already seen.
func (g *ReplayGuard) CheckRedisFastPath(ctx context.Context, provider models.SCMProvider, deliveryID string) bool {
	if g == nil || g.rdb == nil {
		return false
	}
	cleanProv := strings.ToLower(strings.TrimSpace(string(provider)))
	cleanID := strings.TrimSpace(deliveryID)
	if cleanProv == "" || cleanID == "" {
		return false
	}
	cacheKey := replayKeyPrefix + cleanProv + ":" + cleanID
	ok, err := g.rdb.SetNX(ctx, cacheKey, "1", g.redisTTL).Result()
	if err != nil {
		slog.Warn("Webhook replay Redis SetNX error; falling back to PostgreSQL ledger",
			"provider", cleanProv, "delivery_id", cleanID, "error", err)
		return false
	}
	if !ok {
		telemetry.GetMetrics().RecordWebhookReplayDuplicate(cleanProv)
		return true
	}
	return false
}

// ReleaseRedisFastPath clears a fast-path key when downstream durable persistence
// fails so an SCM provider retry is not mistakenly dropped as a duplicate.
func (g *ReplayGuard) ReleaseRedisFastPath(ctx context.Context, provider models.SCMProvider, deliveryID string) {
	if g == nil || g.rdb == nil {
		return
	}
	cleanProv := strings.ToLower(strings.TrimSpace(string(provider)))
	cleanID := strings.TrimSpace(deliveryID)
	if cleanProv == "" || cleanID == "" {
		return
	}
	cacheKey := replayKeyPrefix + cleanProv + ":" + cleanID
	_ = g.rdb.Del(ctx, cacheKey).Err()
}

// ClaimDurable records the delivery key in PostgreSQL under RLS so replays remain
// blocked across Redis restarts or key evictions.
func (g *ReplayGuard) ClaimDurable(
	ctx context.Context,
	provider models.SCMProvider,
	deliveryID string,
	eventType string,
	wsID uuid.UUID,
	body []byte,
) (bool, error) {
	if g == nil || g.store == nil {
		return true, nil
	}
	cleanProv := strings.ToLower(strings.TrimSpace(string(provider)))
	cleanID := strings.TrimSpace(deliveryID)
	if cleanProv == "" || cleanID == "" {
		return true, nil
	}
	sum := sha256.Sum256(body)
	rec := ReplayKeyRecord{
		Provider:      cleanProv,
		DeliveryID:    cleanID,
		WorkspaceID:   wsID,
		EventType:     strings.TrimSpace(eventType),
		PayloadSHA256: hex.EncodeToString(sum[:]),
		ExpiresAt:     time.Now().UTC().Add(g.dbTTL),
	}
	claimed, err := g.store.ClaimDeliveryKey(ctx, rec)
	if err != nil {
		return false, fmt.Errorf("durable webhook replay claim failed (%s/%s): %w", cleanProv, cleanID, err)
	}
	if !claimed {
		telemetry.GetMetrics().RecordWebhookReplayDuplicate(cleanProv)
		return false, nil
	}
	return true, nil
}

// PgReplayStore persists webhook_idempotency_keys inside RLS-enforced transactions.
type PgReplayStore struct {
	client *database.Client
}

// NewPgReplayStore builds a PostgreSQL-backed ReplayStore from the database client.
func NewPgReplayStore(client *database.Client) *PgReplayStore {
	if client == nil || client.Pool == nil {
		return nil
	}
	return &PgReplayStore{client: client}
}

// ClaimDeliveryKey atomically records a webhook delivery key under FORCE ROW LEVEL SECURITY.
func (s *PgReplayStore) ClaimDeliveryKey(ctx context.Context, rec ReplayKeyRecord) (bool, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return true, nil
	}

	var inserted bool
	execFn := func(tx pgx.Tx) error {
		var wsPtr any
		if rec.WorkspaceID != uuid.Nil {
			wsPtr = rec.WorkspaceID
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO public.webhook_idempotency_keys (
				provider, delivery_id, workspace_id, event_type, payload_sha256, seen_at, expires_at
			) VALUES ($1, $2, $3, $4, $5, now(), $6)
			ON CONFLICT (provider, delivery_id) DO NOTHING
		`, rec.Provider, rec.DeliveryID, wsPtr, rec.EventType, rec.PayloadSHA256, rec.ExpiresAt)
		if err != nil {
			return fmt.Errorf("webhook idempotency insert failed: %w", err)
		}
		inserted = tag.RowsAffected() > 0
		return nil
	}

	if rec.WorkspaceID != uuid.Nil {
		if err := s.client.ExecWithTenant(ctx, rec.WorkspaceID, execFn); err != nil {
			return false, err
		}
		return inserted, nil
	}
	if err := s.client.ExecAsSystem(ctx, execFn); err != nil {
		return false, err
	}
	return inserted, nil
}

// PurgeExpiredDeliveryKeys deletes expired idempotency rows in bounded batches to prevent lock escalation.
func (s *PgReplayStore) PurgeExpiredDeliveryKeys(ctx context.Context, batchSize int) (int64, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return 0, nil
	}
	if batchSize <= 0 || batchSize > 5000 {
		batchSize = 500
	}
	var deleted int64
	err := s.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			WITH stale AS (
				SELECT provider, delivery_id
				FROM public.webhook_idempotency_keys
				WHERE expires_at < now()
				ORDER BY expires_at ASC
				LIMIT $1
			)
			DELETE FROM public.webhook_idempotency_keys k
			USING stale s
			WHERE k.provider = s.provider AND k.delivery_id = s.delivery_id
		`, batchSize)
		if err != nil {
			return err
		}
		deleted = tag.RowsAffected()
		return nil
	})
	return deleted, err
}
