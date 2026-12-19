package limiter

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

var (
	// ErrRedisLockUnavailable indicates fail-closed lock rejection when Redis is unconfigured or down.
	ErrRedisLockUnavailable = errors.New("distributed lock unavailable: redis unavailable")
	// ErrLockLeaseLost indicates a lease expired or was reclaimed before extend/release completed.
	ErrLockLeaseLost = errors.New("distributed lock lease expired or owned by another worker")
)

const (
	redisLockKeyPrefix  = "scx:dlock:"
	redisFenceKeyPrefix = "scx:dlock:fence:"
	defaultRedisLockTTL = 30 * time.Second
)

// acquireLockLua atomically acquires the lease if free and mints a monotonic fencing token.
// KEYS[1] = lock key, KEYS[2] = monotonic fence counter key
// ARGV[1] = ownerID, ARGV[2] = ttlMs, ARGV[3] = fenceTTLMs
var acquireLockLua = redis.NewScript(`
if redis.call("EXISTS", KEYS[1]) == 1 then
	local cur = redis.call("GET", KEYS[1])
	local prefix = ARGV[1] .. "|"
	if cur and string.sub(cur, 1, #prefix) == prefix then
		redis.call("PEXPIRE", KEYS[1], ARGV[2])
		local token = tonumber(string.sub(cur, #prefix + 1)) or 0
		return {1, token, 1}
	end
	return {0, 0, 0}
end
local token = redis.call("INCR", KEYS[2])
redis.call("PEXPIRE", KEYS[2], ARGV[3])
local payload = ARGV[1] .. "|" .. tostring(token)
redis.call("SET", KEYS[1], payload, "PX", ARGV[2])
return {1, token, 0}
`)

// extendLockLua renews TTL only if the caller still owns the exact owner|token value.
var extendLockLua = redis.NewScript(`
local cur = redis.call("GET", KEYS[1])
if cur == ARGV[1] then
	return redis.call("PEXPIRE", KEYS[1], ARGV[2])
end
return 0
`)

// releaseLockLua deletes the lock key only if the caller still owns the exact owner|token value.
var releaseLockLua = redis.NewScript(`
local cur = redis.call("GET", KEYS[1])
if cur == ARGV[1] then
	return redis.call("DEL", KEYS[1])
end
return 0
`)

// MultiPodLockCoordinator provides cross-instance mutual exclusion with monotonic fencing tokens.
type MultiPodLockCoordinator interface {
	Acquire(ctx context.Context, resourceKey, ownerID string, ttl time.Duration) (*DistributedLock, error)
	Extend(ctx context.Context, lock *DistributedLock, ttl time.Duration) error
	Release(ctx context.Context, lock *DistributedLock) error
}

// RedisDistributedLock implements cross-pod mutual exclusion backed by Redis atomic Lua scripts.
// When rdb is nil, it fails closed unless AllowLocalFallback is explicitly enabled (single-node dev/test only).
type RedisDistributedLock struct {
	rdb                redis.UniversalClient
	localFallback      *DistributedLockManager
	allowLocalFallback bool
}

// RedisLockOptions configures RedisDistributedLock behavior.
type RedisLockOptions struct {
	// AllowLocalFallback lets Acquire fall back to process-local locks only when rdb is nil (single-node dev/tests).
	// Production multi-pod callers should leave this false so critical mutations fail closed instead of split-braining.
	AllowLocalFallback bool
}

// NewRedisDistributedLock constructs a Redis-backed cross-pod distributed lock coordinator.
// Security (REL-003): In distributed environments (production/staging), AllowLocalFallback is ignored
// so a missing Redis connection fails closed instead of causing cross-pod split-brain mutations.
func NewRedisDistributedLock(rdb redis.UniversalClient, opts ...RedisLockOptions) *RedisDistributedLock {
	allowLocal := false
	for _, opt := range opts {
		if opt.AllowLocalFallback {
			if DistributedRequired() {
				slog.Error("AllowLocalFallback ignored in distributed environment; Redis is required for distributed locks")
			} else {
				allowLocal = true
			}
		}
	}
	var fb *DistributedLockManager
	if allowLocal {
		fb = NewDistributedLockManager()
	}
	return &RedisDistributedLock{
		rdb:                rdb,
		localFallback:      fb,
		allowLocalFallback: allowLocal,
	}
}

// NewOwnerID generates a unique per-attempt lock holder identifier to prevent re-entrant aliasing bugs.
func NewOwnerID(workerPrefix string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	prefix := strings.TrimSpace(workerPrefix)
	if prefix == "" {
		prefix = "worker"
	}
	return prefix + ":" + hex.EncodeToString(b[:])
}

