package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/joho/godotenv"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/pkg/models"
)

// ═══════════════════════════════════════════════════════════════
// 1. REDIS FENCING LOCK TESTS (Monotonicity, Lease Expiry & Safe Release)
// ═══════════════════════════════════════════════════════════════

func setupTestRedis(t *testing.T) *redis.Client {
	_ = godotenv.Load("../../../.env")
	redisURL := os.Getenv("REDIS_URL")
	if redisURL == "" {
		redisURL = "redis://localhost:6379/0"
	}
	opt, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Skipf("cannot parse redis url %s: %v", redisURL, err)
		return nil
	}
	if opt.Password == "" && os.Getenv("REDIS_PASSWORD") != "" {
		opt.Password = os.Getenv("REDIS_PASSWORD")
	}

	rdb := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Skipf("redis not reachable at %s: %v", redisURL, err)
		return nil
	}
	return rdb
}

func TestFencingLockManager_MonotonicTokensAndMutualExclusion(t *testing.T) {
	rdb := setupTestRedis(t)
	if rdb == nil {
		return
	}
	defer rdb.Close()

	mgr := NewFencingLockManager(rdb, slog.Default())
	ctx := context.Background()
	testID := uuid.New().String()[:8]
	resource := fmt.Sprintf("test/repo:%s", testID)

	defer func() {
		_ = rdb.Del(ctx, fmt.Sprintf("scx:lock:%s", resource)).Err()
		_ = rdb.Del(ctx, fmt.Sprintf("scx:fence:%s", resource)).Err()
	}()

	// 1. Worker 1 acquires lease
	lease1, err := mgr.AcquireLease(ctx, resource, "worker-1", 5*time.Second, "sha-1")
	if err != nil {
		t.Fatalf("worker-1 failed to acquire lease: %v", err)
	}
	if lease1.FencingToken <= 0 {
		t.Errorf("expected positive fencing token, got %d", lease1.FencingToken)
	}

	// 2. Worker 2 attempts while active -> should fail with ErrLockHeld
	_, err = mgr.AcquireLease(ctx, resource, "worker-2", 5*time.Second, "sha-2")
	if !errors.Is(err, ErrLockHeld) {
		t.Fatalf("expected ErrLockHeld for worker-2, got: %v", err)
	}

	// 3. Worker 1 renews heartbeat
	if err := mgr.RenewHeartbeat(ctx, lease1, 10*time.Second); err != nil {
		t.Fatalf("worker-1 failed to renew heartbeat: %v", err)
	}

	// 4. Worker 1 safely releases lease
	if err := mgr.ReleaseLease(ctx, lease1); err != nil {
		t.Fatalf("worker-1 failed to release lease: %v", err)
	}

	// 5. Worker 2 acquires lease -> gets strictly higher monotonic token
	lease2, err := mgr.AcquireLease(ctx, resource, "worker-2", 5*time.Second, "sha-2")
	if err != nil {
		t.Fatalf("worker-2 failed to acquire lease: %v", err)
	}
	if lease2.FencingToken <= lease1.FencingToken {
		t.Errorf("expected lease2 token (%d) > lease1 token (%d)", lease2.FencingToken, lease1.FencingToken)
	}

	// 6. Stale worker 1 trying to release lease2 should fail gracefully (no op)
	_ = mgr.ReleaseLease(ctx, lease1)
	// lease2 should still be intact in redis
	lockKey := fmt.Sprintf("scx:lock:%s", resource)
	currentOwner, _ := rdb.HGet(ctx, lockKey, "owner_id").Result()
	if currentOwner != "worker-2" {
		t.Errorf("stale worker-1 released worker-2's lock! owner is %s", currentOwner)
	}

	_ = mgr.ReleaseLease(ctx, lease2)
}

