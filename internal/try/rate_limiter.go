package try

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/cache/limiter"
)

const (
	defaultMaxInMemoryTryKeys = 10_000
	tryRedisTimeout           = 500 * time.Millisecond
)

var trySlidingWindowLua = redis.NewScript(`
local key = KEYS[1]
local now_ms = tonumber(ARGV[1])
local window_ms = tonumber(ARGV[2])
local limit = tonumber(ARGV[3])
local member = ARGV[4]

redis.call("ZREMRANGEBYSCORE", key, "-inf", now_ms - window_ms)
local count = redis.call("ZCARD", key)
if count >= limit then
	local oldest = redis.call("ZRANGE", key, 0, 0, "WITHSCORES")
	local reset_ms = window_ms
	if oldest[2] then
		reset_ms = math.max(1000, (tonumber(oldest[2]) + window_ms) - now_ms)
	end
	return {0, 0, math.ceil(reset_ms)}
end

redis.call("ZADD", key, now_ms, member)
redis.call("PEXPIRE", key, window_ms)
local remaining = math.max(0, limit - (count + 1))
return {1, remaining, window_ms}
`)

// RateLimiter tracks client submissions per key within a sliding time window,
// enforcing shared Redis state in multi-replica deployments and bounded in-memory
// tracking for local development/unit tests.
type RateLimiter struct {
	mu           sync.Mutex
	rdb          *redis.Client
	failClosed   bool
	limit        int
	window       time.Duration
	fingerprints map[string][]time.Time
	lastSeen     map[string]time.Time
	seq          atomic.Uint64
}

// RateLimitResult reports remaining quota, reset timing, and degraded fail-closed state.
type RateLimitResult struct {
	Allowed     bool      `json:"allowed"`
	Remaining   int       `json:"remaining"`
	Limit       int       `json:"limit"`
	ResetAt     time.Time `json:"resetAt"`
	Degraded    bool      `json:"degraded,omitempty"`
	Unavailable bool      `json:"unavailable,omitempty"`
}

// NewRateLimiter initializes a sliding-window limiter (default: 2 reviews per 1 hour).
func NewRateLimiter(limit int, window time.Duration) *RateLimiter {
	if limit <= 0 {
		limit = 2
	}
	if window <= 0 {
		window = 1 * time.Hour
	}
	return &RateLimiter{
		limit:        limit,
		window:       window,
		fingerprints: make(map[string][]time.Time),
		lastSeen:     make(map[string]time.Time),
	}
}

// NewRedisRateLimiter constructs a Redis-backed sliding-window limiter for multi-replica deployments.
func NewRedisRateLimiter(rdb *redis.Client, limit int, window time.Duration) *RateLimiter {
	rl := NewRateLimiter(limit, window)
	rl.SetCacheClient(rdb)
	return rl
}

// SetCacheClient attaches a Redis client for cross-pod rate limiting.
func (r *RateLimiter) SetCacheClient(rdb *redis.Client) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.rdb = rdb
	r.mu.Unlock()
}

// SetFailClosed forces outage failures to deny rather than falling back to pod RAM.
func (r *RateLimiter) SetFailClosed(failClosed bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.failClosed = failClosed
	r.mu.Unlock()
}

// CheckAndRecord evaluates whether a key is within quota and records the submission.
func (r *RateLimiter) CheckAndRecord(key string) RateLimitResult {
	return r.CheckAndRecordWithContext(context.Background(), key)
}

