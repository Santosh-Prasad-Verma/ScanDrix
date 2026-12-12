// internal/platform/github/pacer.go
package github

import (
	"context"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/redis/go-redis/v9"
)

// reserveSlotLua atomically enforces a minimum 800ms spacing (75 writes/min ceiling)
// with a configurable burst allowance and cluster-wide Retry-After penalty propagation.
//
// KEYS[1] = "sdx:gh:pacer:{installation_id}"
// ARGV[1] = min_spacing_ms (e.g., 800)
// ARGV[2] = max_burst_offset_ms (e.g., 1600 -> allows 2 immediate tokens if completely idle, or 0 for strict spacing)
// ARGV[3] = key_ttl_ms (e.g., 120000)
var reserveSlotLua = redis.NewScript(`
local key = KEYS[1]
local spacing_ms = tonumber(ARGV[1])
local burst_offset_ms = tonumber(ARGV[2])
local ttl_ms = tonumber(ARGV[3])

-- Use Redis server time for clock-skew-free distributed coordination
local redis_time = redis.call("TIME")
local now_ms = (tonumber(redis_time[1]) * 1000) + math.floor(tonumber(redis_time[2]) / 1000)

local tat_raw = redis.call("GET", key)
local tat_ms = now_ms

if tat_raw then
    tat_ms = tonumber(tat_raw)
end

-- Earliest allowed theoretical arrival time accounting for token bucket burst capacity
local earliest_start_ms = now_ms - burst_offset_ms
if tat_ms < earliest_start_ms then
    tat_ms = earliest_start_ms
end

local wait_ms = 0
local next_tat_ms = 0

if tat_ms <= now_ms then
    -- Token available immediately; advance schedule by spacing_ms
    wait_ms = 0
    next_tat_ms = math.max(tat_ms, now_ms) + spacing_ms
else
    -- Queue caller into the next deterministic 800ms slot
    wait_ms = tat_ms - now_ms
    next_tat_ms = tat_ms + spacing_ms
end

local new_ttl_ms = math.max(ttl_ms, (next_tat_ms - now_ms) + 10000)
redis.call("SET", key, tostring(next_tat_ms), "PX", new_ttl_ms)

return wait_ms
`)

// applyPenaltyLua pushes the installation's next allowed emission timestamp forward
// whenever any worker receives a Retry-After or X-RateLimit-Reset header from GitHub.
//
// KEYS[1] = "sdx:gh:pacer:{installation_id}"
// ARGV[1] = penalty_duration_ms
var applyPenaltyLua = redis.NewScript(`
local key = KEYS[1]
local penalty_ms = tonumber(ARGV[1])

local redis_time = redis.call("TIME")
local now_ms = (tonumber(redis_time[1]) * 1000) + math.floor(tonumber(redis_time[2]) / 1000)
local blocked_until_ms = now_ms + penalty_ms

local current_tat = tonumber(redis.call("GET", key) or "0")
if blocked_until_ms > current_tat then
    redis.call("SET", key, tostring(blocked_until_ms), "PX", penalty_ms + 30000)
    return blocked_until_ms - now_ms
end

return current_tat - now_ms
`)

type PacerConfig struct {
	MinSpacing     time.Duration // Default: 800ms (75 writes/min, safely under GitHub's 80/min limit)
	MaxBurstTokens int           // Default: 1 (strict 800ms spacing between every write)
	MaxWaitTimeout time.Duration // Default: 90s max wait before failing context
}

type RedisInstallationPacer struct {
	rdb *redis.Client
	cfg PacerConfig
}

func NewRedisInstallationPacer(rdb *redis.Client, cfg PacerConfig) *RedisInstallationPacer {
	if cfg.MinSpacing <= 0 {
		cfg.MinSpacing = 800 * time.Millisecond
	}
	if cfg.MaxBurstTokens < 1 {
		cfg.MaxBurstTokens = 1
	}
	if cfg.MaxWaitTimeout <= 0 {
		cfg.MaxWaitTimeout = 90 * time.Second
	}
	return &RedisInstallationPacer{
		rdb: rdb,
		cfg: cfg,
	}
}

func (p *RedisInstallationPacer) pacerKey(installationID int64) string {
	return fmt.Sprintf("sdx:gh:pacer:%d", installationID)
}

// Acquire reserves the next available write slot for installationID and blocks until the slot arrives.
func (p *RedisInstallationPacer) Acquire(ctx context.Context, installationID int64) error {
	if p == nil {
		return nil
	}
	if p.rdb == nil {
		jitter := time.Duration(rand.Int64N(250)) * time.Millisecond
		return sleepWithContext(ctx, p.cfg.MinSpacing+jitter)
	}

	spacingMs := p.cfg.MinSpacing.Milliseconds()
	burstOffsetMs := int64(p.cfg.MaxBurstTokens-1) * spacingMs
	ttlMs := int64(120_000)

	waitMs, err := reserveSlotLua.Run(
		ctx,
		p.rdb,
		[]string{p.pacerKey(installationID)},
		spacingMs,
		burstOffsetMs,
		ttlMs,
	).Int64()
	if err != nil {
		// Fail-closed fallback: if Redis has a transient blip, sleep locally with jitter
		jitter := time.Duration(rand.Int64N(250)) * time.Millisecond
		return sleepWithContext(ctx, p.cfg.MinSpacing+jitter)
	}

	if waitMs <= 0 {
		return nil
	}

	waitDuration := time.Duration(waitMs) * time.Millisecond
	if waitDuration > p.cfg.MaxWaitTimeout {
		return fmt.Errorf("github installation %d rate limit queue wait (%s) exceeds max timeout (%s)",
			installationID, waitDuration, p.cfg.MaxWaitTimeout)
	}

	return sleepWithContext(ctx, waitDuration)
}

// Penalize broadcasts an upstream GitHub Retry-After or X-RateLimit-Reset window to Redis
// so all other workers targeting the same installationID back off immediately.
func (p *RedisInstallationPacer) Penalize(ctx context.Context, installationID int64, penalty time.Duration) {
	if p == nil || p.rdb == nil || penalty <= 0 {
		return
	}
	_, _ = applyPenaltyLua.Run(
		ctx,
		p.rdb,
		[]string{p.pacerKey(installationID)},
		penalty.Milliseconds(),
	).Int64()
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
