package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/cache/limiter"
)

var (
	ErrLockHeld     = errors.New("resource lock already held by another worker")
	ErrFenceLost    = errors.New("fencing lock lost or superseded by newer worker")
	ErrSupersededPR = errors.New("pull request commit superseded by newer head sha")
)

// ═══════════════════════════════════════════════════════════════
// 1. REDIS LUA SCRIPTS FOR MONOTONIC FENCING LOCKS
// ═══════════════════════════════════════════════════════════════

// acquireFenceLua atomically increments the monotonic fencing sequence,
// checks if an existing lease is active, and if free/expired, grants the lease.
//
// KEYS[1] = lock_key (e.g. "scx:lock:review:{repo}:{pr}")
// KEYS[2] = fence_seq_key (e.g. "scx:fence:review:{repo}:{pr}")
// ARGV[1] = worker_id
// ARGV[2] = ttl_ms
// ARGV[3] = head_sha
//
// Returns: {success (1 or 0), fencing_token, current_owner, current_head_sha}
var acquireFenceLua = redis.NewScript(`
local lock_key = KEYS[1]
local fence_seq_key = KEYS[2]
local worker_id = ARGV[1]
local ttl_ms = tonumber(ARGV[2])
local head_sha = ARGV[3]

local current_owner = redis.call("HGET", lock_key, "owner_id")
local current_ttl = redis.call("PTTL", lock_key)

-- If actively locked by another worker and not expired, reject
if current_owner and current_ttl > 0 and current_owner ~= worker_id then
    local current_token = redis.call("HGET", lock_key, "token") or "0"
    local current_sha = redis.call("HGET", lock_key, "head_sha") or ""
    return {0, tonumber(current_token), current_owner, current_sha}
end

-- Monotonically increment fencing token counter
local next_token = redis.call("INCR", fence_seq_key)

redis.call("HSET", lock_key,
    "owner_id", worker_id,
    "token", tostring(next_token),
    "head_sha", head_sha,
    "acquired_at", tostring(redis.call("TIME")[1])
)
redis.call("PEXPIRE", lock_key, ttl_ms)

return {1, next_token, worker_id, head_sha}
`)

// renewHeartbeatLua extends the lock TTL ONLY if owner and fencing token match.
//
// KEYS[1] = lock_key
// ARGV[1] = worker_id
// ARGV[2] = expected_token
// ARGV[3] = ttl_ms
var renewHeartbeatLua = redis.NewScript(`
local lock_key = KEYS[1]
local worker_id = ARGV[1]
local expected_token = ARGV[2]
local ttl_ms = tonumber(ARGV[3])

local current_owner = redis.call("HGET", lock_key, "owner_id")
local current_token = redis.call("HGET", lock_key, "token")

if current_owner == worker_id and current_token == expected_token then
    redis.call("PEXPIRE", lock_key, ttl_ms)
    return 1
else
    return 0
end
`)

// releaseFenceLua removes the lock key ONLY if owner and fencing token match.
//
// KEYS[1] = lock_key
// ARGV[1] = worker_id
// ARGV[2] = expected_token
var releaseFenceLua = redis.NewScript(`
local lock_key = KEYS[1]
local worker_id = ARGV[1]
local expected_token = ARGV[2]

local current_owner = redis.call("HGET", lock_key, "owner_id")
local current_token = redis.call("HGET", lock_key, "token")

if current_owner == worker_id and current_token == expected_token then
    return redis.call("DEL", lock_key)
else
    return 0
end
`)

// ═══════════════════════════════════════════════════════════════
// 2. FENCING LEASE & LOCK MANAGER
// ═══════════════════════════════════════════════════════════════

// FencingLease represents an exclusive distributed lease protected by a monotonic fencing token.
type FencingLease struct {
	ResourceKey  string
	WorkerID     string
	FencingToken int64
	HeadSHA      string
	AcquiredAt   time.Time
	CancelFunc   context.CancelFunc
}

// FencingLockManager coordinates distributed mutual exclusion leases backed by Redis.
type FencingLockManager struct {
	rdb    *redis.Client
	logger *slog.Logger
}

// NewFencingLockManager creates a Redis-backed fencing lock manager.
func NewFencingLockManager(rdb *redis.Client, logger *slog.Logger) *FencingLockManager {
	if logger == nil {
		logger = slog.Default()
	}
	return &FencingLockManager{
		rdb:    rdb,
		logger: logger,
	}
}

