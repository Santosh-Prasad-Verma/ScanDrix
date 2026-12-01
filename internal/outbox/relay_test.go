// internal/outbox/relay_test.go
package outbox_test

import (
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/db"
	"github.com/scandrix/backend/internal/outbox"
)

type mockBroker struct {
	mu        sync.Mutex
	published map[uuid.UUID]int
	total     atomic.Int64
}

func (m *mockBroker) PublishBatchWithConfirm(_ context.Context, _ string, events []outbox.OutboxRecord) ([]bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	acks := make([]bool, len(events))
	for i, ev := range events {
		m.published[ev.ID]++
		m.total.Add(1)
		acks[i] = true
	}
	return acks, nil
}

func TestOutboxRelay_ConfigDefaults(t *testing.T) {
	cfg := outbox.DefaultRelayConfig()
	if cfg.BatchSize != 100 {
		t.Errorf("expected BatchSize 100, got %d", cfg.BatchSize)
	}
	if cfg.MinIdleBackoff != 500*time.Millisecond {
		t.Errorf("expected MinIdleBackoff 500ms, got %v", cfg.MinIdleBackoff)
	}
	if cfg.MaxIdleBackoff != 30*time.Second {
		t.Errorf("expected MaxIdleBackoff 30s, got %v", cfg.MaxIdleBackoff)
	}
}

func TestOutboxRelay_QueryHandlesLegacyNullColumns(t *testing.T) {
	raw, err := os.ReadFile("relay.go")
	if err != nil {
		t.Fatalf("read relay.go: %v", err)
	}
	src := string(raw)
	for _, want := range []string{
		"COALESCE(provider, '')",
		"COALESCE(routing_key, '')",
		"provider IS NOT NULL",
		"routing_key IS NOT NULL",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("relay.go must include %q to handle legacy nullable outbox_events rows", want)
		}
	}
}

func TestOutboxRelay_ZeroDuplicatesAndInstantWakeup(t *testing.T) {
	poolerURL := os.Getenv("SCANDRIX_TEST_DATABASE_URL")
	redisURL := os.Getenv("SCANDRIX_TEST_REDIS_URL")
	if redisURL == "" {
		redisURL = os.Getenv("REDIS_URL")
	}
	if poolerURL == "" || redisURL == "" {
		t.Skip("SCANDRIX_TEST_DATABASE_URL or REDIS_URL not set; skipping destructive outbox integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, err := db.NewSupabaseRuntimePool(ctx, poolerURL)
	if err != nil {
		t.Fatalf("connect supabase pooler: %v", err)
	}
	defer pool.Close()

	opt, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatalf("parse redis url: %v", err)
	}
	if opt.Password == "" && os.Getenv("REDIS_PASSWORD") != "" {
		opt.Password = os.Getenv("REDIS_PASSWORD")
	}
	rdb := redis.NewClient(opt)
	defer rdb.Close()

	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Skipf("redis not reachable at %s: %v", redisURL, err)
	}

	producer := outbox.NewProducer(pool, rdb)
	broker := &mockBroker{published: make(map[uuid.UUID]int)}

	// Start 4 concurrent Relay Workers with a slow 30s fallback timer so ONLY Redis Pub/Sub can wake them quickly
	cfg := outbox.DefaultRelayConfig()
	cfg.BatchSize = 25
	cfg.MinIdleBackoff = 30 * time.Second
	cfg.MaxIdleBackoff = 30 * time.Second

	workerCtx, stopWorkers := context.WithCancel(ctx)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		relay := outbox.NewRelay(pool, rdb, broker, cfg, nil)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = relay.Run(workerCtx)
		}()
	}

	// Give Redis Pub/Sub 150ms to subscribe
	time.Sleep(150 * time.Millisecond)

	// Enqueue 120 webhook events across multiple tenants
	const totalEvents = 120
	tenantID := uuid.New()
	start := time.Now()

	for i := 0; i < totalEvents; i++ {
		inserted, err := producer.Enqueue(ctx, outbox.EventInput{
			TenantID:   tenantID,
			Provider:   "github",
			DeliveryID: uuid.NewString(),
			RoutingKey: "review.webhook.github",
			Headers:    map[string]string{"X-GitHub-Event": "pull_request"},
			Payload:    []byte(`{"action":"opened"}`),
		})
		if err != nil || !inserted {
			t.Fatalf("enqueue event %d failed: inserted=%v err=%v", i, inserted, err)
		}
	}

	// Wait for all 120 events to be drained via Redis Pub/Sub wake-up + hot drain loop
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if broker.total.Load() >= totalEvents {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drainDuration := time.Since(start)

	stopWorkers()
	wg.Wait()

	if got := broker.total.Load(); got != totalEvents {
		t.Fatalf("expected %d published events, got %d", totalEvents, got)
	}

	// Verify 0 duplicates across all 4 concurrent workers
	broker.mu.Lock()
	for id, count := range broker.published {
		if count != 1 {
			t.Fatalf("event %s was published %d times (expected exactly 1)", id, count)
		}
	}
	broker.mu.Unlock()

	t.Logf("Drained %d events across 4 concurrent workers in %s with 0 duplicates", totalEvents, drainDuration)
}
