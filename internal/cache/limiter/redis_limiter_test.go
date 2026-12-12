package limiter

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type malformedEvalHook struct{}

func (malformedEvalHook) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		return next(ctx, network, addr)
	}
}

func (malformedEvalHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		name := strings.ToLower(cmd.Name())
		if name == "eval" || name == "evalsha" {
			if rawCmd, ok := cmd.(*redis.Cmd); ok {
				// Return a malformed short slice instead of {allowed, remaining, retry_after_ms}
				rawCmd.SetVal([]any{int64(1)})
				return nil
			}
		}
		return next(ctx, cmd)
	}
}

func (malformedEvalHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func TestRedisTokenBucketLimiterFallback(t *testing.T) {
	config := RateLimitConfig{
		Capacity:          3,
		RefillRatePerSec:  0.01,
		ExpirationTimeout: 1 * time.Minute,
	}

	// Create with nil Redis client -> must gracefully fallback to in-memory limiter
	limiter := NewRedisTokenBucketLimiter(nil, config)

	ctx := context.Background()
	key := "test-client-ip"

	// First 3 requests should be allowed with Degraded = true
	for i := 1; i <= 3; i++ {
		res, err := limiter.Allow(ctx, key, 1)
		if err != nil {
			t.Fatalf("unexpected error on request %d: %v", i, err)
		}
		if !res.Allowed {
			t.Fatalf("expected request %d to be allowed, got denied", i)
		}
		if !res.Degraded {
			t.Fatalf("expected Degraded flag to be true during fallback, got false")
		}
	}

	// 4th request must be denied
	res4, err := limiter.Allow(ctx, key, 1)
	if err != nil {
		t.Fatalf("unexpected error on request 4: %v", err)
	}
	if res4.Allowed {
		t.Fatal("expected request 4 to be throttled, but was allowed")
	}
	if res4.RetryAfter <= 0 {
		t.Fatalf("expected positive RetryAfter duration, got %v", res4.RetryAfter)
	}
	if !res4.Degraded {
		t.Fatal("expected Degraded flag to be true on throttled fallback response")
	}
}

func TestRedisTokenBucketLimiterFailClosed(t *testing.T) {
	config := RateLimitConfig{
		Capacity:          5,
		RefillRatePerSec:  1,
		ExpirationTimeout: 1 * time.Minute,
	}

	limiter := NewRedisTokenBucketLimiter(nil, config)
	limiter.SetFailClosed(true)

	ctx := context.Background()
	res, err := limiter.Allow(ctx, "critical-auth-key", 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Allowed {
		t.Fatal("expected FailClosed limiter to deny request when Redis is nil")
	}
	if !res.Degraded {
		t.Fatal("expected Degraded flag to be true on FailClosed response")
	}
}

func TestRedisTokenBucketLimiterInputValidation(t *testing.T) {
	config := RateLimitConfig{
		Capacity:          5,
		RefillRatePerSec:  1,
		ExpirationTimeout: 1 * time.Minute,
	}

	limiter := NewRedisTokenBucketLimiter(nil, config)
	ctx := context.Background()

	// Empty key must return error
	_, errEmpty := limiter.Allow(ctx, "", 1)
	if errEmpty == nil {
		t.Fatal("expected error when rate limit key is empty")
	}

	// Requesting tokens > capacity must return Allowed = false with RetryAfter = -1
	resOver, errOver := limiter.Allow(ctx, "valid-key", 100)
	if errOver != nil {
		t.Fatalf("unexpected error: %v", errOver)
	}
	if resOver.Allowed {
		t.Fatal("expected request exceeding capacity to be denied")
	}
	if resOver.RetryAfter != -1 {
		t.Fatalf("expected RetryAfter = -1 for impossible request, got %v", resOver.RetryAfter)
	}
}

func TestRedisTokenBucketLimiter_MalformedLuaResponseHonoursFailClosed(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rdb.Close()
	rdb.AddHook(malformedEvalHook{})

	cfg := RateLimitConfig{
		Capacity:          5,
		RefillRatePerSec:  1,
		ExpirationTimeout: time.Minute,
	}

	closedLimiter := NewRedisTokenBucketLimiter(rdb, cfg)
	closedLimiter.SetFailClosed(true)
	resClosed, err := closedLimiter.Allow(context.Background(), "tenant-malformed-closed", 1)
	if err != nil {
		t.Fatalf("unexpected error on fail-closed malformed response: %v", err)
	}
	if resClosed.Allowed || !resClosed.Degraded {
		t.Fatalf("expected malformed Lua response with failClosed=true to deny with Degraded=true, got %+v", resClosed)
	}

	openLimiter := NewRedisTokenBucketLimiter(rdb, cfg)
	openLimiter.SetFailClosed(false)
	resOpen, err := openLimiter.Allow(context.Background(), "tenant-malformed-open", 1)
	if err != nil {
		t.Fatalf("unexpected error on fail-open malformed response: %v", err)
	}
	if !resOpen.Allowed || !resOpen.Degraded {
		t.Fatalf("expected malformed Lua response with failClosed=false to fall back to local bucket with Degraded=true, got %+v", resOpen)
	}
}