func TestFencingLockManager_HeartbeatFailureOnSupersededToken(t *testing.T) {
	rdb := setupTestRedis(t)
	if rdb == nil {
		return
	}
	defer rdb.Close()

	mgr := NewFencingLockManager(rdb, slog.Default())
	ctx := context.Background()
	testID := uuid.New().String()[:8]
	resource := fmt.Sprintf("test/repo-stale:%s", testID)

	defer func() {
		_ = rdb.Del(ctx, fmt.Sprintf("scx:lock:%s", resource)).Err()
		_ = rdb.Del(ctx, fmt.Sprintf("scx:fence:%s", resource)).Err()
	}()

	lease1, err := mgr.AcquireLease(ctx, resource, "worker-1", 500*time.Millisecond, "sha-1")
	if err != nil {
		t.Fatalf("acquire failed: %v", err)
	}

	// Sleep until lease TTL expires
	time.Sleep(650 * time.Millisecond)

	// Worker 2 takes over
	lease2, err := mgr.AcquireLease(ctx, resource, "worker-2", 5*time.Second, "sha-2")
	if err != nil {
		t.Fatalf("worker-2 acquire failed: %v", err)
	}
	if lease2.FencingToken <= lease1.FencingToken {
		t.Errorf("expected lease2 token > lease1 token")
	}

	// Stale Worker 1 attempts to renew heartbeat -> MUST fail with ErrFenceLost!
	err = mgr.RenewHeartbeat(ctx, lease1, 5*time.Second)
	if !errors.Is(err, ErrFenceLost) {
		t.Fatalf("expected ErrFenceLost for stale lease1, got %v", err)
	}

	_ = mgr.ReleaseLease(ctx, lease2)
}

func TestFencingLockManager_FallbackModeWhenRedisNil(t *testing.T) {
	mgr := NewFencingLockManager(nil, slog.Default())
	ctx := context.Background()

	lease, err := mgr.AcquireLease(ctx, "res", "worker-1", time.Second, "sha")
	if err != nil {
		t.Fatalf("expected nil error in fallback mode, got %v", err)
	}
	if lease.FencingToken == 0 {
		t.Errorf("expected non-zero fallback token")
	}
	if err := mgr.RenewHeartbeat(ctx, lease, time.Second); err != nil {
		t.Errorf("expected nil error on renew in fallback mode")
	}
	if err := mgr.ReleaseLease(ctx, lease); err != nil {
		t.Errorf("expected nil error on release in fallback mode")
	}
}

// ═══════════════════════════════════════════════════════════════
// 2. QUORUM CONSUMER TESTS (Delivery handling, Fencing, Poison Pill)
// ═══════════════════════════════════════════════════════════════

type mockDeliveryAcknowledger struct {
	acked  atomic.Bool
	nacked atomic.Bool
	req    atomic.Bool
}

func (m *mockDeliveryAcknowledger) Ack(tag uint64, multiple bool) error {
	m.acked.Store(true)
	return nil
}

func (m *mockDeliveryAcknowledger) Nack(tag uint64, multiple bool, requeue bool) error {
	m.nacked.Store(true)
	m.req.Store(requeue)
	return nil
}

func (m *mockDeliveryAcknowledger) Reject(tag uint64, requeue bool) error {
	m.nacked.Store(true)
	m.req.Store(requeue)
	return nil
}

func TestQuorumConsumer_HandleDelivery_Success(t *testing.T) {
	rdb := setupTestRedis(t)
	var lockMgr *FencingLockManager
	if rdb != nil {
		defer rdb.Close()
		lockMgr = NewFencingLockManager(rdb, slog.Default())
	}

	var handledToken int64
	var handledTaskID uuid.UUID

	consumer := NewQuorumFencingConsumer("amqp://guest:guest@localhost:5672/", QuorumConsumerConfig{
		QueueName:         "scandrix.reviews.v1",
		LeaseTTL:          5 * time.Second,
		HeartbeatInterval: 1 * time.Second,
		LockManager:       lockMgr,
		WorkerID:          "worker-test",
		Logger:            slog.Default(),
	}, func(ctx context.Context, task ReviewTaskPayload, fencingToken int64) error {
		handledToken = fencingToken
		handledTaskID = task.TaskID
		return nil
	})

	taskID := uuid.New()
	task := ReviewTaskPayload{
		TaskID:            taskID,
		RepoNamespace:     fmt.Sprintf("acme/widget-%s", taskID.String()[:8]),
		PullRequestNumber: 101,
		HeadSHA:           "abc1234",
		Provider:          models.SCMProviderGitHub,
	}
	payloadBytes, _ := json.Marshal(task)

	mockAck := &mockDeliveryAcknowledger{}
	delivery := amqp.Delivery{
		Acknowledger: mockAck,
		DeliveryTag:  1,
		Body:         payloadBytes,
	}

	consumer.handleDelivery(context.Background(), delivery)

	if !mockAck.acked.Load() {
		t.Errorf("expected delivery to be Acked")
	}
	if handledTaskID != taskID {
		t.Errorf("expected taskID %v, got %v", taskID, handledTaskID)
	}
	if handledToken == 0 && lockMgr != nil {
		t.Errorf("expected non-zero fencing token, got %d", handledToken)
	}
}