// CheckAndRecordWithContext evaluates whether a key is within quota using Redis when
// attached, or fails closed in distributed environments when Redis is absent or unreachable.
func (r *RateLimiter) CheckAndRecordWithContext(ctx context.Context, key string) RateLimitResult {
	now := time.Now().UTC()
	if r == nil || key == "" {
		return RateLimitResult{
			Allowed:     false,
			Degraded:    true,
			Unavailable: true,
			ResetAt:     now.Add(5 * time.Second),
		}
	}

	r.mu.Lock()
	rdb := r.rdb
	mustFailClosed := r.failClosed || limiter.DistributedRequired()
	r.mu.Unlock()

	if rdb != nil {
		evalCtx, cancel := context.WithTimeout(ctx, tryRedisTimeout)
		defer cancel()

		nowMs := now.UnixMilli()
		windowMs := r.window.Milliseconds()
		if windowMs <= 0 {
			windowMs = int64(time.Hour / time.Millisecond)
		}
		member := strconv.FormatInt(now.UnixNano(), 10) + "-" + strconv.FormatUint(r.seq.Add(1), 10)
		redisKey := "try:rl:" + key

		raw, err := trySlidingWindowLua.Run(evalCtx, rdb, []string{redisKey},
			nowMs,
			windowMs,
			r.limit,
			member,
		).Result()
		if err == nil {
			if tuple, ok := raw.([]any); ok && len(tuple) >= 3 {
				allowedFlag, ok0 := asInt64(tuple[0])
				remaining, ok1 := asInt64(tuple[1])
				resetMs, ok2 := asInt64(tuple[2])
				if ok0 && ok1 && ok2 {
					if resetMs < 1000 {
						resetMs = 1000
					}
					return RateLimitResult{
						Allowed:   allowedFlag == 1,
						Remaining: int(remaining),
						Limit:     r.limit,
						ResetAt:   now.Add(time.Duration(resetMs) * time.Millisecond),
					}
				}
			}
			err = fmt.Errorf("malformed try redis limiter payload")
		}

		slog.Warn("public try Redis rate limiter failed", "error", err, "fail_closed", mustFailClosed)
		if mustFailClosed {
			return RateLimitResult{
				Allowed:     false,
				Remaining:   0,
				Limit:       r.limit,
				ResetAt:     now.Add(5 * time.Second),
				Degraded:    true,
				Unavailable: true,
			}
		}
		res := r.checkAndRecordLocal(key, now)
		res.Degraded = true
		return res
	}

	if mustFailClosed {
		return RateLimitResult{
			Allowed:     false,
			Remaining:   0,
			Limit:       r.limit,
			ResetAt:     now.Add(5 * time.Second),
			Degraded:    true,
			Unavailable: true,
		}
	}

	return r.checkAndRecordLocal(key, now)
}

func (r *RateLimiter) checkAndRecordLocal(key string, now time.Time) RateLimitResult {
	r.mu.Lock()
	defer r.mu.Unlock()

	cutoff := now.Add(-r.window)

	// Evict expired keys first when approaching capacity, then drop the oldest tracked key.
	if len(r.fingerprints) >= defaultMaxInMemoryTryKeys {
		for fp, ts := range r.fingerprints {
			if len(ts) == 0 || !ts[len(ts)-1].After(cutoff) {
				delete(r.fingerprints, fp)
				delete(r.lastSeen, fp)
			}
		}
		if len(r.fingerprints) >= defaultMaxInMemoryTryKeys {
			var oldestKey string
			var oldestAt time.Time
			for fp, seen := range r.lastSeen {
				if oldestKey == "" || seen.Before(oldestAt) {
					oldestKey = fp
					oldestAt = seen
				}
			}
			if oldestKey != "" {
				delete(r.fingerprints, oldestKey)
				delete(r.lastSeen, oldestKey)
			}
		}
	}

	timestamps := r.fingerprints[key]
	var active []time.Time
	for _, t := range timestamps {
		if t.After(cutoff) {
			active = append(active, t)
		}
	}

	if len(active) == 0 && len(timestamps) > 0 {
		delete(r.fingerprints, key)
		delete(r.lastSeen, key)
	}

	if len(active) >= r.limit {
		oldest := active[0]
		return RateLimitResult{
			Allowed:   false,
			Remaining: 0,
			Limit:     r.limit,
			ResetAt:   oldest.Add(r.window),
		}
	}

	active = append(active, now)
	r.fingerprints[key] = active
	r.lastSeen[key] = now

	return RateLimitResult{
		Allowed:   true,
		Remaining: r.limit - len(active),
		Limit:     r.limit,
		ResetAt:   active[0].Add(r.window),
	}
}

func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	default:
		return 0, false
	}
}