// Acquire claims an exclusive distributed lease for resourceKey with an atomic monotonic fencing token.
func (l *RedisDistributedLock) Acquire(ctx context.Context, resourceKey, ownerID string, ttl time.Duration) (*DistributedLock, error) {
	key := strings.TrimSpace(resourceKey)
	if key == "" {
		return nil, fmt.Errorf("distributed lock resource key is required")
	}
	owner := strings.TrimSpace(ownerID)
	if owner == "" {
		owner = NewOwnerID("pod")
	}
	if ttl <= 0 {
		ttl = defaultRedisLockTTL
	}

	if l.rdb == nil {
		if l.allowLocalFallback && l.localFallback != nil {
			return l.localFallback.Acquire(ctx, key, owner, ttl)
		}
		return nil, ErrRedisLockUnavailable
	}

	ttlMs := ttl.Milliseconds()
	if ttlMs < 1 {
		ttlMs = 1
	}
	fenceTTLMs := (ttl * 24).Milliseconds()
	if fenceTTLMs < 24*time.Hour.Milliseconds() {
		fenceTTLMs = 24 * time.Hour.Milliseconds()
	}

	lockKey := redisLockKeyPrefix + key
	fenceKey := redisFenceKeyPrefix + key

	res, err := acquireLockLua.Run(ctx, l.rdb, []string{lockKey, fenceKey}, owner, ttlMs, fenceTTLMs).Result()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRedisLockUnavailable, err)
	}

	vals, ok := res.([]any)
	if !ok || len(vals) < 2 {
		return nil, fmt.Errorf("%w: unexpected redis script response", ErrRedisLockUnavailable)
	}

	acquired := toInt64(vals[0])
	token := toInt64(vals[1])
	if acquired != 1 {
		return nil, fmt.Errorf("%w: resource=%s", ErrLockHeld, key)
	}

	now := time.Now().UTC()
	return &DistributedLock{
		ResourceKey:  key,
		OwnerID:      owner,
		FencingToken: token,
		AcquiredAt:   now,
		ExpiresAt:    now.Add(ttl),
	}, nil
}

// Extend refreshes a held lease only if both OwnerID and FencingToken still match Redis state.
func (l *RedisDistributedLock) Extend(ctx context.Context, lock *DistributedLock, ttl time.Duration) error {
	if lock == nil || lock.ResourceKey == "" {
		return ErrLockNotFound
	}
	if ttl <= 0 {
		ttl = defaultRedisLockTTL
	}
	if l.rdb == nil {
		if l.allowLocalFallback && l.localFallback != nil {
			updated, err := l.localFallback.Acquire(ctx, lock.ResourceKey, lock.OwnerID, ttl)
			if err != nil {
				return err
			}
			lock.ExpiresAt = updated.ExpiresAt
			return nil
		}
		return ErrRedisLockUnavailable
	}

	ttlMs := ttl.Milliseconds()
	if ttlMs < 1 {
		ttlMs = 1
	}
	expected := lock.OwnerID + "|" + strconv.FormatInt(lock.FencingToken, 10)
	res, err := extendLockLua.Run(ctx, l.rdb, []string{redisLockKeyPrefix + lock.ResourceKey}, expected, ttlMs).Int64()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrRedisLockUnavailable, err)
	}
	if res != 1 {
		return ErrLockLeaseLost
	}
	lock.ExpiresAt = time.Now().UTC().Add(ttl)
	return nil
}

// Release frees the lock only if the caller still holds the exact owner|fencingToken pair.
func (l *RedisDistributedLock) Release(ctx context.Context, lock *DistributedLock) error {
	if lock == nil || lock.ResourceKey == "" {
		return ErrLockNotFound
	}
	if l.rdb == nil {
		if l.allowLocalFallback && l.localFallback != nil {
			return l.localFallback.Release(ctx, lock.ResourceKey, lock.OwnerID)
		}
		return ErrRedisLockUnavailable
	}

	expected := lock.OwnerID + "|" + strconv.FormatInt(lock.FencingToken, 10)
	res, err := releaseLockLua.Run(ctx, l.rdb, []string{redisLockKeyPrefix + lock.ResourceKey}, expected).Int64()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrRedisLockUnavailable, err)
	}
	if res != 1 {
		return ErrLockLeaseLost
	}
	return nil
}

func toInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case string:
		parsed, _ := strconv.ParseInt(x, 10, 64)
		return parsed
	default:
		return 0
	}
}