// AcquireLease attempts to acquire the lease on resourceKey, obtaining a monotonic fencing token.
func (m *FencingLockManager) AcquireLease(
	ctx context.Context,
	resourceKey string,
	workerID string,
	ttl time.Duration,
	headSHA string,
) (*FencingLease, error) {
	if m.rdb == nil {
		if limiter.DistributedRequired() {
			return nil, errors.New("distributed fencing lock unavailable: redis client is required in production/staging")
		}
		// Single-node fallback permitted strictly in development/unit tests.
		return &FencingLease{
			ResourceKey:  resourceKey,
			WorkerID:     workerID,
			FencingToken: time.Now().UnixNano(),
			HeadSHA:      headSHA,
			AcquiredAt:   time.Now().UTC(),
			CancelFunc:   func() {},
		}, nil
	}

	lockKey := fmt.Sprintf("scx:lock:%s", resourceKey)
	fenceKey := fmt.Sprintf("scx:fence:%s", resourceKey)

	res, err := acquireFenceLua.Run(ctx, m.rdb, []string{lockKey, fenceKey}, workerID, ttl.Milliseconds(), headSHA).Slice()
	if err != nil {
		return nil, fmt.Errorf("redis acquire fence failed: %w", err)
	}

	if len(res) < 2 {
		return nil, errors.New("invalid lua response from acquire fence script")
	}

	success, ok := res[0].(int64)
	if !ok || success != 1 {
		heldBy := "unknown"
		if len(res) >= 3 && res[2] != nil {
			heldBy = fmt.Sprintf("%v", res[2])
		}
		return nil, fmt.Errorf("%w: resource=%s held by %s", ErrLockHeld, resourceKey, heldBy)
	}

	token, ok := res[1].(int64)
	if !ok {
		token = 1
	}

	return &FencingLease{
		ResourceKey:  resourceKey,
		WorkerID:     workerID,
		FencingToken: token,
		HeadSHA:      headSHA,
		AcquiredAt:   time.Now().UTC(),
	}, nil
}

// RenewHeartbeat extends the lease TTL if the token is still valid.
func (m *FencingLockManager) RenewHeartbeat(
	ctx context.Context,
	lease *FencingLease,
	extension time.Duration,
) error {
	if m.rdb == nil || lease == nil {
		return nil
	}

	lockKey := fmt.Sprintf("scx:lock:%s", lease.ResourceKey)
	res, err := renewHeartbeatLua.Run(ctx, m.rdb, []string{lockKey}, lease.WorkerID, fmt.Sprintf("%d", lease.FencingToken), extension.Milliseconds()).Int64()
	if err != nil {
		return fmt.Errorf("renew heartbeat redis error: %w", err)
	}
	if res != 1 {
		return fmt.Errorf("%w: worker %s token %d", ErrFenceLost, lease.WorkerID, lease.FencingToken)
	}
	return nil
}

// ReleaseLease removes the distributed lock safely verifying token ownership.
func (m *FencingLockManager) ReleaseLease(
	ctx context.Context,
	lease *FencingLease,
) error {
	if m.rdb == nil || lease == nil {
		return nil
	}

	lockKey := fmt.Sprintf("scx:lock:%s", lease.ResourceKey)
	_, err := releaseFenceLua.Run(ctx, m.rdb, []string{lockKey}, lease.WorkerID, fmt.Sprintf("%d", lease.FencingToken)).Int64()
	if err != nil {
		return fmt.Errorf("release fence redis error: %w", err)
	}
	return nil
}

// ═══════════════════════════════════════════════════════════════
// 3. RABBITMQ QUORUM QUEUE CONSUMER WITH REDIS FENCING LOCKS
// ═══════════════════════════════════════════════════════════════

// QuorumConsumerConfig holds configuration parameters for the Quorum Queue consumer.
type QuorumConsumerConfig struct {
	QueueName         string
	DLXExchange       string
	DLQRoutingKey     string
	DeliveryLimit     int32
	PrefetchCount     int
	WorkerConcurrency int
	LeaseTTL          time.Duration
	HeartbeatInterval time.Duration
	LockManager       *FencingLockManager
	WorkerID          string
	Logger            *slog.Logger
}

// DefaultQuorumConsumerConfig provides enterprise production defaults.
func DefaultQuorumConsumerConfig() QuorumConsumerConfig {
	return QuorumConsumerConfig{
		QueueName:         "scandrix.reviews.v1",
		DLXExchange:       "scandrix.dlx",
		DLQRoutingKey:     "scandrix.reviews.v1.dlq",
		DeliveryLimit:     5,
		PrefetchCount:     10,
		WorkerConcurrency: 10,
		LeaseTTL:          30 * time.Second,
		HeartbeatInterval: 10 * time.Second,
		WorkerID:          fmt.Sprintf("worker-%s", uuid.New().String()[:8]),
		Logger:            slog.Default(),
	}
}