func TestQuorumConsumer_HandleDelivery_PoisonPillRoutesToDLQ(t *testing.T) {
	consumer := NewQuorumFencingConsumer("amqp://guest:guest@localhost:5672/", DefaultQuorumConsumerConfig(), nil)

	mockAck := &mockDeliveryAcknowledger{}
	delivery := amqp.Delivery{
		Acknowledger: mockAck,
		DeliveryTag:  2,
		Body:         []byte("invalid json non-object"),
	}

	consumer.handleDelivery(context.Background(), delivery)

	if !mockAck.nacked.Load() {
		t.Fatalf("expected delivery to be Nacked")
	}
	if mockAck.req.Load() != false {
		t.Errorf("expected requeue=false (routing to DLX), got true")
	}
}

func TestQuorumConsumer_HandleDelivery_LockHeldRequeues(t *testing.T) {
	rdb := setupTestRedis(t)
	if rdb == nil {
		t.Skip("skipping lock held test without live redis")
		return
	}
	defer rdb.Close()

	lockMgr := NewFencingLockManager(rdb, slog.Default())
	ctx := context.Background()

	testID := uuid.New().String()[:8]
	resource := fmt.Sprintf("acme/widget-%s:55", testID)

	// Pre-claim lock with another worker
	_, err := lockMgr.AcquireLease(ctx, resource, "other-worker", 10*time.Second, "sha-1")
	if err != nil {
		t.Fatalf("setup acquire failed: %v", err)
	}
	defer func() {
		_ = rdb.Del(ctx, fmt.Sprintf("scx:lock:%s", resource)).Err()
		_ = rdb.Del(ctx, fmt.Sprintf("scx:fence:%s", resource)).Err()
	}()

	consumer := NewQuorumFencingConsumer("amqp://guest:guest@localhost:5672/", QuorumConsumerConfig{
		QueueName:   "scandrix.reviews.v1",
		LeaseTTL:    5 * time.Second,
		LockManager: lockMgr,
		WorkerID:    "worker-me",
	}, func(ctx context.Context, task ReviewTaskPayload, fencingToken int64) error {
		t.Fatal("handler should not have executed when lock is held by another worker")
		return nil
	})

	task := ReviewTaskPayload{
		TaskID:            uuid.New(),
		RepoNamespace:     fmt.Sprintf("acme/widget-%s", testID),
		PullRequestNumber: 55,
		HeadSHA:           "sha-1",
	}
	payloadBytes, _ := json.Marshal(task)

	mockAck := &mockDeliveryAcknowledger{}
	delivery := amqp.Delivery{
		Acknowledger: mockAck,
		DeliveryTag:  3,
		Body:         payloadBytes,
	}

	consumer.handleDelivery(context.Background(), delivery)

	if !mockAck.nacked.Load() {
		t.Fatalf("expected delivery to be Nacked")
	}
	if mockAck.req.Load() != true {
		t.Errorf("expected requeue=true for locked resource, got false")
	}
}

func TestQuorumConsumer_HandleDelivery_DeliveryLimitRoutesToDLQ(t *testing.T) {
	consumer := NewQuorumFencingConsumer("amqp://guest:guest@localhost:5672/", QuorumConsumerConfig{
		DeliveryLimit: 3,
	}, func(ctx context.Context, task ReviewTaskPayload, fencingToken int64) error {
		return errors.New("transient review failure")
	})

	task := ReviewTaskPayload{
		TaskID:            uuid.New(),
		RepoNamespace:     "acme/widget",
		PullRequestNumber: 12,
		HeadSHA:           "sha-1",
	}
	payloadBytes, _ := json.Marshal(task)

	mockAck := &mockDeliveryAcknowledger{}
	delivery := amqp.Delivery{
		Acknowledger: mockAck,
		DeliveryTag:  4,
		Body:         payloadBytes,
		Headers: amqp.Table{
			"x-delivery-count": int64(3), // Exhausted delivery count!
		},
	}

	consumer.handleDelivery(context.Background(), delivery)

	if !mockAck.nacked.Load() {
		t.Fatalf("expected delivery to be Nacked")
	}
	if mockAck.req.Load() != false {
		t.Errorf("expected requeue=false (DLQ) when delivery limit exhausted")
	}
}

func TestQuorumConsumer_GracefulStop(t *testing.T) {
	consumer := NewQuorumFencingConsumer("amqp://guest:guest@localhost:5672/", DefaultQuorumConsumerConfig(), nil)
	err := consumer.Stop(100 * time.Millisecond)
	if err != nil {
		t.Errorf("expected clean stop, got: %v", err)
	}
}