// ReviewTaskHandler defines the signature of the execution callback.
// The provided context is cancelled if the fencing lease expires or is superseded!
type ReviewTaskHandler func(ctx context.Context, task ReviewTaskPayload, fencingToken int64) error

// QuorumFencingConsumer processes RabbitMQ Quorum Queue deliveries with Redis fencing locks.
type QuorumFencingConsumer struct {
	cfg         QuorumConsumerConfig
	amqpURL     string
	handler     ReviewTaskHandler
	lockMgr     *FencingLockManager
	conn        *amqp.Connection
	ch          *amqp.Channel
	mu          sync.Mutex
	wg          sync.WaitGroup
	activeCount atomic.Int32
	stopCh      chan struct{}
	isClosed    bool
}

// NewQuorumFencingConsumer creates a Quorum Queue consumer configured with Redis fencing locks.
func NewQuorumFencingConsumer(
	amqpURL string,
	cfg QuorumConsumerConfig,
	handler ReviewTaskHandler,
) *QuorumFencingConsumer {
	if cfg.QueueName == "" {
		cfg.QueueName = "scandrix.reviews.v1"
	}
	if cfg.DLXExchange == "" {
		cfg.DLXExchange = "scandrix.dlx"
	}
	if cfg.DLQRoutingKey == "" {
		cfg.DLQRoutingKey = cfg.QueueName + ".dlq"
	}
	if cfg.DeliveryLimit <= 0 {
		cfg.DeliveryLimit = 5
	}
	if cfg.PrefetchCount <= 0 {
		cfg.PrefetchCount = 10
	}
	if cfg.WorkerConcurrency <= 0 {
		cfg.WorkerConcurrency = 10
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = 30 * time.Second
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = cfg.LeaseTTL / 3
	}
	if cfg.WorkerID == "" {
		cfg.WorkerID = fmt.Sprintf("worker-%s", uuid.New().String()[:8])
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	return &QuorumFencingConsumer{
		cfg:     cfg,
		amqpURL: amqpURL,
		handler: handler,
		lockMgr: cfg.LockManager,
		stopCh:  make(chan struct{}),
	}
}

// DeclareTopology verifies or establishes Quorum Queue topology with dead lettering.
func (c *QuorumFencingConsumer) DeclareTopology(ch *amqp.Channel) error {
	// 1. Declare DLX Exchange
	if err := ch.ExchangeDeclare(
		c.cfg.DLXExchange,
		"direct",
		true,  // durable
		false, // auto-deleted
		false, // internal
		false, // no-wait
		nil,
	); err != nil {
		return fmt.Errorf("declare dlx exchange %s: %w", c.cfg.DLXExchange, err)
	}

	// 2. Declare Dead Letter Queue
	if _, err := ch.QueueDeclare(
		c.cfg.DLQRoutingKey,
		true,  // durable
		false, // auto-delete
		false, // exclusive
		false, // no-wait
		nil,
	); err != nil {
		return fmt.Errorf("declare dlq %s: %w", c.cfg.DLQRoutingKey, err)
	}

	// 3. Bind DLQ to DLX
	if err := ch.QueueBind(
		c.cfg.DLQRoutingKey,
		c.cfg.DLQRoutingKey,
		c.cfg.DLXExchange,
		false,
		nil,
	); err != nil {
		return fmt.Errorf("bind dlq to dlx: %w", err)
	}

	// 4. Declare Primary Quorum Queue with delivery limit and dead-lettering
	queueArgs := amqp.Table{
		"x-queue-type":              "quorum",
		"x-dead-letter-exchange":    c.cfg.DLXExchange,
		"x-dead-letter-routing-key": c.cfg.DLQRoutingKey,
		"x-delivery-limit":          c.cfg.DeliveryLimit,
	}

	_, err := ch.QueueDeclare(
		c.cfg.QueueName,
		true,  // durable
		false, // auto-delete
		false, // exclusive
		false, // no-wait
		queueArgs,
	)
	if err != nil {
		// Support pre-existing queues with passive declaration
		_, passErr := ch.QueueDeclarePassive(c.cfg.QueueName, true, false, false, false, nil)
		if passErr != nil {
			return fmt.Errorf("declare quorum queue %s: %w", c.cfg.QueueName, err)
		}
	}

	return nil
}

// Start boots the resilient consumer loop in a background goroutine.
func (c *QuorumFencingConsumer) Start(ctx context.Context) {
	c.wg.Add(1)
	go c.runLoop(ctx)
}

// runLoop maintains continuous consumption with automatic reconnect and exponential backoff.
func (c *QuorumFencingConsumer) runLoop(ctx context.Context) {
	defer c.wg.Done()

	backoff := 500 * time.Millisecond
	maxBackoff := 30 * time.Second

	for {
		select {
		case <-ctx.Done():
			return
		case <-c.stopCh:
			return
		default:
		}

		err := c.consumeStream(ctx)
		if err != nil {
			c.cfg.Logger.Error("Quorum consumer connection interrupted, retrying...",
				slog.String("error", err.Error()),
				slog.Duration("retry_in", backoff),
			)
		}

		select {
		case <-ctx.Done():
			return
		case <-c.stopCh:
			return
		case <-time.After(backoff):
			// Jittered backoff to avoid thundering herd on broker restart
			jitter := time.Duration(rand.Int64N(int64(backoff / 2)))
			backoff = min(backoff*2+jitter, maxBackoff)
		}
	}
}

// consumeStream opens connection, declares topology, and processes deliveries.
func (c *QuorumFencingConsumer) consumeStream(ctx context.Context) error {
	conn, err := amqp.Dial(c.amqpURL)
	if err != nil {
		return fmt.Errorf("dial amqp: %w", err)
	}
	defer conn.Close()

	ch, err := conn.Channel()
	if err != nil {
		return fmt.Errorf("open channel: %w", err)
	}
	defer ch.Close()

	c.mu.Lock()
	c.conn = conn
	c.ch = ch
	c.mu.Unlock()

	if err := c.DeclareTopology(ch); err != nil {
		return fmt.Errorf("declare topology: %w", err)
	}

	if err := ch.Qos(c.cfg.PrefetchCount, 0, false); err != nil {
		return fmt.Errorf("set qos: %w", err)
	}

	deliveries, err := ch.Consume(
		c.cfg.QueueName,
		c.cfg.WorkerID,
		false, // manual ack
		false, // exclusive
		false, // no-local
		false, // no-wait
		nil,
	)
	if err != nil {
		return fmt.Errorf("start consume: %w", err)
	}

	c.cfg.Logger.Info("Quorum queue consumer active",
		slog.String("queue", c.cfg.QueueName),
		slog.Int("prefetch", c.cfg.PrefetchCount),
		slog.String("worker_id", c.cfg.WorkerID),
	)

	// Semaphores for concurrency limiting
	sem := make(chan struct{}, c.cfg.WorkerConcurrency)

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.stopCh:
			return nil
		case msg, ok := <-deliveries:
			if !ok {
				return errors.New("amqp delivery channel closed by server")
			}

			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				_ = msg.Nack(false, true)
				return ctx.Err()
			case <-c.stopCh:
				_ = msg.Nack(false, true)
				return nil
			}

			c.wg.Add(1)
			c.activeCount.Add(1)
			go func(d amqp.Delivery) {
				defer func() {
					<-sem
					c.activeCount.Add(-1)
					c.wg.Done()
				}()
				c.handleDelivery(ctx, d)
			}(msg)
		}
	}
}

// handleDelivery deserializes task, secures a monotonic Redis fencing lock, and executes the handler.
func (c *QuorumFencingConsumer) handleDelivery(ctx context.Context, d amqp.Delivery) {
	var task ReviewTaskPayload
	if err := json.Unmarshal(d.Body, &task); err != nil {
		c.cfg.Logger.Error("Malformed delivery payload, rejecting to dead-letter queue",
			slog.String("error", err.Error()),
		)
		// Poison message: Nack without requeue routes to DLX
		_ = d.Nack(false, false)
		return
	}

	// 1. Build distinct resource key for PR isolation
	resourceKey := fmt.Sprintf("%s:%d", task.RepoNamespace, task.PullRequestNumber)
	if task.RepoNamespace == "" && task.RepositoryID != uuid.Nil {
		resourceKey = fmt.Sprintf("%s:%d", task.RepositoryID.String(), task.PullRequestNumber)
	}
	if resourceKey == ":0" {
		resourceKey = task.TaskID.String()
	}

	// 2. Acquire exclusive Redis lease with strictly monotonic fencing token
	var lease *FencingLease
	if c.lockMgr != nil {
		acquiredLease, err := c.lockMgr.AcquireLease(ctx, resourceKey, c.cfg.WorkerID, c.cfg.LeaseTTL, task.HeadSHA)
		if err != nil {
			if errors.Is(err, ErrLockHeld) {
				c.cfg.Logger.Warn("PR review lock held by another worker; requeueing",
					slog.String("resource", resourceKey),
					slog.String("worker", c.cfg.WorkerID),
				)
				// Requeue message so it gets processed once other worker completes or lease expires
				time.Sleep(250 * time.Millisecond)
				_ = d.Nack(false, true)
				return
			}
			c.cfg.Logger.Error("Redis fencing lock error; requeueing",
				slog.String("resource", resourceKey),
				slog.String("error", err.Error()),
			)
			_ = d.Nack(false, true)
			return
		}
		lease = acquiredLease
	}

	// 3. Setup fenced execution context and heartbeat watchdog
	fencedCtx, cancelFenced := context.WithCancel(ctx)
	defer cancelFenced()

	if lease != nil {
		lease.CancelFunc = cancelFenced
		watchdogStop := make(chan struct{})
		defer close(watchdogStop)

		// Heartbeat watchdog goroutine: renews lease every HeartbeatInterval
		go func() {
			ticker := time.NewTicker(c.cfg.HeartbeatInterval)
			defer ticker.Stop()

			for {
				select {
				case <-watchdogStop:
					return
				case <-fencedCtx.Done():
					return
				case <-ticker.C:
					renewCtx, renewCancel := context.WithTimeout(context.Background(), 3*time.Second)
					err := c.lockMgr.RenewHeartbeat(renewCtx, lease, c.cfg.LeaseTTL)
					renewCancel()
					if err != nil {
						c.cfg.Logger.Error("Fencing lease heartbeat renewal failed; fencing out worker execution",
							slog.String("resource", resourceKey),
							slog.Int64("fencing_token", lease.FencingToken),
							slog.String("error", err.Error()),
						)
						// Cancel execution context immediately so ongoing operations halt before writing to DB/SCM
						cancelFenced()
						return
					}
				}
			}
		}()
	}

	fencingToken := int64(0)
	if lease != nil {
		fencingToken = lease.FencingToken
	}

	// 4. Execute the pipeline handler with the fenced context
	err := c.handler(fencedCtx, task, fencingToken)

	// 5. Clean up lease safely before acking
	if lease != nil && c.lockMgr != nil {
		relCtx, relCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = c.lockMgr.ReleaseLease(relCtx, lease)
		relCancel()
	}

	// 6. Handle completion outcome
	if err == nil {
		// Successfully executed review
		_ = d.Ack(false)
		return
	}

	if errors.Is(err, context.Canceled) || errors.Is(err, ErrFenceLost) {
		c.cfg.Logger.Warn("Review execution aborted due to lost fencing lease or superseded commit",
			slog.String("resource", resourceKey),
			slog.String("task_id", task.TaskID.String()),
		)
		// Discard superseded task cleanly to avoid running obsolete reviews
		_ = d.Ack(false)
		return
	}

	// Check if this delivery exceeded max retry limit
	deliveryCount := int64(1)
	if countHeader, ok := d.Headers["x-delivery-count"].(int64); ok {
		deliveryCount = countHeader
	}

	if deliveryCount >= int64(c.cfg.DeliveryLimit) {
		c.cfg.Logger.Error("Task delivery limit exhausted, routing to dead-letter queue",
			slog.String("task_id", task.TaskID.String()),
			slog.Int64("deliveries", deliveryCount),
			slog.String("error", err.Error()),
		)
		_ = d.Nack(false, false) // requeue = false routes to DLX
		return
	}

	// Retryable error: requeue delivery
	c.cfg.Logger.Warn("Review task encountered error, requeueing",
		slog.String("task_id", task.TaskID.String()),
		slog.Int64("delivery_count", deliveryCount),
		slog.String("error", err.Error()),
	)
	_ = d.Nack(false, true)
}

// Stop cleanly terminates the consumer, draining in-flight messages within timeout.
func (c *QuorumFencingConsumer) Stop(timeout time.Duration) error {
	c.mu.Lock()
	if c.isClosed {
		c.mu.Unlock()
		return nil
	}
	c.isClosed = true
	close(c.stopCh)

	if c.ch != nil {
		_ = c.ch.Cancel(c.cfg.WorkerID, false)
		_ = c.ch.Close()
	}
	if c.conn != nil {
		_ = c.conn.Close()
	}
	c.mu.Unlock()

	// Wait for in-flight tasks to complete
	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("timeout waiting for %d active tasks to drain", c.activeCount.Load())
	}
}
